package main

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
)

//go:embed web/*.html web/*.css web/*.js
var assets embed.FS

type app struct {
	voiceSessions            atomic.Int32
	voiceHistory             voiceHistory
	cfg                      *settings
	admin, device, assistKey string
	apiURL, liveURL          string
	wakeURL                  string
	history                  conversations
	speakers                 speakers
}

func newApp(s *settings, key string) *app {
	return &app{cfg: s, admin: key, device: scopeKey(key, "device"), assistKey: scopeKey(key, "assist"),
		wakeURL: strings.TrimRight(os.Getenv("HEARTH_WAKE_URL"), "/"),
		apiURL:  "https://api.openai.com/v1", liveURL: "wss://api.openai.com/v1/live/sessions"}
}

func matches(header, key string) bool {
	return key != "" && subtle.ConstantTimeCompare([]byte(header), []byte("Bearer "+key)) == 1
}

func require(key string, handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !matches(r.Header.Get("Authorization"), key) {
			slog.Warn("request_auth_rejected", "route", r.Pattern)
			fail(w, 401, "Invalid access key")
			return
		}
		handler(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}

func fail(w http.ResponseWriter, status int, reason string) {
	writeJSON(w, status, object{"error": reason})
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	d.DisallowUnknownFields()
	if d.Decode(dst) != nil || d.Decode(&struct{}{}) != io.EOF {
		fail(w, 400, "invalid JSON request")
		return false
	}
	return true
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	healthy := func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, object{"ok": true}) }
	mux.HandleFunc("GET /healthz", healthy)
	mux.HandleFunc("GET /api/assist/health", require(a.assistKey, healthy))
	mux.HandleFunc("POST /api/assist", require(a.assistKey, a.assist))
	mux.HandleFunc("GET /api/voice", a.voice)
	mux.HandleFunc("GET /api/voice/control/{id}", require(a.device, a.speakers.connect))
	mux.HandleFunc("GET /api/assist/devices", require(a.assistKey, a.deviceStatus))
	mux.HandleFunc("POST /api/assist/devices/{id}", require(a.assistKey, a.speakers.command))
	mux.HandleFunc("GET "+wakePath, a.voice)
	mux.HandleFunc("POST /api/check", require(a.admin, a.check))
	mux.HandleFunc("GET /api/keys", require(a.admin, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, object{"device_key": a.device, "assist_key": a.assistKey})
	}))
	mux.HandleFunc("GET /api/config", require(a.admin, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, a.cfg.get().public())
	}))
	mux.HandleFunc("PUT /api/config", require(a.admin, func(w http.ResponseWriter, r *http.Request) {
		c := Config{Continuation: a.cfg.get().Continuation}
		if !decode(w, r, &c) {
			return
		}
		if err := a.cfg.save(c); err != nil {
			fail(w, 400, err.Error())
			return
		}
		if c.Continuation == 0 {
			a.voiceHistory.recent.Clear()
		}
		writeJSON(w, 200, a.cfg.get().public())
	}))
	files, _ := fs.Sub(assets, "web")
	mux.Handle("GET /", http.FileServerFS(files))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; connect-src 'self' ws: wss:; object-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		mux.ServeHTTP(w, r)
	})
}
