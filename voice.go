package main

import (
	"context"
	"net"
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
		n := min(2*pcmFrameBytes, len(b))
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
	client := "device:" + r.Header.Get("X-Hearth-Device-ID")
	if key == "" {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		var auth struct{ Type, Token, Client string }
		err := wsjson.Read(ctx, ws, &auth)
		cancel()
		if err != nil || auth.Type != "auth" || !matches("Bearer "+auth.Token, a.admin) {
			log.Warn("voice_auth_rejected")
			ws.Close(websocket.StatusPolicyViolation, "invalid admin key")
			return
		}
		client = "browser:" + auth.Client
	} else if client == "device:" {
		// Older Voice PE firmware has no stable identifier on the audio socket.
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		client = "legacy:" + host
	}
	p := &socketPort{conn: ws, frames: make(chan []byte, 256), verifiedDevice: wake}
	ctx, cancel := context.WithTimeout(parent, 20*time.Minute)
	defer cancel()
	log.Info("voice_session_started")
	start := time.Now()
	// Decide at capture start, before wake verification or model setup.
	c := a.cfg.get()
	go p.capture(ctx, cancel)
	var opening string
	if !wake && key != "" {
		opening = a.speakers.takeOpening(ctx, r.Header.Get("X-Hearth-Device-ID"))
	}
	window := c.voiceWindow()
	if opening != "" {
		// Prior conversations instruct Live to wait for speech.
		window = 0
	}
	thread := a.voiceHistory.begin(client, start, window)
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
		a.voiceSessions.Add(1)
		err = a.runVoice(ctx, p, c, input, thread, opening)
		a.voiceHistory.finish(client, thread, time.Now(), a.cfg.get().voiceWindow())
		a.voiceSessions.Add(-1)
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
