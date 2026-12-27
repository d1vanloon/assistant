package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func connectSpeaker(t *testing.T, ctx context.Context, a *app, id string) (*websocket.Conn, string, deviceStatus) {
	t.Helper()
	server := httptest.NewServer(a.routes())
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/voice/control/" + id
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + a.device}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	status := deviceStatus{Enabled: true, Phase: "idle", Volume: 0.6}
	if err := wsjson.Write(ctx, conn, status); err != nil {
		t.Fatal(err)
	}
	for {
		if _, ok := a.speakers.online.Load(id); ok {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("did not register")
		}
		time.Sleep(time.Millisecond)
	}

	return conn, strings.TrimSuffix(url, "/control/"+id), status
}

func TestSpeakerControl(t *testing.T) {
	a := fixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const id = "001122abcdef"
	conn, _, status := connectSpeaker(t, ctx, a, id)
	req := httptest.NewRequestWithContext(ctx, "GET", "/api/assist/devices", nil)
	req.Header.Set("Authorization", "Bearer "+a.assistKey)
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	var inventory struct {
		Sessions int
		Devices  map[string]deviceStatus
	}
	if err := json.Unmarshal(w.Body.Bytes(), &inventory); err != nil || inventory.Devices[id] != status || inventory.Sessions != 0 {
		t.Fatalf("inventory: %s", w.Body)
	}
	post := func(key, body string) int {
		req := httptest.NewRequestWithContext(ctx, "POST", "/api/assist/devices/"+id, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, req)
		return w.Code
	}
	if post(a.device, `{"action":"start"}`) != 401 || post(a.assistKey, `{"action":"volume","volume":2}`) != 400 {
		t.Fatal("unexpected authorization or command validation")
	}
	for _, body := range []string{`{"action":"start","prompt":" "}`, `{"action":"stop","prompt":"oops"}`, `{"action":"start","prompt":"` + strings.Repeat("x", 4097) + `"}`} {
		if post(a.assistKey, body) != 400 {
			t.Fatal("invalid prompt accepted")
		}
	}
	result := make(chan int, 1)
	for _, action := range []string{"start", "chime"} {
		body := `{"action":"chime"}`
		if action == "start" {
			body = `{"action":"start","prompt":"Rejected"}`
		}
		go func() { result <- post(a.assistKey, body) }()
		var cmd deviceCommand
		if err := wsjson.Read(ctx, conn, &cmd); err != nil {
			t.Fatal(err)
		}
		if cmd.Prompt != nil {
			t.Fatal("prompt leaked to device")
		}
		status.Ack = cmd.Seq
		status.OK = action == "chime"
		status.Playing = status.OK
		if err := wsjson.Write(ctx, conn, status); err != nil {
			t.Fatal(err)
		}
		if got := <-result; got != map[string]int{"start": 409, "chime": 200}[action] {
			t.Fatalf("%s returned %d", action, got)
		}
		if a.speakers.takeOpening(ctx, id) != "" {
			t.Fatal("rejected prompt retained")
		}
	}
	kind, pcm, err := conn.Read(ctx)
	if err != nil || kind != websocket.MessageBinary || len(pcm) != 1280 || !audiblePCM(pcm) {
		t.Fatalf("invalid chime: %v", err)
	}
}

func TestPromptedConversation(t *testing.T) {
	a := fixture(t)
	c := defaults()
	c.OpenAI = "test"
	c.Continuation = 60
	if err := a.cfg.save(c); err != nil {
		t.Fatal(err)
	}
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
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const id = "001122abcdef"
	conn, url, status := connectSpeaker(t, ctx, a, id)

	result := make(chan int, 1)
	// Start the audio socket before acknowledging the command.
	a.voiceHistory.recent.Store("device:"+id, &voiceThread{ended: time.Now(), lines: []voiceLine{{"user", "old topic"}}})
	go func() {
		result <- perform(a.routes(), "POST", "/api/assist/devices/"+id, a.assistKey, object{"action": "start", "prompt": "Ask about dinner."}).Code
	}()
	var cmd deviceCommand
	if err := wsjson.Read(ctx, conn, &cmd); err != nil || cmd.Action != "start" || cmd.Prompt != nil {
		t.Fatalf("start: %v %+v", err, cmd)
	}
	client, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + a.device}, "X-Hearth-Device-ID": {id}}})
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseNow()
	status.Ack, status.OK, status.Playing, status.Active = cmd.Seq, true, false, true
	if err := wsjson.Write(ctx, conn, status); err != nil {
		t.Fatal(err)
	}
	if got := <-result; got != 200 {
		t.Fatalf("prompted start: %d", got)
	}
	var live *websocket.Conn
	select {
	case live = <-connected:
	case <-ctx.Done():
		t.Fatal("no Live connection")
	}
	defer live.CloseNow()
	var start struct {
		Session struct {
			Instructions string
			Input        []struct {
				Role    string
				Content []struct{ Type, Text string }
			}
		}
	}
	if err := wsjson.Read(ctx, live, &start); err != nil {
		t.Fatal(err)
	}
	input := start.Session.Input
	if strings.Contains(start.Session.Instructions, "old topic") ||
		len(input) != 1 || input[0].Role != "developer" || len(input[0].Content) != 1 ||
		input[0].Content[0].Type != "input_text" || !strings.Contains(input[0].Content[0].Text, "Ask about dinner.") ||
		a.speakers.takeOpening(ctx, id) != "" {
		t.Fatalf("wrong opening: %+v", start)
	}
	if err := wsjson.Write(ctx, live, object{"type": "session.started"}); err != nil {
		t.Fatal(err)
	}
	var ready liveEvent
	if err := wsjson.Read(ctx, client, &ready); err != nil || ready.Type != "ready" {
		t.Fatalf("ready: %v %+v", err, ready)
	}
	if err := client.Write(ctx, websocket.MessageBinary, make([]byte, 640)); err != nil {
		t.Fatal(err)
	}
	var silence liveEvent
	if err := wsjson.Read(ctx, live, &silence); err != nil || silence.Type != "session.input_audio.append" {
		t.Fatalf("mic: %v %+v", err, silence)
	}
	if err := wsjson.Write(ctx, live, object{"type": "session.output_audio.delta", "delta": "AH8="}); err != nil {
		t.Fatal(err)
	}
	for {
		kind, data, err := client.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if kind == websocket.MessageBinary {
			if string(data) != "\x00\x7f" {
				t.Fatalf("bad greeting: %x", data)
			}
			break
		}
	}
}

func TestLocalAnnouncement(t *testing.T) {
	for _, tool := range []string{"espeak-ng", "ffmpeg"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("missing " + tool)
		}
	}
	pcm := decodeAudio(context.Background(), nil, "The timer is finished.")
	if len(pcm) < 3200 || !audiblePCM(pcm) {
		t.Fatal("expected spoken PCM audio")
	}
	if got := decodeAudio(context.Background(), []byte("invalid audio"), ""); len(got) != 0 {
		t.Fatal("invalid audio accepted")
	}
}
