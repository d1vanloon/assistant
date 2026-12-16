package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type quietPort struct{}

func (quietPort) Microphone() <-chan []byte                           { return nil }
func (quietPort) Play(context.Context, []byte) error                  { return nil }
func (quietPort) Event(context.Context, string, string, string) error { return nil }

func TestVoiceIdleFallback(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	events := make(chan liveEvent, 2)
	events <- liveEvent{Type: "session.input_transcript.delta", Delta: "Turn on the lights"}
	events <- liveEvent{Type: "session.output_transcript.delta", Delta: "Which room?"}
	idle := replyQuietGap + 500*time.Millisecond
	start := time.Now()
	if err := bridge(ctx, quietPort{}, nil, events, nil, idle, nil); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil || time.Since(start) < idle {
		t.Fatal("without an end decision, clarification must wait for the configured idle timeout")
	}
}

func TestLiveEnding(t *testing.T) {
	for _, scenario := range []string{"standalone command", "follow-up and sign-off"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
			defer cancel()
			a := fixture(t)
			c := defaults()
			c.OpenAI = "test"
			c.Idle = 300
			actionDone := make(chan struct{})
			if scenario == "standalone command" {
				home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var msg object
					if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
						t.Error(err)
						return
					}
					var result object
					switch msg["method"] {
					case "initialize":
						result = object{"protocolVersion": "2025-06-18"}
					case "notifications/initialized":
						w.WriteHeader(202)
						return
					case "tools/list":
						result = object{"tools": []object{{"name": "TurnOn", "inputSchema": object{"type": "object"}}}}
					case "tools/call":
						select {
						case <-actionDone:
							result = object{"content": []object{{"type": "text", "text": "lights on"}}}
						case <-ctx.Done():
							return
						}
					}
					writeJSON(w, 200, object{"id": msg["id"], "result": result})
				}))
				defer home.Close()
				c.MCP = []MCPConfig{{Name: "home", Enabled: true, URL: home.URL}}
			}
			if err := a.cfg.save(c); err != nil {
				t.Fatal(err)
			}

			// Drive the upstream session directly to observe session.close.
			connected := make(chan *websocket.Conn, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				connected <- ws
			}))
			defer upstream.Close()
			a.liveURL = "ws" + strings.TrimPrefix(upstream.URL, "http")
			server := httptest.NewServer(a.routes())
			defer server.Close()
			client, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/api/voice",
				&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + a.device}}})
			if err != nil {
				t.Fatal(err)
			}
			defer client.CloseNow()
			var ws *websocket.Conn
			select {
			case ws = <-connected:
			case <-ctx.Done():
				t.Fatal("missing Live connection")
			}
			defer ws.CloseNow()
			read := func(kind string) object {
				t.Helper()
				var msg object
				if err := wsjson.Read(ctx, ws, &msg); err != nil || msg["type"] != kind {
					t.Fatalf("expected %s, got %v (%v)", kind, msg, err)
				}
				return msg
			}
			send := func(msg object) {
				t.Helper()
				if err := wsjson.Write(ctx, ws, msg); err != nil {
					t.Fatal(err)
				}
			}
			user := func(text string) { send(object{"type": "session.input_transcript.delta", "delta": text}) }
			reply := func(text string) { send(object{"type": "session.output_transcript.delta", "delta": text}) }
			delegate := func(id string) {
				send(object{"type": "session.delegation.created", "delegation": object{"id": id}})
			}
			finish := func(id, callID string, accepted bool) {
				t.Helper()
				item := functionCall{Type: "function_call", Name: endConversation, ID: callID, Arguments: "{}"}
				event := object{"type": "response.event", "delegation_id": id, "event": object{"type": "response.output_item.done", "item": item}}
				send(event)
				send(event) // Duplicate delivery must not start a second continuation.
				result := read("response.item.create")["item"].(object)
				if result["call_id"] != callID || strings.Contains(result["output"].(string), "will end") != accepted {
					t.Fatalf("unexpected ending decision: %v", result)
				}
			}

			session := read("session.start")["session"].(object)
			backend := session["delegation"].(object)["responses"].(object)
			tools := backend["tools"].([]any)
			if len(tools) == 0 || tools[len(tools)-1].(object)["name"] != endConversation ||
				!strings.Contains(backend["instructions"].(string), endConversation) ||
				!strings.Contains(session["instructions"].(string), endConversation) {
				t.Fatal("missing voice session control or instructions")
			}
			send(object{"type": "session.started"})
			if scenario == "standalone command" {
				user("Turn on the lights")
				delegate("lights")
				item := functionCall{Type: "function_call", Name: "home__TurnOn", ID: "action", Arguments: "{}"}
				send(object{"type": "response.event", "delegation_id": "lights", "event": object{"type": "response.output_item.done", "item": item}})
				finish("lights", "premature", false)
				close(actionDone)
				if result := read("response.item.create")["item"].(object); !strings.Contains(result["output"].(string), "lights on") {
					t.Fatalf("lost action result: %v", result)
				}
				read("response.create")
				finish("lights", "done", true)
				read("response.create")
				reply("Lights on.")
			} else {
				user("Tell me about my schedule")
				delegate("schedule")
				reply("You have a meeting at ten.")
				user("Thanks, and who is attending?")
				finish("schedule", "stale", false)
				read("response.create")
				delegate("guests")
				reply("Pat and Sam.")
				user("That's all.")
				delegate("goodbye")
				finish("goodbye", "first", true)
				read("response.create")
				reply("You're welcome.")
				user("Actually, one more question.")
				// Wait past the quiet gap and ensure we can still start a new turn.
				time.Sleep(replyQuietGap + 500*time.Millisecond)
				user("Is it in person?")
				reply("Yes.")
				user("That's all I needed, thanks.")
				delegate("signoff")
				finish("signoff", "final", true)
				read("response.create")
				reply("Any time.")
			}

			// Speech can outlast its caption. Silence should not prolong it.
			time.Sleep(750 * time.Millisecond)
			send(object{"type": "session.output_audio.delta", "delta": "AIA="})
			tail := time.Now()
			send(object{"type": "session.output_audio.delta", "delta": "AAA="})
			read("session.close")
			if time.Since(tail) < replyQuietGap {
				t.Fatal("closed during the final reply")
			}
			send(object{"type": "session.closed"})
			heard := false
			for {
				kind, data, err := client.Read(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if kind == websocket.MessageBinary {
					heard = heard || string(data) == "\x00\x80"
					continue
				}
				switch {
				case strings.Contains(string(data), `"type":"end"`):
					if !heard {
						t.Fatal("lost final audio")
					}
					return
				case strings.Contains(string(data), `"type":"error"`), strings.Contains(string(data), endConversation):
					t.Fatalf("unexpected client event: %s", data)
				}
			}
		})
	}
}
