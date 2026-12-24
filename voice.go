package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// A transport supplies a continuous PCM16LE mono stream at 16 kHz. Its reader
// cancels the context on disconnect, including while tools or the model start.
type voicePort interface {
	Microphone() <-chan []byte
	Play(context.Context, []byte) error
	Event(context.Context, string, string, string) error
}
type socketPort struct {
	conn           *websocket.Conn
	frames         chan []byte
	received       atomic.Int64
	verifiedDevice bool
	duckUntil      atomic.Int64
}

func (p *socketPort) Microphone() <-chan []byte { return p.frames }
func (p *socketPort) Play(ctx context.Context, b []byte) error {
	for len(b) > 0 {
		n := min(1280, len(b))
		if err := p.conn.Write(ctx, websocket.MessageBinary, b[:n]); err != nil {
			return err
		}
		if p.verifiedDevice && audiblePCM(b[:n]) {
			p.duckUntil.Store(time.Now().Add(350 * time.Millisecond).UnixMilli())
		}
		b = b[n:]
	}
	return nil
}
func (p *socketPort) Event(ctx context.Context, kind, message, role string) error {
	return wsjson.Write(ctx, p.conn, object{"type": kind, "message": message, "role": role})
}
func (p *socketPort) capture(ctx context.Context, cancel context.CancelFunc) {
	defer cancel()
	for {
		typ, b, err := p.conn.Read(ctx)
		if err != nil {
			if ctx.Err() == nil {
				sessionLog(ctx).Info("voice_transport_closed", "close_status", int(websocket.CloseStatus(err)))
			}
			return
		}
		if typ != websocket.MessageBinary || len(b) == 0 || len(b)%2 != 0 {
			sessionLog(ctx).Warn("voice_microphone_frame_rejected", "message_type", int(typ), "audio_bytes", len(b))
			return
		}
		p.received.Add(int64(len(b)))
		// Attenuate residual speaker echo at capture time. The paced input
		// stream can still be seconds behind, carrying the original command.
		if p.verifiedDevice && time.Now().UnixMilli() < p.duckUntil.Load() {
			attenuatePlaybackLeak(b)
		}
		select {
		case p.frames <- b:
		case <-ctx.Done():
			return
		}
	}
}

