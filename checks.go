package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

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

func probe(ctx context.Context, name, url, key string) check {
	r, err := request(ctx, http.MethodGet, url, key, nil)
	if err == nil {
		var res *http.Response
		res, err = send(r)
		if err == nil {
			defer res.Body.Close()
			var model object
			if json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&model) != nil || model == nil {
				err = errors.New("expected a JSON model response")
			}
		}
	}
	if err != nil {
		return check{Name: name, Message: err.Error()}
	}
	return check{Name: name, OK: true, Message: "Model endpoint reachable"}
}
