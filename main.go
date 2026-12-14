package main

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

//go:embed web/*.html web/*.css web/*.js
var assets embed.FS

type app struct {
	cfg                      *settings
	admin, device, assistKey string
	apiURL, liveURL          string
	wakeURL                  string
	history                  conversations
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
func (a *app) check(w http.ResponseWriter, r *http.Request) {
	ctx := withSessionLog(r.Context(), randomID(), "connection_check")
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	c := a.cfg.get()
	discovered := make(chan *catalog, 1)
	go func() { discovered <- discover(ctx, c, randomID(), 8*time.Second) }()
	checks := []check{}
	if len(c.WakePhrases) > 0 {
		checks = append(checks, probe(ctx, "Voice PE wake verifier", a.wakeURL+"/healthz", ""))
	}
	if c.OpenAI == "" {
		checks = append(checks, check{Name: "OpenAI", Message: "Add an API key to connect"})
	} else {
		for _, model := range []string{c.Model, c.TextModel} {
			checks = append(checks, probe(ctx, model, a.apiURL+"/models/"+url.PathEscape(model), c.OpenAI))
		}
	}
	if c.Hermes.Enabled {
		checks = append(checks, probe(ctx, "Hermes", strings.TrimRight(c.Hermes.URL, "/")+"/models", c.Hermes.Key))
	}
	cat := <-discovered
	defer cat.close()
	for _, result := range checks {
		sessionLog(ctx).Info("connection_check", "dependency", result.Name, "available", result.OK, "detail", result.Message)
	}
	writeJSON(w, 200, object{"checks": append(checks, cat.checks...)})
}
func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	healthy := func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, object{"ok": true}) }
	mux.HandleFunc("GET /healthz", healthy)
	mux.HandleFunc("GET /api/assist/health", require(a.assistKey, healthy))
	mux.HandleFunc("POST /api/assist", require(a.assistKey, a.assist))
	mux.HandleFunc("GET /api/voice", a.voice)
	mux.HandleFunc("GET "+wakePath, a.voice)
	mux.HandleFunc("POST /api/check", require(a.admin, a.check))
	mux.HandleFunc("GET /api/keys", require(a.admin, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, object{"device_key": a.device, "assist_key": a.assistKey})
	}))
	mux.HandleFunc("GET /api/config", require(a.admin, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, a.cfg.get().public())
	}))
	mux.HandleFunc("PUT /api/config", require(a.admin, func(w http.ResponseWriter, r *http.Request) {
		var c Config
		if !decode(w, r, &c) {
			return
		}
		if err := a.cfg.save(c); err != nil {
			fail(w, 400, err.Error())
			return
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
func main() {
	if len(os.Args) == 2 && os.Args[1] == "keygen" {
		printlnKey()
		return
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("service", "hearth"))
	key := os.Getenv("HEARTH_ADMIN_KEY")
	if len(key) < 24 || strings.TrimSpace(key) != key {
		slog.Error("startup_failed", "reason", "Set HEARTH_ADMIN_KEY to a random secret of at least 24 characters")
		os.Exit(1)
	}
	dir := os.Getenv("HEARTH_DATA")
	if dir == "" {
		dir = "data"
	}
	s, err := openSettings(filepath.Join(dir, "config.json"))
	if err != nil {
		slog.Error("startup_failed", "error", err)
		os.Exit(1)
	}
	addr := os.Getenv("HEARTH_LISTEN")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	a := newApp(s, key)
	slog.Info("hearth_starting", "address", addr, "wake_verifier_configured", a.wakeURL != "", "wake_phrase_count", len(s.get().WakePhrases), "log_conversation_text", logConversationText())
	srv := &http.Server{Addr: addr, Handler: a.routes(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, ReadTimeout: 15 * time.Second}
	slog.Error("server_stopped", "error", srv.ListenAndServe())
	os.Exit(1)
}
func printlnKey() { io.WriteString(os.Stdout, "HEARTH_ADMIN_KEY="+randomID()+randomID()+"\n") }
