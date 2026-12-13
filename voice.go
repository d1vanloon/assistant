package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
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
	conn   *websocket.Conn
	frames chan []byte
}

func (p *socketPort) Microphone() <-chan []byte { return p.frames }
func (p *socketPort) Play(ctx context.Context, b []byte) error {
	for len(b) > 0 {
		n := min(1280, len(b))
		if err := p.conn.Write(ctx, websocket.MessageBinary, b[:n]); err != nil {
			return err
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
		if err != nil || typ != websocket.MessageBinary || len(b) == 0 || len(b)%2 != 0 {
			return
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
	if (wake || key != "") && !matches(key, a.device) {
		fail(w, 401, "invalid device key")
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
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
			ws.Close(websocket.StatusPolicyViolation, "invalid admin key")
			return
		}
	}
	p := &socketPort{conn: ws, frames: make(chan []byte, 256)}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Minute)
	defer cancel()
	go p.capture(ctx, cancel)
	c := a.cfg.get()
	var initial []byte
	if wake {
		initial, err = a.verifyWake(ctx, p, c.WakePhrases)
	}
	if err == nil && ctx.Err() == nil && (!wake || initial != nil) {
		err = a.runVoice(ctx, p, c, initial)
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
func (a *app) runVoice(parent context.Context, p voicePort, c Config, initial []byte) error {
	if c.OpenAI == "" {
		return errors.New("Add an OpenAI API key in Settings to start talking.")
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	// Discover local services concurrently with the upstream handshake.
	start, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	type connection struct {
		ws  *websocket.Conn
		err error
	}
	result := make(chan connection, 1)
	go func() {
		ws, _, err := websocket.Dial(start, a.liveURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + c.OpenAI}}, HTTPClient: outbound})
		result <- connection{ws, err}
	}()
	cat := discover(ctx, c, randomID(), 4*time.Second)
	defer cat.close()
	conn := <-result
	if conn.err != nil {
		return errors.New("Cannot connect to GPT-Live. Check API access and the network.")
	}
	ws := conn.ws
	defer ws.CloseNow()
	ws.SetReadLimit(4 << 20)
	var first liveEvent
	if wsjson.Write(start, ws, sessionStart(c, cat)) != nil || wsjson.Read(start, ws, &first) != nil || first.Type != "session.started" {
		return errors.New("GPT-Live rejected the session. Check the models, voice and tool settings.")
	}
	// Send the command already captured in the wake window before allowing
	// the device to release the rest of its buffered audio.
	if len(initial) > 0 {
		if err := appendAudio(start, ws, initial); err != nil {
			return err
		}
	}
	stop()
	if p.Event(ctx, "ready", "", "") != nil {
		return nil
	}
	events := make(chan liveEvent, 16)
	go func() {
		defer close(events)
		for {
			var e liveEvent
			if wsjson.Read(ctx, ws, &e) != nil {
				return
			}
			select {
			case events <- e:
			case <-ctx.Done():
				return
			}
		}
	}()
	err := bridge(ctx, p, ws, events, cat, time.Duration(c.Idle)*time.Second)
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

func bridge(ctx context.Context, p voicePort, ws *websocket.Conn, events <-chan liveEvent, cat *catalog, idle time.Duration) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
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
	var spoken time.Time
	var ending voiceEnding
	state := ""
	report := func(s string) {
		if state != s {
			state = s
			p.Event(ctx, s, "", "")
		}
	}
	report("listening")
	for {
		select {
		case <-ctx.Done():
			return nil
		case now := <-tick.C:
			closing := !ending.deadline.IsZero()
			if pending == 0 && (now.Sub(last) > idle || (closing && !now.Before(ending.deadline))) {
				return nil
			}
			if !closing && now.Sub(spoken) > 500*time.Millisecond {
				if pending > 0 {
					report("thinking")
				} else {
					report("listening")
				}
			}
		case audio := <-p.Microphone():
			if err := appendAudio(ctx, ws, audio); err != nil {
				return err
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
					// A follow-up supersedes even a still-in-flight close decision.
					ending = voiceEnding{}
					if state == "speaking" {
						p.Event(ctx, "clear", "", "")
						spoken = time.Time{}
						report("listening")
					}
				} else {
					spoken = last
					if !ending.deadline.IsZero() {
						ending.deadline = last.Add(replyQuietGap)
					}
					report("speaking")
				}
				p.Event(ctx, "transcript", event.Delta, role)
			case "session.output_audio.delta":
				data, err := base64.StdEncoding.DecodeString(event.Delta)
				if err != nil || len(data)%2 != 0 {
					return errors.New("Invalid Live audio")
				}
				if p.Play(ctx, data) != nil {
					return nil
				}
				if !ending.deadline.IsZero() && audiblePCM(data) {
					last = time.Now()
					ending.deadline = last.Add(replyQuietGap)
				}
			case "session.delegation.created":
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
					result := ending.request(event, pending, last)
					if err := deliverResult(ctx, ws, result, pending); err != nil {
						return err
					}
					continue
				}
				ending.deadline = time.Time{}
				pending++
				p.Event(ctx, "tool", call.Name, "")
				jobs <- call
			}
		}
	}
}
