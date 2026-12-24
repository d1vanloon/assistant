package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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

func wakeOffset(words []wakeWord, phrases []string) (int, bool) {
	offset, _ := matchWake(words, phrases, wakeClipBytes)
	return offset, offset >= 0
}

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
	if offset, ok := wakeOffset(willow, []string{"hey", "hey willow"}); !ok || offset != 32000 {
		t.Fatalf("wrong command boundary %d, %v", offset, ok)
	}
}

func TestParakeetWake(t *testing.T) {
	// Split tokens and trailing punctuation have already been grouped by the verifier.
	words := []wakeWord{{"Hey", 0.72, 0.999}, {"Jarvis,", 1.36, 0.999}, {"turn", 1.84, 0.999}}
	if offset, ok := wakeOffset(words, []string{"hey jarvis"}); !ok || offset != 43520 {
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
	return dialWakePath(t, ctx, a, clip, wakePath)
}

func dialWakePath(t *testing.T, ctx context.Context, a *app, clip []byte, path string) *websocket.Conn {
	t.Helper()
	srv := httptest.NewServer(a.routes())
	t.Cleanup(srv.Close)
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+path,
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
		_, err := a.verifyWake(context.Background(), nil, tt.phrases, "", 1)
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
	for _, trigger := range []string{"", "speech", "model"} {
		t.Run("trigger="+trigger, func(t *testing.T) { checkReplay(t, trigger) })
	}
}

func checkReplay(t *testing.T, trigger string) {
	t.Parallel()
	size := wakeClipBytes
	switch trigger {
	case "speech":
		size = 80 * wakeFrameBytes
	case "model":
		size = 100 * wakeFrameBytes
	}
	words := []wakeWord{{"Hey,", 0.24, .96}, {"Jarvis.", .96, .99}}

	a := fixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clip := make([]byte, wakeClipBytes)
	for i := range clip {
		clip[i] = byte(i % 251)
	}
	later := bytes.Repeat([]byte{1, 2}, wakeFrameBytes/2)
	reply := bytes.Repeat([]byte{3, 4}, wakeFrameBytes/2)
	var verified atomic.Bool
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(b, clip[:size]) || r.URL.Path != "/transcribe" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected verification request")
		}
		verified.Store(true)
		writeJSON(w, 200, object{"words": words})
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
		var expectedAudio [][]byte
		// The 960 ms phrase leaves a 640 ms speech preview tail.
		for i := 960 * 32; i < len(clip); i += wakeFrameBytes {
			expectedAudio = append(expectedAudio, clip[i:i+wakeFrameBytes])
		}
		started := time.Now()
		for _, expected := range append(expectedAudio, later) {
			var msg struct{ Type, Audio string }
			if wsjson.Read(ctx, ws, &msg) != nil || msg.Type != "session.input_audio.append" || msg.Audio != base64.StdEncoding.EncodeToString(expected) {
				t.Error("lost, duplicated or reordered audio")
				return
			}
		}
		if elapsed := time.Since(started); elapsed < 1400*time.Millisecond {
			t.Errorf("1.44 s of queued wake and command audio sent in %v", elapsed)
		}
		wsjson.Write(ctx, ws, object{"type": "session.output_audio.delta", "delta": base64.StdEncoding.EncodeToString(reply)})
		wsjson.Write(ctx, ws, object{"type": "session.closed"})
	}))
	defer upstream.Close()
	a.liveURL = "ws" + strings.TrimPrefix(upstream.URL, "http")
	c := defaults()
	c.WakePhrases = []string{"hey jarvis"}
	c.OpenAI = "fake"
	if err := a.cfg.save(c); err != nil {
		t.Fatal(err)
	}
	ws := dialWakePath(t, ctx, a, clip, wakePath+"?trigger="+trigger)
	events := []string{"ready", "listening", "audio", "end"}
	if trigger != "" {
		events = append([]string{"wake_accepted"}, events...)
	}
	for _, want := range events {
		if want == "audio" {
			typ, b, err := ws.Read(ctx)
			if err != nil || typ != websocket.MessageBinary || !bytes.Equal(b, reply) {
				t.Fatalf("missing reply audio after wake: %v", err)
			}
			continue
		}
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

func TestWakePreview(t *testing.T) {
	for _, tc := range []struct {
		phrase string
		words  []wakeWord
		fast   bool
	}{
		{"hey jarvis", []wakeWord{{"Hey", .56, .99}, {"Jarvis,", 1.2, .999}}, true},
		{"hey jarvis", []wakeWord{{"Hey", .56, .99}, {"Jarvis", 1.52, .99}}, false},
		// "Hey Jarvison" decoded as "Hey Jarvis and ..." on a truncated clip.
		{"hey jarvis", []wakeWord{{"Hey", .56, .99}, {"Jarvis", 1.12, .83}}, false},
		{"jarvis", []wakeWord{{"Jarvis", 1.12, .999}}, false},
		{"hey jarvis", []wakeWord{{"I", .25, .99}, {"said", .5, .99}, {"hey", .75, .99}, {"Jarvis", 1.2, .99}}, false},
		{"let's go", []wakeWord{{"Let’s", .5, .99}, {"go", 1.2, .99}}, true},
	} {
		offset, _ := matchWake(tc.words, []string{tc.phrase}, 80*wakeFrameBytes)
		if (offset >= 0) != tc.fast {
			t.Errorf("unexpected decision for %v", tc.words)
		}
	}
}

func TestWakeContinuation(t *testing.T) {
	for _, tc := range []struct {
		name, phrase string
		full         []wakeWord
		want         string
	}{
		{"slow", "hey jarvis", []wakeWord{{"Hey", .7, .99}, {"Jarvis", 2.1, .96}}, "wake_accepted"},
		{"wrong name", "hey jarvis", []wakeWord{{"Hey", .7, .99}, {"Jarvizen", 1.3, .97}}, "end"},
		{"long", "wake up my little helper", []wakeWord{{"Wake", .6, .99}, {"up", 1, .99}, {"my", 1.3, .99}}, "wake_more"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			a := fixture(t)
			c := defaults()
			c.WakePhrases = []string{tc.phrase}
			if err := a.cfg.save(c); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				words := tc.full
				switch calls.Add(1) {
				case 1:
					if r.ContentLength != 80*wakeFrameBytes {
						t.Error("bad preview size")
					}
					words = []wakeWord{{"Hey", .56, .99}, {"Jarvis", 1.12, .83}}
				case 2:
					if r.ContentLength != wakeClipBytes {
						t.Error("bad full size")
					}
				case 3:
					if r.ContentLength != wakeLongBytes {
						t.Error("bad extended size")
					}
					words = append(words, wakeWord{"little", 2.25, .99}, wakeWord{"helper", 3.2, .99})
				default:
					t.Error("too many calls")
				}
				writeJSON(w, 200, object{"words": words})
			}))
			defer local.Close()
			a.wakeURL = local.URL
			ws := dialWakePath(t, ctx, a, make([]byte, wakeClipBytes), wakePath+"?trigger=speech")
			var msg struct{ Type string }
			if err := wsjson.Read(ctx, ws, &msg); err != nil || msg.Type != tc.want || calls.Load() != 2 {
				t.Fatalf("unexpected decision %v %v", msg, err)
			}
			if tc.want == "wake_more" {
				for i := wakeClipBytes; i < wakeLongBytes; i += wakeFrameBytes {
					if err := ws.Write(ctx, websocket.MessageBinary, make([]byte, wakeFrameBytes)); err != nil {
						t.Fatal(err)
					}
				}
				if err := wsjson.Read(ctx, ws, &msg); err != nil || msg.Type != "wake_accepted" || calls.Load() != 3 {
					t.Fatalf("long wake %v %v", msg, err)
				}
			}
		})
	}
}

