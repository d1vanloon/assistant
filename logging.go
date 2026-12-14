package main

import (
	"context"
	"log/slog"
	"os"
)

type sessionLogKey struct{}

type sessionLogging struct {
	id  string
	log *slog.Logger
}

func withSessionLog(ctx context.Context, sessionID, flow string, attrs ...any) context.Context {
	log := slog.With("session_id", sessionID, "flow", flow).With(attrs...)
	return context.WithValue(ctx, sessionLogKey{}, sessionLogging{sessionID, log})
}

func sessionLog(ctx context.Context) *slog.Logger {
	if session, ok := ctx.Value(sessionLogKey{}).(sessionLogging); ok {
		return session.log
	}
	return slog.Default()
}

func logConversationText() bool {
	return os.Getenv("HEARTH_LOG_CONVERSATION_TEXT") == "true"
}
