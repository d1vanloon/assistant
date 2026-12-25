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

func TestSpeakerControl(t *testing.T) {
	a := newApp(nil, "admin")
	server := httptest.NewServer(a.routes())
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const id = "001122abcdef"
	url := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/voice/control/" + id
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + a.device}}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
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
	result := make(chan int, 1)
	for _, action := range []string{"start", "chime"} {
		go func() { result <- post(a.assistKey, `{"action":"`+action+`"}`) }()
		var cmd deviceCommand
		if err := wsjson.Read(ctx, conn, &cmd); err != nil {
			t.Fatal(err)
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
	}
	kind, pcm, err := conn.Read(ctx)
	if err != nil || kind != websocket.MessageBinary || len(pcm) != 1280 || !audiblePCM(pcm) {
		t.Fatalf("invalid chime: %v", err)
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
