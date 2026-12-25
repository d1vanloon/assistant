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
	wakePath      = "/api/voice/wake"
	wakeClipBytes = 120 * pcmFrameBytes
	wakeLongBytes = 200 * pcmFrameBytes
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

// Require whole words at the beginning. A short decode can complete a
// partially spoken word, so only trust confident multi-word matches with
// audio beyond the last word. Re-decode everything else with more context.
func matchWake(words []wakeWord, phrases []string, size int) (offset int, extend bool) {
	early := size < wakeClipBytes
	offset = -1
	var prefix string
	var lastEnd float64
	for i, word := range words {
		if i >= 5 || word.End <= lastEnd || word.End*pcmBytesPerSecond > float64(size) ||
			word.Confidence < 0.35 || word.Confidence > 1 || (early && word.Confidence < 0.95) {
			break
		}
		lastEnd = word.End
		token := strings.TrimFunc(word.Text, func(r rune) bool { return unicode.IsPunct(r) || unicode.IsSpace(r) })
		if token == "" || strings.ContainsAny(token, " \t\r\n") {
			break
		}
		if i > 0 {
			prefix += " "
		}
		prefix = canonicalWakePhrase(prefix + strings.ToLower(strings.ReplaceAll(token, "\u2019", "'")))
		for _, phrase := range phrases {
			phrase = canonicalWakePhrase(phrase)
			if size == wakeClipBytes && i >= 1 && strings.HasPrefix(phrase, prefix+" ") {
				extend = true
			}
			if phrase != prefix || (i == 0 && (early || word.Confidence < 0.85)) {
				continue
			}
			if early && lastEnd*pcmBytesPerSecond > float64(size-200*pcmBytesPerMS) {
				continue
			}
			// Parakeet timestamps the final spoken token. Replaying its tail
			// can turn the end of Jarvis into a separate name or verb.
			offset = int(lastEnd*pcmSampleRate) * pcmSampleBytes
		}
	}
	return offset, extend
}

// An exact preview or an on-device model hit can justify a third local
// decode when the full clip still has the right name in second position.
// Never accept the name alone or substitute the disputed first word.
func retryWakePhrase(preview, full []wakeWord, phrases []string, model bool) string {
	if len(full) < 2 || full[1].Confidence < 0.95 {
		return ""
	}
	name := strings.TrimFunc(full[1].Text, func(r rune) bool { return unicode.IsPunct(r) || unicode.IsSpace(r) })
	for _, phrase := range phrases {
		first, second, ok := strings.Cut(phrase, " ")
		if !ok || first == "" || !strings.EqualFold(name, second) || strings.Contains(second, " ") {
			continue
		}
		if model {
			return phrase
		}
		if len(preview) >= 2 && preview[0].Confidence >= 0.65 && preview[1].Confidence >= 0.9 &&
			preview[1].End <= 1.6 {
			if offset, _ := matchWake(preview[:2], []string{phrase}, wakeClipBytes); offset >= 0 {
				return phrase
			}
		}
	}
	return ""
}

func confirmRetry(words []wakeWord, phrase string) int {
	if len(words) < 2 || words[0].Confidence < 0.85 || words[1].Confidence < 0.95 || words[1].End > 2.4 {
		return -1
	}
	offset, _ := matchWake(words[:2], []string{phrase}, wakeLongBytes)
	return offset
}

// A nil result and nil error is a normal rejection. Only the local verifier
// receives the clip. No model credentials, tools or expected text are sent.
func (a *app) verifyWake(parent context.Context, p voicePort, phrases []string, trigger string, micGain int) (accepted *deviceInput, verifyErr error) {
	// Older firmware sends exactly 120 frames and understands only ready/end.
	first := wakeClipBytes
	switch trigger {
	case "speech":
		first = 80 * pcmFrameBytes
	case "model":
		first = 100 * pcmFrameBytes
	default:
		trigger = "legacy"
	}
	log := sessionLog(parent)
	start := time.Now()
	log.Info("wake_verification_started", "phrase_count", len(phrases), "trigger", trigger)
	defer func() {
		elapsed := time.Since(start).Milliseconds()
		switch {
		case verifyErr != nil:
			log.Warn("wake_verification_failed", "duration_ms", elapsed, "reason", verifyErr)
		case accepted == nil:
			log.Info("wake_rejected", "duration_ms", elapsed)
		default:
			log.Info("wake_accepted", "duration_ms", elapsed, "command_audio_ms", len(accepted.tail)/pcmBytesPerMS, "live_input_gain", accepted.gain)
		}
	}()
	if len(phrases) == 0 {
		return nil, errors.New("Add a Voice PE wake phrase in Hearth Settings and save it.")
	}
	if a.wakeURL == "" {
		return nil, errors.New("Set HEARTH_WAKE_URL on the Hearth server to the wake verifier URL.")
	}
	ctx, cancel := context.WithTimeout(parent, 9*time.Second)
	defer cancel()
	clip := make([]byte, 0, wakeLongBytes)
	var preview []wakeWord
	var retry string
	for size := first; ; {
		for len(clip) < size {
			select {
			case frame := <-p.Microphone():
				if len(frame) != pcmFrameBytes {
					return nil, errors.New("Invalid Voice PE wake frame.")
				}
				clip = append(clip, frame...)
			case <-ctx.Done():
				return nil, errors.New("Voice PE wake audio timed out.")
			}
		}
		words, err := a.transcribeWake(ctx, clip)
		if err != nil {
			return nil, err
		}
		offset, extend := matchWake(words, phrases, size)
		if size == wakeLongBytes && retry != "" {
			offset = confirmRetry(words, retry)
		}
		if size == wakeClipBytes && offset < 0 && !extend && trigger != "legacy" {
			retry = retryWakePhrase(preview, words, phrases, trigger == "model")
			extend = retry != ""
		}
		switch {
		case offset >= 0:
			// Only the selected tail reaches Live. Use the known utterance
			// to set one gain for the entire stream, including queued frames.
			if trigger != "legacy" {
				if err := p.Event(ctx, "wake_accepted", "", ""); err != nil {
					return nil, err
				}
			}
			return &deviceInput{tail: clip[offset:], gain: wakeGain(clip, micGain)}, nil
		case size < wakeClipBytes:
			preview = words
			size = wakeClipBytes
		case extend && trigger != "legacy":
			if err := p.Event(ctx, "wake_more", "", ""); err != nil {
				return nil, err
			}
			size = wakeLongBytes
		default:
			return nil, nil
		}
	}
}

func (a *app) transcribeWake(ctx context.Context, clip []byte) ([]wakeWord, error) {
	log := sessionLog(ctx)
	unavailable := errors.New("Voice PE wake verifier unavailable.")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.wakeURL+"/transcribe", bytes.NewReader(clip))
	if err != nil {
		return nil, unavailable
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if session, ok := ctx.Value(sessionLogKey{}).(sessionLogging); ok {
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
	wordAttrs := []slog.Attr{slog.Int("word_count", len(result.Words)), slog.Int("audio_ms", len(clip)/pcmBytesPerMS), slog.Int("peak_dbfs", dbFS(pcmPeak(clip)))}
	for i, word := range result.Words {
		attrs := []any{"end_seconds", word.End, "confidence", word.Confidence}
		if logConversationText() {
			attrs = append(attrs, "text", word.Text)
		}
		wordAttrs = append(wordAttrs, slog.Group("word_"+strconv.Itoa(i+1), attrs...))
	}
	log.LogAttrs(ctx, slog.LevelInfo, "wake_speech_recognized", wordAttrs...)
	return result.Words, nil
}
