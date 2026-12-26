package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func fixture(t *testing.T) *app {
	t.Helper()
	s, err := openSettings(filepath.Join(t.TempDir(), "data", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	return newApp(s, "a sufficiently long admin key")
}
func perform(h http.Handler, method, path, key string, data any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(data)
	r := httptest.NewRequest(method, path, bytes.NewReader(raw))
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestConfigAndAccess(t *testing.T) {
	a := fixture(t)
	h := a.routes()
	for _, tt := range []struct {
		path, key string
		code      int
	}{
		{"/", "", 200}, {"/api/config", "", 401}, {"/api/keys", a.device, 401}, {"/api/config", a.assistKey, 401},
		{"/api/assist/health", a.assistKey, 200}, {"/api/assist/health", a.device, 401}, {"/api/voice", a.assistKey, 401}, {"/api/keys", a.admin, 200},
	} {
		if w := perform(h, "GET", tt.path, tt.key, nil); w.Code != tt.code {
			t.Errorf("%s: %d", tt.path, w.Code)
		}
	}
	c := defaults()
	c.OpenAI = "private_openai"
	c.MCP[0].Token = "private_home"
	c.Hermes.Key = "private_hermes"
	for _, cfg := range []Config{c, c.public()} {
		w := perform(h, "PUT", "/api/config", a.admin, cfg)
		if w.Code != 200 || strings.Contains(w.Body.String(), "private_") {
			t.Fatal("save or redaction failed", w.Code)
		}
	}
	s, err := openSettings(a.cfg.path)
	if err != nil || s.current.OpenAI != c.OpenAI || s.current.MCP[0].Token != c.MCP[0].Token || s.current.Hermes.Key != c.Hermes.Key {
		t.Fatal("secret retention failed", err)
	}
	invalid := c.public()
	invalid.MCP[0].URL = "http://other.local/mcp"
	if a.cfg.save(invalid) == nil {
		t.Fatal("token reused on new endpoint")
	}
	if a.cfg.get().MCP[0].URL != c.MCP[0].URL {
		t.Fatal("failed save changed config")
	}
}

func TestContinuationSettings(t *testing.T) {
	a := fixture(t)
	path := a.cfg.path
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	legacy := []byte(`{"model":"live","voice":"marin","text_model":"text","idle_seconds":45}`)
	if err := os.WriteFile(path, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := openSettings(path)
	if err != nil || s.get().Continuation != 30 {
		t.Fatal("legacy configuration lost the default window", err)
	}
	a.cfg = s
	h := a.routes()
	c := s.get()
	for _, seconds := range []int{75, 300, 0, -1, 301} {
		c.Continuation = seconds
		w := perform(h, "PUT", "/api/config", a.admin, c)
		if seconds < 0 || seconds > 300 {
			if w.Code != 400 || s.get().Continuation != 0 {
				t.Fatalf("invalid window accepted: %d", seconds)
			}
			continue
		}
		var saved Config
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &saved) != nil || saved.Continuation != seconds || saved.Idle != 45 {
			t.Fatalf("wrong settings response: %s", w.Body.String())
		}
		reloaded, err := openSettings(path)
		if err != nil || reloaded.get().Continuation != seconds {
			t.Fatalf("window %d did not persist: %v", seconds, err)
		}
	}
}

func TestBrowserVoiceHandshake(t *testing.T) {
	a := fixture(t)
	srv := httptest.NewServer(a.routes())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, token := range []string{a.assistKey, a.admin} {
		ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/voice", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := wsjson.Write(ctx, ws, object{"type": "auth", "token": token}); err != nil {
			t.Fatal(err)
		}
		var msg struct{ Type, Message string }
		err = wsjson.Read(ctx, ws, &msg)
		if token == a.admin {
			if err != nil || msg.Type != "error" || !strings.Contains(msg.Message, "API key") {
				t.Fatalf("unexpected startup response: %+v %v", msg, err)
			}
			if wsjson.Read(ctx, ws, &msg) != nil || msg.Type != "end" {
				t.Fatal("missing session teardown")
			}
		} else if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("wrong key accepted: %v", err)
		}
		ws.CloseNow()
	}
}

func TestConversationIsolationAndExpiry(t *testing.T) {
	var store conversations
	h, _ := store.begin("first")
	if _, ok := store.begin("first"); ok {
		t.Fatal("accepted overlapping turn")
	}
	store.finish(h, "my light", "which room?")
	other, _ := store.begin("other")
	if len(other.items) != 0 || other.session == h.session {
		t.Fatal("context escaped to another chat")
	}
	h.expires = time.Now().Add(-time.Minute)
	fresh, _ := store.begin("first")
	if h == fresh || len(fresh.items) != 0 {
		t.Fatal("expired history retained")
	}
}

func TestAssistMCP(t *testing.T) {
	a := fixture(t)
	var calls, rounds atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			w.WriteHeader(204)
			return
		}
		var body object
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		switch r.URL.Path {
		case "/mcp":
			if r.Header.Get("Authorization") != "Bearer home-secret" {
				t.Error("MCP credentials")
			}
			if body["method"] != "initialize" && (r.Header.Get("Mcp-Session-Id") != "sid" || r.Header.Get("MCP-Protocol-Version") != "2025-06-18") {
				t.Error("missing MCP session")
			}
			var result object
			switch body["method"] {
			case "initialize":
				w.Header().Set("Mcp-Session-Id", "sid")
				result = object{"protocolVersion": "2025-06-18"}
			case "notifications/initialized":
				w.WriteHeader(202)
				return
			case "tools/list":
				name := "Forbidden"
				result = object{}
				if body["params"].(object)["cursor"] == "more" {
					name = "HassTurnOn"
				} else {
					result["nextCursor"] = "more"
				}
				result["tools"] = []object{{"name": name, "inputSchema": object{"type": "object"}}}
			case "tools/call":
				calls.Add(1)
				params := body["params"].(object)
				if params["name"] != "HassTurnOn" || params["arguments"].(object)["name"] != "desk" {
					t.Error("wrong MCP routing")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "event: message\ndata: {\"method\":\"notifications/progress\"}\n\ndata: {\"id\":%.0f,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"lamp on\"}]}}\n\n", body["id"])
				return
			default:
				t.Error("unexpected RPC method")
			}
			writeJSON(w, 200, object{"id": body["id"], "result": result})
		case "/responses":
			if r.Header.Get("Authorization") != "Bearer model-secret" {
				t.Error("OpenAI credentials")
			}
			tools := body["tools"].([]any)
			if len(tools) != 1 || tools[0].(object)["name"] != "home__HassTurnOn" {
				t.Error("allowlist")
			}
			input := body["input"].([]any)
			switch rounds.Add(1) {
			case 1:
				writeJSON(w, 200, object{"status": "completed", "output": []object{{"type": "function_call", "name": "home__HassTurnOn", "call_id": "c1", "arguments": `{"name":"desk"}`}}})
				return
			case 2:
				if len(input) != 3 || !strings.Contains(input[2].(object)["output"].(string), "lamp on") {
					t.Error("missing tool output")
				}
			case 3:
				if len(input) != 3 || input[1].(object)["content"] != "On." {
					t.Error("missing follow-up context")
				}
			}
			writeJSON(w, 200, object{"status": "completed", "output": []object{{"type": "message", "content": []object{{"type": "output_text", "text": "On."}}}}})
		default:
			t.Error("unexpected path")
		}
	}))
	defer backend.Close()
	a.apiURL = backend.URL
	c := defaults()
	c.OpenAI = "model-secret"
	c.MCP = []MCPConfig{{Name: "home", Enabled: true, URL: backend.URL + "/mcp", Token: "home-secret", Allow: []string{"HassTurnOn"}}}
	if err := a.cfg.save(c); err != nil {
		t.Fatal(err)
	}
	for _, msg := range []string{"turn on desk", "which one?"} {
		w := perform(a.routes(), "POST", "/api/assist", a.assistKey, turn{Text: msg, ID: "session"})
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"speech":"On."`) {
			t.Fatal(w.Body.String())
		}
	}
	if calls.Load() != 1 || rounds.Load() != 3 {
		t.Fatal("unexpected actions")
	}
}

func TestLiveDuplex(t *testing.T) {
	a := fixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	var calls atomic.Int32
	heard := make(chan struct{})
	done := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chat/completions" {
			calls.Add(1)
			if r.Header.Get("Authorization") != "Bearer hermes-key" || !strings.HasPrefix(r.Header.Get("X-Hermes-Session-Id"), "hearth-") {
				t.Error("Hermes session headers")
			}
			select {
			case <-heard:
			case <-ctx.Done():
				t.Error("audio stalled during tool")
				return
			}
			writeJSON(w, 200, object{"choices": []object{{"message": object{"content": "Research finished"}}}})
			return
		}
		defer close(done)
		if r.Header.Get("Authorization") != "Bearer live-key" {
			t.Error("missing live auth")
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.CloseNow()
		read := func(kind string) object {
			var m object
			if err := wsjson.Read(ctx, ws, &m); err != nil || m["type"] != kind {
				t.Errorf("expected %s got %v, %v", kind, m, err)
			}
			return m
		}
		start := read("session.start")
		raw, _ := json.Marshal(start)
		for _, s := range []string{"ask_hermes", "16000", "gpt-live-1.1", "responses"} {
			if !bytes.Contains(raw, []byte(s)) {
				t.Error("missing", s)
			}
		}
		wsjson.Write(ctx, ws, object{"type": "session.started"})
		// A quiet device sample (513) gets the 4x direct-start gain.
		if read("session.input_audio.append")["audio"] != "BAg=" {
			t.Error("mic bytes")
		}
		item := object{"type": "function_call", "name": "ask_hermes", "arguments": `{"task":"research"}`, "call_id": "c1"}
		for i := 0; i < 2; i++ {
			wsjson.Write(ctx, ws, object{"type": "response.event", "event": object{"type": "response.output_item.done", "item": item}})
		}
		wsjson.Write(ctx, ws, object{"type": "session.output_transcript.delta", "delta": "Working"})
		wsjson.Write(ctx, ws, object{"type": "session.output_audio.delta", "delta": "AwQ="})
		wsjson.Write(ctx, ws, object{"type": "session.input_transcript.delta", "delta": "Wait"})
		m := read("response.item.create")
		if result, ok := m["item"].(object); !ok || result["output"] != "Research finished" || result["call_id"] != "c1" {
			t.Error("bad tool result")
		}
		read("response.create")
		wsjson.Write(ctx, ws, object{"type": "session.closed"})
	}))
	defer upstream.Close()
	c := defaults()
	c.OpenAI = "live-key"
	c.Hermes = AgentConfig{true, upstream.URL, "hermes-key", "hermes-agent"}
	if err := a.cfg.save(c); err != nil {
		t.Fatal(err)
	}
	a.liveURL = "ws" + strings.TrimPrefix(upstream.URL, "http")
	srv := httptest.NewServer(a.routes())
	defer srv.Close()
	client, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/voice", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + a.device}}})
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseNow()
	if err = client.Write(ctx, websocket.MessageBinary, []byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for !got["end"] {
		typ, b, err := client.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if typ == websocket.MessageBinary {
			if !bytes.Equal(b, []byte{3, 4}) {
				t.Fatal("speaker bytes")
			}
			close(heard)
		} else {
			var msg struct{ Type string }
			json.Unmarshal(b, &msg)
			got[msg.Type] = true
		}
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("timed out")
	}
	if !got["ready"] || !got["clear"] || !got["tool"] || !got["transcript"] || calls.Load() != 1 {
		t.Fatalf("events: %v, calls: %d", got, calls.Load())
	}
}
