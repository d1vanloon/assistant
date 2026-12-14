package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

func randomID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

type turn struct {
	Text     string `json:"text"`
	ID       string `json:"conversation_id"`
	Language string `json:"language"`
	Device   string `json:"device_id"`
}
type history struct {
	session string
	items   []object
	expires time.Time
	busy    bool
}
type conversations struct {
	mu      sync.Mutex
	threads map[string]*history
}

func (s *conversations) begin(id string) (*history, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.threads == nil {
		s.threads = map[string]*history{}
	}
	for id, h := range s.threads {
		if !h.busy && time.Now().After(h.expires) {
			delete(s.threads, id)
		}
	}
	h := s.threads[id]
	if h == nil {
		if len(s.threads) >= 256 {
			return nil, false
		}
		h = &history{session: randomID()}
		s.threads[id] = h
	}
	if h.busy {
		return nil, false
	}
	h.busy = true
	return h, true
}
func (s *conversations) finish(h *history, user, reply string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if reply != "" {
		h.items = append(h.items, object{"role": "user", "content": user}, object{"role": "assistant", "content": reply})
		if len(h.items) > 16 {
			h.items = append([]object{}, h.items[len(h.items)-16:]...)
		}
	}
	h.expires = time.Now().Add(30 * time.Minute)
	h.busy = false
}

func (a *app) assist(w http.ResponseWriter, r *http.Request) {
	var t turn
	if !decode(w, r, &t) {
		slog.Warn("assist_request_rejected", "reason", "invalid_json")
		return
	}
	if strings.TrimSpace(t.Text) == "" || len(t.Text) > 16000 || len(t.ID) > 256 || len(t.Device) > 256 || len(t.Language) > 64 {
		slog.Warn("assist_request_rejected", "reason", "invalid_turn")
		fail(w, 400, "invalid turn")
		return
	}
	if t.ID == "" {
		t.ID = randomID()
	}
	c := a.cfg.get()
	if c.OpenAI == "" {
		slog.Warn("assist_request_rejected", "reason", "missing_openai_key")
		fail(w, 503, "configure OpenAI first")
		return
	}
	h, ok := a.history.begin(t.ID)
	if !ok {
		slog.Warn("assist_request_rejected", "reason", "conversation_unavailable")
		fail(w, 409, "conversation busy")
		return
	}
	var speech string
	defer func() { a.history.finish(h, t.Text, speech) }()
	parent := withSessionLog(r.Context(), h.session, "assist", "turn_id", randomID())
	ctx, cancel := context.WithTimeout(parent, 170*time.Second)
	defer cancel()
	log := sessionLog(ctx)
	start := time.Now()
	includeText := logConversationText()
	log.Info("assist_turn_started", "model", c.TextModel, "history_items", len(h.items), "input_bytes", len(t.Text))
	if includeText {
		log.Info("assist_transcript", "role", "user", "text", t.Text)
	}
	cat := discover(ctx, c, h.session, 5*time.Second)
	defer cat.close()
	answer, err := a.respond(ctx, c, h.items, t, cat)
	if err != nil {
		log.Warn("assist_turn_failed", "duration_ms", time.Since(start).Milliseconds(), "reason", err)
		fail(w, 502, "assistant unavailable: "+err.Error())
		return
	}
	speech = answer
	log.Info("assist_turn_completed", "duration_ms", time.Since(start).Milliseconds(), "reply_bytes", len(speech))
	if includeText {
		log.Info("assist_transcript", "role", "assistant", "text", speech)
	}
	writeJSON(w, 200, object{"conversation_id": t.ID, "speech": speech})
}

// Replay intermediate items only within this turn. Between turns retain spoken text alone.
func (a *app) respond(ctx context.Context, c Config, history []object, t turn, cat *catalog) (string, error) {
	input := make([]any, 0, len(history)+1)
	for _, msg := range history {
		input = append(input, msg)
	}
	input = append(input, object{"role": "user", "content": t.Text})
	prompt := backendPrompt(c) + " Answer in concise, speakable plain text."
	if t.Language != "" {
		prompt += " Assist language: " + t.Language + "."
	}
	seen := map[string]bool{}
	log := sessionLog(ctx)
	for round := 0; round < 10; round++ {
		start := time.Now()
		log.Info("assist_model_requested", "round", round+1, "tool_count", len(cat.tools))
		req, err := request(ctx, "POST", a.apiURL+"/responses", c.OpenAI, object{
			"model": c.TextModel, "instructions": prompt, "tools": cat.tools, "input": input,
			"parallel_tool_calls": false, "store": false, "include": []string{"reasoning.encrypted_content"},
		})
		if err != nil {
			return "", err
		}
		res, err := send(req)
		if err != nil {
			return "", err
		}
		var answer struct {
			Status string
			Output []json.RawMessage
		}
		err = json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&answer)
		res.Body.Close()
		if err != nil || answer.Status != "completed" {
			return "", errors.New("incomplete model response")
		}
		var text []string
		var calls []functionCall
		for _, raw := range answer.Output {
			var item struct {
				functionCall
				Content []struct{ Type, Text string }
			}
			if json.Unmarshal(raw, &item) != nil {
				return "", errors.New("invalid response item")
			}
			input = append(input, raw)
			switch item.Type {
			case "function_call":
				calls = append(calls, item.functionCall)
			case "message":
				for _, p := range item.Content {
					if p.Type == "output_text" {
						text = append(text, p.Text)
					}
				}
			}
		}
		log.Info("assist_model_completed", "round", round+1, "duration_ms", time.Since(start).Milliseconds(), "tool_calls", len(calls))
		if len(calls) == 0 {
			if len(text) == 0 {
				return "", errors.New("empty reply")
			}
			return strings.Join(text, " "), nil
		}
		for _, call := range calls {
			if call.ID == "" || seen[call.ID] || len(seen) >= 9 {
				return "", errors.New("invalid or excessive tool requests")
			}
			seen[call.ID] = true
			input = append(input, cat.execute(ctx, call))
		}
	}
	return "", errors.New("tool limit reached")
}
