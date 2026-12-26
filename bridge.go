package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/coder/websocket"
)

// Live has no end-of-utterance event. Allow time for a reply to start,
// then wait for a quiet gap in both captions and speech. Streaming silence
// (including low-level noise below about -42 dBFS) must not keep us open.
const (
	replyStartGrace = 5 * time.Second
	replyQuietGap   = 1250 * time.Millisecond
)

type voiceEnding struct {
	delegationID string
	deadline     time.Time
}

// Only the latest uninterrupted delegation may schedule a close. Acknowledge
// even a stale call so the backend can continue the conversation.
func (e *voiceEnding) request(event liveEvent, pending int, now time.Time) object {
	call := event.Event.Item
	output := "Session remains open. Do not retry."
	var args object
	if pending == 0 && e.delegationID != "" && event.DelegationID == e.delegationID &&
		json.Unmarshal([]byte(call.Arguments), &args) == nil && args != nil && len(args) == 0 {
		e.deadline = now.Add(replyStartGrace)
		e.delegationID = ""
		output = "Session will end after the final reply. Give the result or acknowledge the sign-off briefly."
	}
	return object{"type": "function_call_output", "call_id": call.ID, "output": output}
}

// Live can deliver the last word of the question just after starting its
// answer. Only allow this overlap at the start, never extend it per delta.
func overlapsQuestion(previousInput, replyStart, now time.Time) bool {
	return !previousInput.IsZero() && !previousInput.After(replyStart) &&
		replyStart.Sub(previousInput) <= 500*time.Millisecond &&
		now.Sub(replyStart) <= 500*time.Millisecond
}

const (
	maxPendingCalls = 8
	maxSessionCalls = 64
)

