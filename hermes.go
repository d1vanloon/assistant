package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

func askHermes(ctx context.Context, h AgentConfig, session, task string) (string, error) {
	if strings.TrimSpace(task) == "" {
		return "", errors.New("missing task")
	}
	r, err := request(ctx, "POST", strings.TrimRight(h.URL, "/")+"/chat/completions", h.Key, object{
		"model": h.Model, "stream": false, "messages": []object{{"role": "user", "content": task}},
	})
	if err != nil {
		return "", err
	}
	r.Header.Set("X-Hermes-Session-Id", "hearth-"+session)
	res, err := send(r)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var reply struct {
		Choices []struct{ Message struct{ Content string } }
	}
	if json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&reply) != nil || len(reply.Choices) == 0 || reply.Choices[0].Message.Content == "" {
		return "", errors.New("no Hermes answer")
	}
	return reply.Choices[0].Message.Content, nil
}
