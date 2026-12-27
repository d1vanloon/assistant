package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type speakers struct {
	online   sync.Map // MAC -> *speaker
	seq      atomic.Uint32
	decoding atomic.Bool
}

type deviceStatus struct {
	Ack        uint32   `json:"ack"`
	OK         bool     `json:"ok"`
	Enabled    bool     `json:"enabled"`
	Muted      bool     `json:"muted"`
	Active     bool     `json:"active"`
	Playing    bool     `json:"playing"`
	Phase      string   `json:"phase"`
	Volume     float64  `json:"volume"`
	Brightness uint8    `json:"brightness"`
	RGB        [3]uint8 `json:"rgb"`
}

type speaker struct {
	conn    *websocket.Conn
	state   atomic.Pointer[deviceStatus]
	updates chan struct{}
	busy    atomic.Bool
	opening atomic.Pointer[pendingOpening]
	cancel  context.CancelFunc // owned by command handler while busy
}

// The audio socket can arrive before the start acknowledgement.
type pendingOpening struct {
	prompt string
	ready  chan struct{}
}

func (s *speakers) takeOpening(ctx context.Context, id string) string {
	value, ok := s.online.Load(id)
	if !ok {
		return ""
	}
	d := value.(*speaker)
	pending := d.opening.Load()
	if pending == nil {
		return ""
	}
	select {
	case <-ctx.Done():
	case <-pending.ready:
		if d.opening.CompareAndSwap(pending, nil) {
			return pending.prompt
		}
	}
	return ""
}

var deviceID = regexp.MustCompile("^[0-9a-f]{12}$")

func (s *speakers) connect(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !deviceID.MatchString(id) {
		fail(w, 400, "invalid device ID")
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1024)
	d := &speaker{conn: conn, updates: make(chan struct{}, 1)}
	defer s.online.CompareAndDelete(id, d)
	defer close(d.updates)
	defer d.opening.Store(nil)
	for {
		ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
		var status deviceStatus
		err = wsjson.Read(ctx, conn, &status)
		cancel()
		if err != nil || status.Volume < 0 || status.Volume > 1 || status.Phase == "" {
			return
		}
		prevStatus := d.state.Swap(&status)
		if status.Muted || !status.Enabled || (prevStatus != nil && prevStatus.Active && !status.Active) {
			d.opening.Store(nil)
		}
		if prevStatus == nil {
			if prev, loaded := s.online.Swap(id, d); loaded {
				prev.(*speaker).conn.CloseNow()
			}
		}
		select {
		case d.updates <- struct{}{}:
		default:
		}
	}
}

func (a *app) deviceStatus(w http.ResponseWriter, r *http.Request) {
	result := object{}
	a.speakers.online.Range(func(id, value any) bool { result[id.(string)] = value.(*speaker).state.Load(); return true })
	writeJSON(w, 200, object{"devices": result, "sessions": a.voiceSessions.Load()})
}

type deviceCommand struct {
	Prompt     *string  `json:"prompt,omitempty"`
	Action     string   `json:"action"`
	Seq        uint32   `json:"seq,omitempty"`
	Volume     *float64 `json:"volume,omitempty"`
	Enabled    *bool    `json:"enabled,omitempty"`
	Brightness *uint8   `json:"brightness,omitempty"`
	Color      []int    `json:"rgb,omitempty"`
	Message    string   `json:"message,omitempty"`
}

func (c deviceCommand) valid() bool {
	if c.Prompt != nil && (c.Action != "start" || strings.TrimSpace(*c.Prompt) == "" || utf8.RuneCountInString(*c.Prompt) > 4096) {
		return false
	}
	if len(c.Color) > 3 || (c.Action != "notify" && c.Message != "") {
		return false
	}
	switch c.Action {
	case "start", "stop", "chime":
		return true
	case "volume":
		return c.Volume != nil && *c.Volume >= 0 && *c.Volume <= 1
	case "assistant":
		return c.Enabled != nil
	case "light":
		for _, v := range c.Color {
			if v < 0 || v > 255 {
				return false
			}
		}
		return c.Brightness != nil && len(c.Color) == 3
	case "notify":
		return len(c.Message) > 0 && len(c.Message) <= 512
	}
	return false
}