func (a *app) voice(w http.ResponseWriter, r *http.Request) {
	wake := r.URL.Path == wakePath
	key := r.Header.Get("Authorization")
	source := "browser"
	if wake {
		source = "voice_pe_verifier"
	} else if key != "" {
		source = "device"
	}
	parent := withSessionLog(r.Context(), randomID(), "voice", "source", source)
	log := sessionLog(parent)
	if (wake || key != "") && !matches(key, a.device) {
		log.Warn("voice_auth_rejected")
		fail(w, 401, "invalid device key")
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		log.Warn("voice_upgrade_failed")
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(16384)
	if key == "" {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		var auth struct{ Type, Token string }
		err := wsjson.Read(ctx, ws, &auth)
		cancel()
		if err != nil || auth.Type != "auth" || !matches("Bearer "+auth.Token, a.admin) {
			log.Warn("voice_auth_rejected")
			ws.Close(websocket.StatusPolicyViolation, "invalid admin key")
			return
		}
	}
	p := &socketPort{conn: ws, frames: make(chan []byte, 256), verifiedDevice: wake}
	ctx, cancel := context.WithTimeout(parent, 20*time.Minute)
	defer cancel()
	log.Info("voice_session_started")
	start := time.Now()
	go p.capture(ctx, cancel)
	c := a.cfg.get()
	var input *deviceInput
	// Older devices send unamplified PCM16 and omit this header.
	micGain, _ := strconv.Atoi(r.Header.Get("X-Hearth-Mic-Gain"))
	if micGain < 1 || micGain > 64 {
		micGain = 1
	}
	if wake {
		input, err = a.verifyWake(ctx, p, c.WakePhrases, r.URL.Query().Get("trigger"), micGain)
	} else if key != "" {
		// Button and local-model starts have no wake clip for calibration.
		input = &deviceInput{gain: max(1, 4/micGain)}
	}
	if err == nil && ctx.Err() == nil && (!wake || input != nil) {
		if input != nil {
			input.received = &p.received
		}
		err = a.runVoice(ctx, p, c, input)
	}
	duration := time.Since(start).Milliseconds()
	switch {
	case ctx.Err() != nil:
		log.Info("voice_session_ended", "duration_ms", duration, "reason", ctx.Err())
	case err != nil:
		log.Warn("voice_session_failed", "duration_ms", duration, "reason", err)
	default:
		log.Info("voice_session_ended", "duration_ms", duration)
	}
	final, done := context.WithTimeout(context.Background(), 2*time.Second)
	defer done()
	if err != nil && ctx.Err() == nil {
		p.Event(final, "error", err.Error(), "")
	}
	p.Event(final, "end", "", "")
	ws.Close(websocket.StatusNormalClosure, "session ended")
}

type liveEvent struct {
	Type, Delta  string
	DelegationID string `json:"delegation_id"`
	Delegation   struct{ ID string }
	Event        struct {
		Type string
		Item functionCall
	}
}

const endConversation = "end_conversation"

func sessionStart(c Config, cat *catalog) object {
	// Session control belongs only to Live. Assist has no open microphone.
	tools := append(cat.tools, object{
		"type": "function", "name": endConversation, "strict": true,
		"description": "End this voice session after the final reply to a completed standalone command or a clear user sign-off. Leave it open if follow-up is likely.",
		"parameters":  object{"type": "object", "properties": object{}, "required": []string{}, "additionalProperties": false},
	})
	return object{"type": "session.start", "session": object{
		"model": c.Model, "instructions": livePrompt(c, cat),
		"audio": object{"format": object{"type": "audio/pcm", "rate": 16000}, "output": object{"voice": c.Voice}},
		"delegation": object{"type": "responses", "responses": object{
			"model": c.TextModel, "instructions": liveBackendPrompt(c), "tools": tools, "parallel_tool_calls": false,
		}},
	}}
}
func (a *app) runVoice(parent context.Context, p voicePort, c Config, input *deviceInput) error {
	log := sessionLog(parent)
	if c.OpenAI == "" {
		return errors.New("Add an OpenAI API key in Settings to start talking.")
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	// Discover local services concurrently with the upstream handshake.
	start, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	type connection struct {
		ws     *websocket.Conn
		status int
		err    error
	}
	connecting := time.Now()
	log.Info("live_session_connecting", "model", c.Model, "delegate_model", c.TextModel)
	result := make(chan connection, 1)
	go func() {
		ws, res, err := websocket.Dial(start, a.liveURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + c.OpenAI}}, HTTPClient: outbound})
		status := 0
		if res != nil {
			status = res.StatusCode
		}
		result <- connection{ws, status, err}
	}()
	cat := discover(ctx, c, randomID(), 4*time.Second)
	defer cat.close()
	conn := <-result
	if conn.err != nil {
		log.Warn("live_handshake_failed", "http_status", conn.status, "duration_ms", time.Since(connecting).Milliseconds())
		return errors.New("Cannot connect to GPT-Live. Check API access and the network.")
	}
	ws := conn.ws
	defer ws.CloseNow()
	ws.SetReadLimit(4 << 20)
	var first liveEvent
	if wsjson.Write(start, ws, sessionStart(c, cat)) != nil || wsjson.Read(start, ws, &first) != nil || first.Type != "session.started" {
		return errors.New("GPT-Live rejected the session. Check the models, voice and tool settings.")
	}
	log.Info("live_session_ready", "tool_count", len(cat.tools)+1, "duration_ms", time.Since(connecting).Milliseconds())
	// Release the device immediately. The paced reader prepends the wake
	// tail to the microphone stream while the duplex bridge handles replies.
	stop()
	if p.Event(ctx, "ready", "", "") != nil {
		return nil
	}
	events := make(chan liveEvent, 16)
	go func() {
		defer close(events)
		for {
			var e liveEvent
			if err := wsjson.Read(ctx, ws, &e); err != nil {
				if ctx.Err() == nil {
					log.Info("live_stream_closed", "close_status", int(websocket.CloseStatus(err)))
				}
				return
			}
			select {
			case events <- e:
			case <-ctx.Done():
				return
			}
		}
	}()
	err := bridge(ctx, p, ws, events, cat, time.Duration(c.Idle)*time.Second, input)
	// Request a final usage event even when the device disconnects first.
	final, done := context.WithTimeout(context.Background(), time.Second)
	defer done()
	if wsjson.Write(final, ws, object{"type": "session.close"}) == nil {
		for {
			select {
			case ev, ok := <-events:
				if !ok || ev.Type == "session.closed" {
					return err
				}
			case <-final.Done():
				return err
			}
		}
	}
	return err
}

func appendAudio(ctx context.Context, ws *websocket.Conn, audio []byte) error {
	if wsjson.Write(ctx, ws, object{"type": "session.input_audio.append", "audio": base64.StdEncoding.EncodeToString(audio)}) != nil {
		return errors.New("GPT-Live input disconnected")
	}
	return nil
}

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

func audiblePCM(data []byte) bool {
	for len(data) >= 2 {
		sample := int16(binary.LittleEndian.Uint16(data))
		if sample > 256 || sample < -256 {
			return true
		}
		data = data[2:]
	}
	return false
}

func deliverResult(ctx context.Context, ws *websocket.Conn, result object, pending int) error {
	// Live requires all outstanding outputs before resuming the backend.
	if wsjson.Write(ctx, ws, object{"type": "response.item.create", "item": result}) != nil ||
		(pending == 0 && wsjson.Write(ctx, ws, object{"type": "response.create"}) != nil) {
		return errors.New("Could not deliver tool result")
	}
	return nil
}

// Live can deliver the last word of the question just after starting its
// answer. Only allow this overlap at the start, never extend it per delta.
func overlapsQuestion(previousInput, replyStart, now time.Time) bool {
	return !previousInput.IsZero() && !previousInput.After(replyStart) &&
		replyStart.Sub(previousInput) <= 500*time.Millisecond &&
		now.Sub(replyStart) <= 500*time.Millisecond
}