func toolWorker(ctx context.Context, cat *catalog) (chan<- functionCall, <-chan object) {
	// One serialized worker keeps actions ordered without ever blocking audio.
	jobs := make(chan functionCall, maxPendingCalls)
	results := make(chan object)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case call := <-jobs:
				result := cat.execute(ctx, call)
				select {
				case results <- result:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return jobs, results
}

// Only the bridge loop mutates session state. The worker returns results
// through a channel so audio can continue while a local action is running.
type voiceSession struct {
	port                                    voicePort
	ws                                      *websocket.Conn
	device                                  bool
	includeText                             bool
	levels                                  audioLevels
	jobs                                    chan<- functionCall
	seen                                    map[string]bool
	pending                                 int
	ending                                  voiceEnding
	last, spoken, previousInput, replyStart time.Time
	state, lastTranscriptRole               string
	lastTranscript                          time.Time
}

func bridge(ctx context.Context, p voicePort, ws *websocket.Conn, events <-chan liveEvent, cat *catalog, idle time.Duration, input *deviceInput, thread *voiceThread) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	log := sessionLog(ctx)
	includeText := logConversationText()
	mic := p.Microphone()
	jobs, results := toolWorker(ctx, cat)
	s := voiceSession{
		port: p, ws: ws, device: input != nil, includeText: includeText,
		jobs: jobs, seen: make(map[string]bool), last: time.Now(),
	}
	if input != nil {
		mic = input.stream(ctx, mic)
		defer s.levels.report(log, "voice_audio_summary", input)
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	checkInput := s.last.Add(3 * time.Second)
	s.report(ctx, "listening")
	for {
		select {
		case <-ctx.Done():
			return nil
		case now := <-tick.C:
			if input != nil && !checkInput.IsZero() && !now.Before(checkInput) {
				s.levels.report(log, "voice_audio_progress", input)
				checkInput = time.Time{}
			}
			if reason := s.closeReason(now, idle); reason != "" {
				log.Info("voice_session_closing", "reason", reason)
				return nil
			}
			if s.ending.deadline.IsZero() && now.Sub(s.spoken) > 500*time.Millisecond {
				if s.pending > 0 {
					s.report(ctx, "thinking")
				} else {
					s.report(ctx, "listening")
				}
			}
		case audio, ok := <-mic:
			if !ok {
				return nil
			}
			if err := appendAudio(ctx, ws, audio); err != nil {
				return err
			}
			if input != nil {
				s.levels.inputBytes += len(audio)
				s.levels.inputPeak = max(s.levels.inputPeak, pcmPeak(audio))
			}
		case result := <-results:
			s.pending--
			s.last = time.Now()
			if err := deliverResult(ctx, ws, result, s.pending); err != nil {
				return err
			}
		case event, ok := <-events:
			if !ok {
				return errors.New("GPT-Live disconnected")
			}
			switch event.Type {
			case "session.closed":
				log.Info("voice_session_closing", "reason", "upstream_closed")
				return nil
			case "error":
				return errors.New("GPT-Live reported a session error")
			case "session.input_transcript.delta", "session.output_transcript.delta":
				if event.Delta != "" {
					role := s.transcript(ctx, event, time.Now())
					thread.record(role, event.Delta)
				}
			case "session.output_audio.delta":
				data, err := base64.StdEncoding.DecodeString(event.Delta)
				if err != nil || len(data)%2 != 0 {
					return errors.New("Invalid Live audio")
				}
				if s.port.Play(ctx, data) != nil {
					log.Info("voice_session_closing", "reason", "playback_disconnected")
					return nil
				}
				if input != nil {
					s.levels.outputBytes += len(data)
					s.levels.outputPeak = max(s.levels.outputPeak, pcmPeak(data))
				}
				if !s.ending.deadline.IsZero() && audiblePCM(data) {
					s.last = time.Now()
					s.ending.deadline = s.last.Add(replyQuietGap)
				}
			case "session.delegation.created":
				log.Info("live_delegation_started", "delegation_id", event.Delegation.ID)
				s.last = time.Now()
				s.ending = voiceEnding{delegationID: event.Delegation.ID}
				s.report(ctx, "thinking")
			case "response.event":
				if err := s.response(ctx, event); err != nil {
					return err
				}
			}
		}
	}
}

func (s *voiceSession) closeReason(now time.Time, idle time.Duration) string {
	if s.pending > 0 {
		return ""
	}
	if !s.ending.deadline.IsZero() && !now.Before(s.ending.deadline) {
		return "final_reply_finished"
	}
	if now.Sub(s.last) > idle {
		return "idle_timeout"
	}
	return ""
}

func (s *voiceSession) report(ctx context.Context, state string) {
	if s.state == state {
		return
	}
	s.state = state
	sessionLog(ctx).Info("voice_state_changed", "state", state)
	s.port.Event(ctx, state, "", "")
}

func (s *voiceSession) transcript(ctx context.Context, event liveEvent, now time.Time) string {
	log := sessionLog(ctx)
	s.last = now
	role := "assistant"
	if event.Type == "session.input_transcript.delta" {
		role = "user"
		// Never close on a stale delegation, even during overlap.
		s.ending = voiceEnding{}
		if !s.device || s.state != "speaking" || !overlapsQuestion(s.previousInput, s.replyStart, s.last) {
			s.previousInput = s.last
			if s.state == "speaking" {
				s.port.Event(ctx, "clear", "", "")
				s.spoken = time.Time{}
				s.report(ctx, "listening")
			}
		}
	} else {
		if s.state != "speaking" {
			s.replyStart = s.last
		}
		s.spoken = s.last
		if !s.ending.deadline.IsZero() {
			s.ending.deadline = s.last.Add(replyQuietGap)
		}
		s.report(ctx, "speaking")
	}
	if role != s.lastTranscriptRole || s.last.Sub(s.lastTranscript) > replyQuietGap {
		log.Info("voice_speech_detected", "role", role)
	}
	s.lastTranscriptRole, s.lastTranscript = role, s.last
	if s.includeText {
		log.Info("voice_transcript_delta", "role", role, "text", event.Delta)
	}
	s.port.Event(ctx, "transcript", event.Delta, role)
	return role
}

func (s *voiceSession) response(ctx context.Context, event liveEvent) error {
	log := sessionLog(ctx)
	e := event.Event
	if e.Type == "response.failed" {
		return errors.New("The delegated model failed. Check the text model.")
	}
	if e.Type != "response.output_item.done" || e.Item.Type != "function_call" {
		return nil
	}
	call := e.Item
	if call.ID == "" || s.seen[call.ID] {
		return nil
	}
	if len(s.seen) >= maxSessionCalls || (s.pending >= maxPendingCalls && call.Name != endConversation) {
		return errors.New("Session tool limit reached")
	}
	s.seen[call.ID] = true
	s.last = time.Now()
	if call.Name == endConversation {
		delegation := s.ending.delegationID
		result := s.ending.request(event, s.pending, s.last)
		log.Info("voice_end_requested", "tool", call.Name, "call_id", call.ID, "close_scheduled", delegation != "" && s.ending.delegationID == "")
		return deliverResult(ctx, s.ws, result, s.pending)
	}
	s.ending.deadline = time.Time{}
	s.pending++
	log.Info("voice_tool_queued", "tool", call.Name, "call_id", call.ID, "delegation_id", event.DelegationID)
	s.port.Event(ctx, "tool", call.Name, "")
	s.jobs <- call
	return nil
}
