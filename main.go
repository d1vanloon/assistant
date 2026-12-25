package main

import (
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "keygen" {
		io.WriteString(os.Stdout, "HEARTH_ADMIN_KEY="+randomID()+randomID()+"\n")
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
