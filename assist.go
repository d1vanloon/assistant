package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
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
		return
	}
	if strings.TrimSpace(t.Text) == "" || len(t.Text) > 16000 || len(t.ID) > 256 || len(t.Device) > 256 || len(t.Language) > 64 {
		fail(w, 400, "invalid turn")
		return
	}
	if t.ID == "" {
		t.ID = randomID()
	}
	c := a.cfg.get()
	if c.OpenAI == "" {
		fail(w, 503, "configure OpenAI first")
		return
	}
	h, ok := a.history.begin(t.ID)
	if !ok {
		fail(w, 409, "conversation busy")
		return
	}
	var speech string
	defer func() { a.history.finish(h, t.Text, speech) }()
	ctx, cancel := context.WithTimeout(r.Context(), 170*time.Second)
	defer cancel()
	cat := discover(ctx, c, h.session, 5*time.Second)
	defer cat.close()
	answer, err := a.respond(ctx, c, h.items, t, cat)
	if err != nil {
		fail(w, 502, "assistant unavailable: "+err.Error())
		return
	}
	speech = answer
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
	for round := 0; round < 10; round++ {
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
