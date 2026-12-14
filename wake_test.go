package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestWakeSettings(t *testing.T) {
	a := fixture(t)
	c := defaults()
	c.WakePhrases = []string{"  HEY   Willow ", "okay computer"}
	if err := a.cfg.save(c); err != nil {
		t.Fatal(err)
	}
	s, err := openSettings(a.cfg.path)
	if err != nil || strings.Join(s.get().public().WakePhrases, ",") != "hey willow,okay computer" {
		t.Fatalf("wake phrase persistence: %v", err)
	}
	for _, invalid := range [][]string{{""}, {"!"}, {"hey.*"}, {"a b c d e f"}, {strings.Repeat("a", 65)}, make([]string, 11)} {
		c.WakePhrases = invalid
		if a.cfg.save(c) == nil {
			t.Errorf("accepted %q", invalid)
		}
	}
}

var willow = []wakeWord{{" Hey,", 0.5, 0.8}, {" Willow!", 1, 0.6}, {" turn", 1.2, 0.9}}

func TestWakeOffset(t *testing.T) {
	for _, tt := range []struct {
		phrase string
		words  []wakeWord
	}{
		{"hey will", willow},
		{"willow", willow},
		{"hey willow", willow[:1]},
		{"hey willow", []wakeWord{{"hey", 0.5, 0.9}, {"willow", 1, 0.1}}},
		{"hey willow", []wakeWord{{"hey", 0.5, 0.9}, {"willow", 0.4, 0.9}}},
		{"hey", []wakeWord{{"hey", 0.5, 0.65}}},
		{"hey", []wakeWord{{"hey", 2.5, 1}}},
		{"hey", nil},
	} {
		if _, ok := wakeOffset(tt.words, []string{tt.phrase}); ok {
			t.Errorf("false match %q on %v", tt.phrase, tt.words)
		}
	}
	if offset, ok := wakeOffset(willow, []string{"hey", "hey willow"}); !ok || offset != 28160 {
		t.Fatalf("wrong command boundary %d, %v", offset, ok)
	}
}

func TestParakeetWake(t *testing.T) {
	// Split tokens and trailing punctuation have already been grouped by the verifier.
	words := []wakeWord{{"Hey", 0.72, 0.999}, {"Jarvis,", 1.36, 0.999}, {"turn", 1.84, 0.999}}
	if offset, ok := wakeOffset(words, []string{"hey jarvis"}); !ok || offset != 39680 {
		t.Fatalf("wrong Jarvis boundary %d, %v", offset, ok)
	}
	for _, spelling := range []string{"OK,", "Okay"} {
		words[0].Text = spelling
		for _, phrase := range []string{"ok jarvis", "okay jarvis"} {
			if _, ok := wakeOffset(words, []string{phrase}); !ok {
				t.Errorf("%q did not match %q", spelling, phrase)
			}
		}
	}
	for _, text := range []string{"Okayish", "Okra", "Okay then"} {
		words[0].Text = text
		if _, ok := wakeOffset(words, []string{"ok jarvis"}); ok {
			t.Errorf("false match on %q", text)
		}
	}
}

func dialWake(t *testing.T, ctx context.Context, a *app, clip []byte) *websocket.Conn {
	t.Helper()
	srv := httptest.NewServer(a.routes())
	t.Cleanup(srv.Close)
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/voice/wake",
		&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + a.device}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	for len(clip) > 0 {
		n := min(len(clip), wakeFrameBytes)
		if err := ws.Write(ctx, websocket.MessageBinary, clip[:n]); err != nil {
			t.Fatal(err)
		}
		clip = clip[n:]
	}
	return ws
}

func TestWakeConfigurationErrors(t *testing.T) {
	for _, tt := range []struct {
		phrases []string
		url     string
		want    string
	}{
		{nil, "http://wake:8090", "wake phrase"},
		{[]string{"hey jarvis"}, "", "HEARTH_WAKE_URL"},
	} {
		a := &app{wakeURL: tt.url}
		_, err := a.verifyWake(context.Background(), nil, tt.phrases)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("expected guidance about %q, got %v", tt.want, err)
		}
	}
}