func bridge(ctx context.Context, p voicePort, ws *websocket.Conn, events <-chan liveEvent, cat *catalog, idle time.Duration, input *deviceInput) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	log := sessionLog(ctx)
	includeText := logConversationText()
	mic := p.Microphone()
	var levels audioLevels
	if input != nil {
		mic = input.stream(ctx, mic)
		defer levels.report(log, "voice_audio_summary", input)
	}
	// One serialized worker keeps actions ordered without ever blocking audio.
	jobs := make(chan functionCall, 8)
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
	seen := map[string]bool{}
	pending := 0
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	last := time.Now()
	checkInput := last.Add(3 * time.Second)
	var spoken time.Time
	var previousInput, replyStart time.Time
	var ending voiceEnding
	state := ""
	lastTranscriptRole := ""
	var lastTranscript time.Time
	report := func(s string) {
		if state != s {
			state = s
			log.Info("voice_state_changed", "state", s)
			p.Event(ctx, s, "", "")
		}
	}
	report("listening")
	for {
		select {
		case <-ctx.Done():
			return nil
		case now := <-tick.C:
			if input != nil && !checkInput.IsZero() && !now.Before(checkInput) {
				levels.report(log, "voice_audio_progress", input)
				checkInput = time.Time{}
			}
			closing := !ending.deadline.IsZero()
			if pending == 0 && (now.Sub(last) > idle || (closing && !now.Before(ending.deadline))) {
				reason := "idle_timeout"
				if closing && !now.Before(ending.deadline) {
					reason = "final_reply_finished"
				}
				log.Info("voice_session_closing", "reason", reason)
				return nil
			}
			if !closing && now.Sub(spoken) > 500*time.Millisecond {
				if pending > 0 {
					report("thinking")
				} else {
					report("listening")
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
				levels.inputBytes += len(audio)
				levels.inputPeak = max(levels.inputPeak, pcmPeak(audio))
			}
		case result := <-results:
			pending--
			last = time.Now()
			if err := deliverResult(ctx, ws, result, pending); err != nil {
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
				if event.Delta == "" {
					continue
				}
				last = time.Now()
				role := "assistant"
				if event.Type == "session.input_transcript.delta" {
					role = "user"
					// Never close on a stale delegation, even during overlap.
					ending = voiceEnding{}
					if input == nil || state != "speaking" || !overlapsQuestion(previousInput, replyStart, last) {
						previousInput = last
						if state == "speaking" {
							p.Event(ctx, "clear", "", "")
							spoken = time.Time{}
							report("listening")
						}
					}
				} else {
					if state != "speaking" {
						replyStart = last
					}
					spoken = last
					if !ending.deadline.IsZero() {
						ending.deadline = last.Add(replyQuietGap)
					}
					report("speaking")
				}
				if role != lastTranscriptRole || last.Sub(lastTranscript) > replyQuietGap {
					log.Info("voice_speech_detected", "role", role)
				}
				lastTranscriptRole, lastTranscript = role, last
				if includeText {
					log.Info("voice_transcript_delta", "role", role, "text", event.Delta)
				}
				p.Event(ctx, "transcript", event.Delta, role)
			case "session.output_audio.delta":
				data, err := base64.StdEncoding.DecodeString(event.Delta)
				if err != nil || len(data)%2 != 0 {
					return errors.New("Invalid Live audio")
				}
				if p.Play(ctx, data) != nil {
					log.Info("voice_session_closing", "reason", "playback_disconnected")
					return nil
				}
				if input != nil {
					levels.outputBytes += len(data)
					levels.outputPeak = max(levels.outputPeak, pcmPeak(data))
				}
				if !ending.deadline.IsZero() && audiblePCM(data) {
					last = time.Now()
					ending.deadline = last.Add(replyQuietGap)
				}
			case "session.delegation.created":
				log.Info("live_delegation_started", "delegation_id", event.Delegation.ID)
				last = time.Now()
				ending = voiceEnding{delegationID: event.Delegation.ID}
				report("thinking")
			case "response.event":
				e := event.Event
				if e.Type == "response.failed" {
					return errors.New("The delegated model failed. Check the text model.")
				}
				if e.Type != "response.output_item.done" || e.Item.Type != "function_call" {
					continue
				}
				call := e.Item
				if call.ID == "" || seen[call.ID] {
					continue
				}
				if len(seen) >= 64 || (pending >= 8 && call.Name != endConversation) {
					return errors.New("Session tool limit reached")
				}
				seen[call.ID] = true
				last = time.Now()
				if call.Name == endConversation {
					delegation := ending.delegationID
					result := ending.request(event, pending, last)
					log.Info("voice_end_requested", "tool", call.Name, "call_id", call.ID, "close_scheduled", delegation != "" && ending.delegationID == "")
					if err := deliverResult(ctx, ws, result, pending); err != nil {
						return err
					}
					continue
				}
				ending.deadline = time.Time{}
				pending++
				log.Info("voice_tool_queued", "tool", call.Name, "call_id", call.ID, "delegation_id", event.DelegationID)
				p.Event(ctx, "tool", call.Name, "")
				jobs <- call
			}
		}
	}
}
