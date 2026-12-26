package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

type Config struct {
	Model        string      `json:"model"`
	Voice        string      `json:"voice"`
	TextModel    string      `json:"text_model"`
	Instructions string      `json:"instructions"`
	Idle         int         `json:"idle_seconds"`
	Continuation int         `json:"continuation_seconds"`
	OpenAI       string      `json:"openai_key"`
	WakePhrases  []string    `json:"wake_phrases"`
	Hermes       AgentConfig `json:"hermes"`
	MCP          []MCPConfig `json:"mcp"`
}
type AgentConfig struct {
	Enabled bool   `json:"enabled"`
	URL     string `json:"url"`
	Key     string `json:"key"`
	Model   string `json:"model"`
}
type MCPConfig struct {
	Name    string   `json:"name"`
	URL     string   `json:"url"`
	Token   string   `json:"token"`
	Enabled bool     `json:"enabled"`
	Allow   []string `json:"allow"`
}

func defaults() Config {
	return Config{
		Model: "gpt-live-1.1", Voice: "marin", TextModel: "gpt-6-luna",
		Instructions: "You are Hearth, a friendly home assistant. Keep spoken answers brief and use the speaker's language.",
		WakePhrases:  []string{"hey jarvis"},
		Idle:         30,
		Continuation: 30,
		Hermes:       AgentConfig{URL: "http://hermes:8642/v1", Model: "hermes-agent"},
		MCP:          []MCPConfig{{Name: "home", URL: "http://homeassistant.local:8123/api/mcp", Allow: []string{}}},
	}
}

const mask = "********"

func masked(s string) string {
	if s != "" {
		return mask
	}
	return ""
}
func (c Config) public() Config {
	c.OpenAI = masked(c.OpenAI)
	c.Hermes.Key = masked(c.Hermes.Key)
	c.MCP = append([]MCPConfig{}, c.MCP...)
	for i := range c.MCP {
		c.MCP[i].Token = masked(c.MCP[i].Token)
	}
	return c
}

var validName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,32}$`)

const wakeToken = `[a-z0-9]+(['-][a-z0-9]+)*`

var validWakePhrase = regexp.MustCompile(`^` + wakeToken + `( ` + wakeToken + `){0,4}$`)

func validURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil && u.Fragment == "" && u.RawQuery == ""
}
func (c *Config) prepare(old Config) error {
	if len(c.WakePhrases) > 10 {
		return errors.New("enter at most 10 wake phrases")
	}
	c.WakePhrases = append([]string{}, c.WakePhrases...)
	for i, phrase := range c.WakePhrases {
		phrase = strings.ToLower(strings.Join(strings.Fields(strings.ReplaceAll(phrase, "\u2019", "'")), " "))
		if len(phrase) > 64 || !validWakePhrase.MatchString(phrase) {
			return errors.New("each wake phrase needs 1–5 English words, using letters, digits, internal apostrophes or hyphens, up to 64 characters")
		}
		c.WakePhrases[i] = phrase
	}
	if c.OpenAI == mask {
		c.OpenAI = old.OpenAI
	}
	if c.Hermes.Key == mask {
		if old.Hermes.URL != c.Hermes.URL {
			return errors.New("re-enter the Hermes key after changing its URL")
		}
		c.Hermes.Key = old.Hermes.Key
	}
	if c.Idle < 10 || c.Idle > 300 {
		return errors.New("idle timeout must be between 10 and 300 seconds")
	}
	if c.Continuation < 0 || c.Continuation > 300 {
		return errors.New("continuation window must be between 0 and 300 seconds")
	}
	for _, s := range []string{c.Model, c.Voice, c.TextModel} {
		if strings.TrimSpace(s) == "" || len(s) > 150 {
			return errors.New("voice and both models are required")
		}
	}
	if c.Hermes.Enabled && (!validURL(c.Hermes.URL) || strings.TrimSpace(c.Hermes.Model) == "") {
		return errors.New("enter a valid Hermes base URL and model")
	}
	if len(c.MCP) > 16 {
		return errors.New("at most 16 MCP servers are supported")
	}
	seen := map[string]bool{}
	for i := range c.MCP {
		m := &c.MCP[i]
		if !validName.MatchString(m.Name) || seen[m.Name] {
			return errors.New("use unique MCP names with 1–32 letters, digits, underscores or hyphens")
		}
		seen[m.Name] = true
		if !validURL(m.URL) {
			return fmt.Errorf("%s needs an HTTP(S) URL without a query or credentials", m.Name)
		}
		if m.Allow == nil {
			m.Allow = []string{}
		}
		for _, n := range m.Allow {
			if strings.TrimSpace(n) == "" {
				return errors.New("empty tool name")
			}
		}
		if m.Token == mask {
			for _, o := range old.MCP {
				if m.Name == o.Name && m.URL == o.URL {
					m.Token = o.Token
					break
				}
			}
			if m.Token == mask {
				return fmt.Errorf("re-enter the token after changing the URL or name of %s", m.Name)
			}
		}
	}
	return nil
}

// Config snapshots are immutable. Each conversation retains its initial snapshot.
type settings struct {
	mu      sync.RWMutex
	path    string
	current Config
}

func openSettings(path string) (*settings, error) {
	s := &settings{path: path, current: defaults()}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	// Older settings omit this field. An explicit zero disables continuation.
	c := Config{Continuation: s.current.Continuation}
	if err = json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	if err = c.prepare(Config{}); err != nil {
		return nil, err
	}
	s.current = c
	return s, nil
}
func (s *settings) get() Config { s.mu.RLock(); defer s.mu.RUnlock(); return s.current }
func (s *settings) save(c Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := c.prepare(s.current); err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".hearth-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(c)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), s.path); err != nil {
		return err
	}
	s.current = c
	return nil
}

func scopeKey(master, scope string) string {
	mac := hmac.New(sha256.New, []byte(master))
	mac.Write([]byte("hearth/v1/" + scope))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
