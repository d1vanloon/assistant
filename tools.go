package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sync"
	"time"
)

type functionCall struct {
	Type      string `json:"type"`
	Name      string `json:"name"`
	ID        string `json:"call_id"`
	Arguments string `json:"arguments"`
}

type toolResult struct {
	output        string
	reportedError bool
}

type handler func(context.Context, object) (toolResult, error)
type catalog struct {
	tools   []object
	routes  map[string]handler
	clients []*mcpClient
	checks  []check
}
type check struct {
	Name    string   `json:"name"`
	OK      bool     `json:"ok"`
	Message string   `json:"message"`
	Tools   []string `json:"tools,omitempty"`
}

func (cat *catalog) close() {
	for _, m := range cat.clients {
		go m.close()
	}
}

func (cat *catalog) add(name, description string, schema any, run handler) {
	cat.tools = append(cat.tools, object{"type": "function", "name": name, "description": description, "parameters": schema, "strict": false})
	cat.routes[name] = run
}

var unsafeChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

func toolName(server, name string) string {
	raw := server + "__" + name
	safe := unsafeChars.ReplaceAllString(raw, "_")
	if safe != raw || len(safe) > 64 {
		hash := sha256.Sum256([]byte(raw))
		return fmt.Sprintf("%.47s_%x", safe, hash[:8])
	}
	return safe
}

func discover(ctx context.Context, c Config, session string, timeout time.Duration) *catalog {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	log := sessionLog(ctx)
	cat := &catalog{tools: []object{}, routes: map[string]handler{}}
	if c.Hermes.Enabled {
		cat.add("ask_hermes", "Delegate complex tasks, research, or explicit requests for Hermes to the user's agent. Give the task and necessary context.", object{
			"type": "object", "properties": object{"task": object{"type": "string"}}, "required": []string{"task"}, "additionalProperties": false,
		}, func(ctx context.Context, args object) (toolResult, error) {
			task, _ := args["task"].(string)
			answer, err := askHermes(ctx, c.Hermes, session, task)
			return toolResult{output: answer}, err
		})
	}
	type discovery struct {
		tools    []mcpTool
		err      error
		duration time.Duration
	}
	// Register in configuration order even when discovery finishes out of order.
	for _, cfg := range c.MCP {
		if cfg.Enabled {
			cat.clients = append(cat.clients, &mcpClient{cfg: cfg})
		}
	}
	results := make([]discovery, len(cat.clients))
	var wg sync.WaitGroup
	for i, mc := range cat.clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			tools, err := mc.discover(ctx)
			results[i] = discovery{tools, err, time.Since(start)}
		}()
	}
	wg.Wait()
	for i, mc := range cat.clients {
		cfg := mc.cfg
		d := results[i]
		report := check{Name: cfg.Name}
		if d.err != nil {
			report.Message = d.err.Error()
			log.Warn("mcp_discovery_failed", "server", cfg.Name, "reason", d.err, "duration_ms", d.duration.Milliseconds())
		} else {
			count := 0
			for _, t := range d.tools {
				report.Tools = append(report.Tools, t.Name)
				if len(cfg.Allow) > 0 && !slices.Contains(cfg.Allow, t.Name) {
					continue
				}
				name := toolName(cfg.Name, t.Name)
				if t.Name == "" || cat.routes[name] != nil || len(cat.tools) >= 128 || len(t.Schema) == 0 {
					continue
				}
				cat.add(name, t.Description, t.Schema, func(ctx context.Context, args object) (toolResult, error) {
					return mc.call(ctx, t.Name, args)
				})
				count++
			}
			report.OK = count > 0
			report.Message = fmt.Sprintf("%d of %d tools available", count, len(d.tools))
			log.Info("mcp_discovery_completed", "server", cfg.Name, "discovered_tools", len(d.tools), "available_tools", count, "duration_ms", d.duration.Milliseconds())
		}
		cat.checks = append(cat.checks, report)
	}
	return cat
}

func (cat *catalog) execute(ctx context.Context, f functionCall) object {
	log := sessionLog(ctx).With("tool", f.Name, "call_id", f.ID)
	start := time.Now()
	log.Info("tool_call_started")
	output := "Tool unavailable or invalid arguments. Do not claim success."
	var args object
	if run := cat.routes[f.Name]; run != nil && json.Unmarshal([]byte(f.Arguments), &args) == nil && args != nil {
		ctx, cancel := context.WithTimeout(ctx, 140*time.Second)
		defer cancel()
		result, err := run(ctx, args)
		if err != nil {
			log.Warn("tool_call_failed", "duration_ms", time.Since(start).Milliseconds(), "reason", err)
			output = "Tool failed: " + err.Error() + ". Outcome unknown. Do not retry automatically."
		} else {
			duration := time.Since(start).Milliseconds()
			if result.reportedError {
				log.Warn("tool_call_failed", "duration_ms", duration, "reason", "mcp_tool_reported_error")
			} else {
				log.Info("tool_call_completed", "duration_ms", duration, "result_bytes", len(result.output))
			}
			output = result.output
			if len(output) > 32000 {
				output = output[:32000] + " [truncated]"
			}
		}
	} else {
		log.Warn("tool_call_rejected", "reason", "tool_unavailable_or_invalid_arguments")
	}
	return object{"type": "function_call_output", "call_id": f.ID, "output": output}
}