func TestWakeRejectedBeforeDiscoveryOrLive(t *testing.T) {
	a := fixture(t)
	anon := httptest.NewRecorder()
	a.routes().ServeHTTP(anon, httptest.NewRequest("GET", "/api/voice/wake", nil))
	if anon.Code != 401 {
		t.Fatal("wake endpoint must not accept browser authentication")
	}
	for _, key := range []string{a.admin, a.assistKey} {
		if w := perform(a.routes(), "GET", "/api/voice/wake", key, nil); w.Code != 401 {
			t.Fatal("wake endpoint requires a device key")
		}
	}
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(500)
	}))
	defer upstream.Close()
	a.liveURL = "ws" + strings.TrimPrefix(upstream.URL, "http")
	c := defaults()
	c.OpenAI = "fake"
	c.MCP[0].Enabled, c.MCP[0].URL = true, upstream.URL
	c.WakePhrases = []string{"hey willow"}
	if err := a.cfg.save(c); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, response string
		status, size   int
		wantError      bool
	}{
		{"other phrase", `{"words":[{"text":"hello","end":0.7,"confidence":1}]}`, 200, wakeClipBytes, false},
		{"silence", `{"words":[]}`, 200, wakeClipBytes, false},
		{"unavailable", `{}`, 503, wakeClipBytes, true},
		{"malformed", `{"words":`, 200, wakeClipBytes, true},
		{"wrong frame size", "", 200, 2, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.size != wakeClipBytes {
					t.Error("invalid audio reached verifier")
				}
				if id, err := hex.DecodeString(r.Header.Get("X-Hearth-Session-ID")); err != nil || len(id) != 16 {
					t.Error("wake request is missing a valid session ID")
				}
				w.WriteHeader(tt.status)
				io.WriteString(w, tt.response)
			}))
			defer local.Close()
			a.wakeURL = local.URL
			ws := dialWake(t, ctx, a, make([]byte, tt.size))
			var msg struct{ Type string }
			if tt.wantError && (wsjson.Read(ctx, ws, &msg) != nil || msg.Type != "error") {
				t.Fatal("expected verification error")
			}
			if err := wsjson.Read(ctx, ws, &msg); err != nil || msg.Type != "end" || calls.Load() != 0 {
				t.Fatalf("expected end without upstream calls, got %v %v calls=%d", msg, err, calls.Load())
			}
		})
	}
}

func TestWakeDisconnectCancelsVerifier(t *testing.T) {
	a := fixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	started, stopped := make(chan struct{}), make(chan struct{})
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		close(started)
		select {
		case <-r.Context().Done():
			close(stopped)
		case <-ctx.Done():
		}
	}))
	defer local.Close()
	a.wakeURL = local.URL
	c := defaults()
	c.WakePhrases = []string{"hey willow"}
	if err := a.cfg.save(c); err != nil {
		t.Fatal(err)
	}
	ws := dialWake(t, ctx, a, make([]byte, wakeClipBytes))
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("verification never started")
	}
	ws.CloseNow()
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("verification request survived device disconnect")
	}
}

func TestVerifiedWakeReplaysCommand(t *testing.T) {
	a := fixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clip := make([]byte, wakeClipBytes)
	for i := range clip {
		clip[i] = byte(i % 251)
	}
	later := []byte{1, 2, 3, 4}
	var verified atomic.Bool
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(b, clip) || r.URL.Path != "/transcribe" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected verification request")
		}
		verified.Store(true)
		writeJSON(w, 200, object{"words": willow})
	}))
	defer local.Close()
	a.wakeURL = local.URL
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !verified.Load() {
			t.Error("opened Live before verification")
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.CloseNow()
		ws.SetReadLimit(128 << 10)
		var start object
		if wsjson.Read(ctx, ws, &start) != nil || start["type"] != "session.start" {
			t.Error("missing start")
			return
		}
		wsjson.Write(ctx, ws, object{"type": "session.started"})
		for _, expected := range [][]byte{clip[28160:], later} {
			var msg struct{ Type, Audio string }
			if wsjson.Read(ctx, ws, &msg) != nil || msg.Type != "session.input_audio.append" || msg.Audio != base64.StdEncoding.EncodeToString(expected) {
				t.Error("lost, duplicated or reordered audio")
				return
			}
		}
		wsjson.Write(ctx, ws, object{"type": "session.closed"})
	}))
	defer upstream.Close()
	a.liveURL = "ws" + strings.TrimPrefix(upstream.URL, "http")
	c := defaults()
	c.WakePhrases = []string{"hey willow"}
	c.OpenAI = "fake"
	if err := a.cfg.save(c); err != nil {
		t.Fatal(err)
	}
	ws := dialWake(t, ctx, a, clip)
	for _, want := range []string{"ready", "listening", "end"} {
		var msg struct{ Type string }
		if err := wsjson.Read(ctx, ws, &msg); err != nil || msg.Type != want {
			t.Fatalf("expected %s, got %v %v", want, msg, err)
		}
		if want == "ready" {
			if err := ws.Write(ctx, websocket.MessageBinary, later); err != nil {
				t.Fatal(err)
			}
		}
	}
}
