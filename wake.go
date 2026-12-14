package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	wakePath       = "/api/voice/wake"
	wakeFrameBytes = 640
	wakeClipBytes  = 120 * wakeFrameBytes
)

type wakeWord struct {
	Text       string  `json:"text"`
	End        float64 `json:"end"`
	Confidence float64 `json:"confidence"`
}

// ASR alternates between the two spellings, even for the same speaker.
func canonicalWakePhrase(s string) string {
	if s == "ok" || strings.HasPrefix(s, "ok ") {
		return "okay" + s[2:]
	}
	return s
}

// Match only complete words at the beginning of the utterance. When aliases
// overlap, prefer the longest match. Keep 120 ms of overlap for connected speech.
func wakeOffset(words []wakeWord, phrases []string) (int, bool) {
	var prefix string
	var lastEnd float64
	offset := -1
	for i, word := range words {
		if i >= 5 || word.End <= lastEnd || word.End > 2.4 || word.Confidence < 0.35 || word.Confidence > 1 {
			break
		}
		lastEnd = word.End
		token := strings.TrimFunc(word.Text, func(r rune) bool { return unicode.IsPunct(r) || unicode.IsSpace(r) })
		if token == "" {
			break
		}
		if i > 0 {
			prefix += " "
		}
		prefix += strings.ToLower(token)
		for _, phrase := range phrases {
			if canonicalWakePhrase(phrase) == canonicalWakePhrase(prefix) && (i > 0 || word.Confidence >= 0.7) {
				offset = max(0, int(lastEnd*16000)-1920) * 2
			}
		}
	}
	return offset, offset >= 0
}

// A nil tail and nil error is a normal rejection. Only the local verifier
// receives the clip. No model credentials, tools or expected text are sent.
func (a *app) verifyWake(parent context.Context, p voicePort, phrases []string) (tail []byte, verifyErr error) {
	log := sessionLog(parent)
	start := time.Now()
	log.Info("wake_verification_started", "phrase_count", len(phrases))
	defer func() {
		elapsed := time.Since(start).Milliseconds()
		switch {
		case verifyErr != nil:
			log.Warn("wake_verification_failed", "duration_ms", elapsed, "reason", verifyErr)
		case tail == nil:
			log.Info("wake_rejected", "duration_ms", elapsed)
		default:
			log.Info("wake_accepted", "duration_ms", elapsed, "command_audio_ms", len(tail)/32)
		}
	}()
	if len(phrases) == 0 {
		return nil, errors.New("Add a Voice PE wake phrase in Hearth Settings and save it.")
	}
	if a.wakeURL == "" {
		return nil, errors.New("Set HEARTH_WAKE_URL on the Hearth server to the wake verifier URL.")
	}
	ctx, cancel := context.WithTimeout(parent, 7*time.Second)
	defer cancel()
	clip := make([]byte, 0, wakeClipBytes)
	for len(clip) < wakeClipBytes {
		select {
		case frame := <-p.Microphone():
			if len(frame) != wakeFrameBytes {
				return nil, errors.New("Invalid Voice PE wake frame.")
			}
			clip = append(clip, frame...)
		case <-ctx.Done():
			return nil, errors.New("Voice PE wake audio timed out.")
		}
	}
	unavailable := errors.New("Voice PE wake verifier unavailable.")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.wakeURL+"/transcribe", bytes.NewReader(clip))
	if err != nil {
		return nil, unavailable
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if session, ok := parent.Value(sessionLogKey{}).(sessionLogging); ok {
		req.Header.Set("X-Hearth-Session-ID", session.id)
	}
	res, err := send(req)
	if err != nil {
		log.Warn("wake_verifier_request_failed", "reason", err)
		return nil, unavailable
	}
	defer res.Body.Close()
	var result struct{ Words []wakeWord }
	body, err := io.ReadAll(io.LimitReader(res.Body, 16385))
	if err != nil || len(body) > 16384 || json.Unmarshal(body, &result) != nil || result.Words == nil || ctx.Err() != nil {
		log.Warn("wake_verifier_invalid_response")
		return nil, unavailable
	}
	wordAttrs := []slog.Attr{slog.Int("word_count", len(result.Words))}
	for _, word := range result.Words {
		attrs := []any{"end_seconds", word.End, "confidence", word.Confidence}
		if logConversationText() {
			attrs = append(attrs, "text", word.Text)
		}
		wordAttrs = append(wordAttrs, slog.Group("word_"+strconv.Itoa(len(wordAttrs)), attrs...))
	}
	log.LogAttrs(ctx, slog.LevelInfo, "wake_speech_recognized", wordAttrs...)
	offset, ok := wakeOffset(result.Words, phrases)
	if !ok {
		return nil, nil
	}
	return clip[offset:], nil
}
