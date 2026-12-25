package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDiscoveryKeepsServerOrderAndRoutes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/disabled" {
			t.Error("contacted disabled server")
		}
		if r.URL.Path == "/offline" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var req struct {
			ID     int
			Method string
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		var result object
		switch req.Method {
		case "initialize":
			result = object{"protocolVersion": "2025-06-18"}
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			result = object{"tools": []object{{"name": "read", "inputSchema": object{"type": "object"}}}}
		case "tools/call":
			result = object{"server": r.URL.Path}
		default:
			t.Errorf("unexpected method %s", req.Method)
			return
		}
		writeJSON(w, 200, object{"id": req.ID, "result": result})
	}))
	defer server.Close()
	var cfg Config
	for _, name := range []string{"west", "disabled", "offline", "east"} {
		cfg.MCP = append(cfg.MCP, MCPConfig{Name: name, URL: server.URL + "/" + name, Enabled: name != "disabled"})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cat := discover(ctx, cfg, "test", time.Second*3)
	defer cat.close()
	if len(cat.checks) != 3 || cat.checks[0].Name != "west" || cat.checks[1].Name != "offline" || cat.checks[1].OK || cat.checks[2].Name != "east" || len(cat.tools) != 2 {
		t.Fatalf("unexpected discovery: %+v", cat.checks)
	}
	for i, name := range []string{"west", "east"} {
		tool := name + "__read"
		if cat.tools[i]["name"] != tool {
			t.Fatalf("wrong tool order: %v", cat.tools)
		}
		result := cat.execute(ctx, functionCall{Name: tool, Arguments: "{}"})
		var reply struct{ Server string }
		if json.Unmarshal([]byte(result["output"].(string)), &reply) != nil || reply.Server != "/"+name {
			t.Fatalf("%s routed incorrectly: %v", tool, result)
		}
	}
}