func (s *speakers) command(w http.ResponseWriter, r *http.Request) {
	value, ok := s.online.Load(r.PathValue("id"))
	if !ok {
		fail(w, 404, "Voice PE offline")
		return
	}
	d := value.(*speaker)
	var c deviceCommand
	var audio []byte
	if r.Header.Get("Content-Type") == "application/octet-stream" {
		c.Action = "media"
		var err error
		audio, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<20))
		if err != nil || len(audio) == 0 {
			fail(w, 400, "expected audio up to 16 MiB")
			return
		}
	} else {
		if !decode(w, r, &c) {
			return
		}
		if !c.valid() {
			fail(w, 400, "invalid device command")
			return
		}
	}
	var pcm []byte
	switch c.Action {
	case "media", "notify":
		if !s.decoding.CompareAndSwap(false, true) {
			fail(w, 409, "decoder busy")
			return
		}
		pcm = decodeAudio(r.Context(), audio, c.Message)
		s.decoding.Store(false)
		if len(pcm) == 0 {
			fail(w, 422, "could not render audio (check ffmpeg and espeak-ng)")
			return
		}
		c.Action = "play"
	case "chime":
		pcm = timerChime()
		c.Action = "play"
	}
	c.Message = ""
	if !d.busy.CompareAndSwap(false, true) {
		fail(w, 409, "device command pending")
		return
	}
	defer d.busy.Store(false)
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	c.Seq = s.seq.Add(1)
	if c.Seq == d.state.Load().Ack {
		c.Seq = s.seq.Add(1)
	}
	if (c.Action == "stop" || c.Action == "play") && d.cancel != nil {
		d.cancel()
		d.cancel = nil
	}
	var opening *pendingOpening
	accepted := false
	if c.Prompt != nil {
		opening = &pendingOpening{prompt: strings.TrimSpace(*c.Prompt), ready: make(chan struct{})}
		c.Prompt = nil
		d.opening.Store(opening)
		defer func() {
			if accepted {
				time.AfterFunc(6*time.Second, func() { d.opening.CompareAndSwap(opening, nil) })
			} else {
				d.opening.CompareAndSwap(opening, nil)
			}
			close(opening.ready)
		}()
	} else if c.Action == "start" || c.Action == "stop" || c.Action == "play" || (c.Action == "assistant" && !*c.Enabled) {
		d.opening.Store(nil)
	}
	if err := wsjson.Write(ctx, d.conn, c); err != nil {
		fail(w, 502, "device disconnected")
		return
	}
	for {
		select {
		case <-ctx.Done():
			fail(w, 504, "no device acknowledgement")
			return
		case _, open := <-d.updates:
			if !open {
				fail(w, 502, "device disconnected")
				return
			}
			st := d.state.Load()
			if st.Ack != c.Seq {
				continue
			}
			if !st.OK {
				fail(w, 409, "Voice PE rejected command (check mute and session state)")
				return
			}
			accepted = true
			if len(pcm) > 0 {
				var playback context.Context
				playback, d.cancel = context.WithCancel(context.Background())
				go d.stream(playback, pcm)
			}
			writeJSON(w, 200, st)
			return
		}
	}
}

func (d *speaker) stream(ctx context.Context, pcm []byte) {
	tick := time.NewTicker(40 * time.Millisecond)
	defer tick.Stop()
	for len(pcm) > 0 {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !d.state.Load().Playing {
			return
		}
		n := min(1280, len(pcm))
		// A canceled Write closes the whole socket. Finish an in-flight
		// packet when replacing a stream or pressing Stop.
		writeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := d.conn.Write(writeCtx, websocket.MessageBinary, pcm[:n])
		cancel()
		if err != nil {
			return
		}
		pcm = pcm[n:]
	}
}

// Decode only uploaded data. Never let playlists open files or network URLs.
func decodeAudio(parent context.Context, input []byte, message string) []byte {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	if message != "" {
		speech := exec.CommandContext(ctx, "espeak-ng", "--stdout", "--stdin")
		speech.Stdin = bytes.NewBufferString(message)
		var err error
		input, err = speech.Output()
		if err != nil {
			return nil
		}
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error", "-protocol_whitelist", "pipe", "-i", "pipe:0", "-vn", "-ac", "1", "-ar", "16000", "-t", "300", "-f", "s16le", "pipe:1")
	cmd.Stdin = bytes.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return out
}

func timerChime() []byte {
	pcm := make([]byte, 32000*3)
	for i := 0; i < len(pcm)/2; i++ {
		t := float64(i%8000) / 16000
		sample := 10000 * math.Sin(2*math.Pi*880*t) * math.Exp(-9*t)
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(sample)))
	}
	return pcm
}