func TestWakeDisagreement(t *testing.T) {
	phrases := []string{"hey jarvis"}
	preview := []wakeWord{{"Hey", .96, .79}, {"Jarvis", 1.44, .93}}
	full := []wakeWord{{"K.", .88, .59}, {"Jarvis.", 1.84, .99}}
	if retryWakePhrase(preview, full, phrases, false) != phrases[0] ||
		retryWakePhrase(nil, full, phrases, false) != "" ||
		retryWakePhrase(nil, full, phrases, true) != phrases[0] {
		t.Fatal("expected a retry only with independent evidence")
	}
	if confirmRetry(full, phrases[0]) >= 0 || confirmRetry(preview, phrases[0]) >= 0 {
		t.Fatal("accepted disputed or weak words")
	}
	strong := []wakeWord{{"Hey", 1.12, .99}, {"Jarvis.", 1.92, .99}}
	if confirmRetry(strong, phrases[0]) != 1920*32 {
		t.Fatal("lost confirmed command boundary")
	}
	full[1].Text = "Travis"
	if retryWakePhrase(preview, full, phrases, true) != "" {
		t.Fatal("retried a different name")
	}
}

// Optional real-model corpus generated by tests/wake_samples.py.
func TestWakeSamples(t *testing.T) {
	path := os.Getenv("HEARTH_WAKE_SAMPLES")
	if path == "" {
		t.Skip("set HEARTH_WAKE_SAMPLES to results.jsonl")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var positives, misses, negatives, falseStarts, fast int
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		var sample struct {
			Name, Phrase string
			Expected     bool
			Words        [][]wakeWord
		}
		if err := json.Unmarshal(lines.Bytes(), &sample); err != nil {
			t.Fatal(err)
		}
		if len(sample.Words) < 2 || len(sample.Words) > 3 {
			t.Fatal("invalid corpus windows")
		}
		accepted := false
		for i, words := range sample.Words {
			size := []int{80 * wakeFrameBytes, wakeClipBytes, wakeLongBytes}[i]
			offset, extend := matchWake(words, []string{sample.Phrase}, size)
			if offset >= 0 {
				accepted = true
				if i == 0 {
					fast++
				}
				break
			}
			if i == 1 && !extend {
				if len(sample.Words) == 3 {
					phrase := retryWakePhrase(sample.Words[0], words, []string{sample.Phrase}, false)
					accepted = phrase != "" && confirmRetry(sample.Words[2], phrase) >= 0
				}
				break
			}
		}
		if sample.Expected {
			positives++
		} else {
			negatives++
		}
		if accepted != sample.Expected {
			if accepted {
				falseStarts++
			} else {
				misses++
			}
			t.Errorf("%s accepted=%v", sample.Name, accepted)
		}
	}
	if err := lines.Err(); err != nil {
		t.Fatal(err)
	}
	if positives+negatives == 0 {
		t.Fatal("empty corpus")
	}
	t.Logf("%d/%d misses, %d/%d false starts, %d early accepts", misses, positives, falseStarts, negatives, fast)
}
