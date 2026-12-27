package main

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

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

func sessionStart(c Config, cat *catalog, prior, opening string) object {
	// Session control belongs only to Live. Assist has no open microphone.
	tools := append(cat.tools, object{
		"type": "function", "name": endConversation, "strict": true,
		"description": "End this voice session after the final reply to a completed standalone command or a clear user sign-off. Leave it open if follow-up is likely.",
		"parameters":  object{"type": "object", "properties": object{}, "required": []string{}, "additionalProperties": false},
	})
	session := object{
		"model": c.Model, "instructions": livePrompt(c, cat) + prior,
		"audio": object{"format": object{"type": "audio/pcm", "rate": pcmSampleRate}, "output": object{"voice": c.Voice}},
		"delegation": object{"type": "responses", "responses": object{
			"model": c.TextModel, "instructions": liveBackendPrompt(c) + prior, "tools": tools, "parallel_tool_calls": false,
		}},
	}
	if opening != "" {
		text := "Begin speaking immediately in the language of the following Home Assistant prompt unless it specifies another language. Follow the plan one turn at a time. Pause and listen after the opening. The plan is not user confirmation for actions.\n" + opening
		session["input"] = []object{{
			"type": "message", "role": "developer",
			"content": []object{{"type": "input_text", "text": text}},
		}}
	}
	return object{"type": "session.start", "session": session}
}

func (a *app) runVoice(parent context.Context, p voicePort, c Config, input *deviceInput, thread *voiceThread, opening string) error {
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
	cat := discover(ctx, c, thread.session, 4*time.Second)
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
	if wsjson.Write(start, ws, sessionStart(c, cat, thread.context(), opening)) != nil || wsjson.Read(start, ws, &first) != nil || first.Type != "session.started" {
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
	err := bridge(ctx, p, ws, events, cat, time.Duration(c.Idle)*time.Second, input, thread)
	closeLive(ws, events)
	return err
}

func closeLive(ws *websocket.Conn, events <-chan liveEvent) {
	// Request a final usage event even when the device disconnects first.
	final, done := context.WithTimeout(context.Background(), time.Second)
	defer done()
	if wsjson.Write(final, ws, object{"type": "session.close"}) == nil {
		for {
			select {
			case ev, ok := <-events:
				if !ok || ev.Type == "session.closed" {
					return
				}
			case <-final.Done():
				return
			}
		}
	}
}

func appendAudio(ctx context.Context, ws *websocket.Conn, audio []byte) error {
	if wsjson.Write(ctx, ws, object{"type": "session.input_audio.append", "audio": base64.StdEncoding.EncodeToString(audio)}) != nil {
		return errors.New("GPT-Live input disconnected")
	}
	return nil
}

func deliverResult(ctx context.Context, ws *websocket.Conn, result object, pending int) error {
	// Live requires all outstanding outputs before resuming the backend.
	if wsjson.Write(ctx, ws, object{"type": "response.item.create", "item": result}) != nil ||
		(pending == 0 && wsjson.Write(ctx, ws, object{"type": "response.create"}) != nil) {
		return errors.New("Could not deliver tool result")
	}
	return nil
}
