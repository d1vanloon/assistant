package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// Never forward home credentials to a redirect target or retry an action on error.
var outbound = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func request(ctx context.Context, method, url, key string, body any) (*http.Request, error) {
	var data io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		data = bytes.NewReader(b)
	}
	r, err := http.NewRequestWithContext(ctx, method, url, data)
	if err != nil {
		return nil, errors.New("invalid endpoint")
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	return r, nil
}
func send(r *http.Request) (*http.Response, error) {
	res, err := outbound.Do(r)
	if err != nil {
		if r.Context().Err() != nil {
			return nil, r.Context().Err()
		}
		return nil, errors.New("connection failed, check address and TLS")
	}
	if res.StatusCode/100 != 2 {
		res.Body.Close()
		return nil, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	return res, nil
}

type mcpClient struct {
	cfg              MCPConfig
	session, version string
	next             atomic.Uint64
}

type mcpTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"inputSchema"`
}

type rpcReply struct {
	ID     json.RawMessage     `json:"id"`
	Result json.RawMessage     `json:"result"`
	Error  *struct{ Code int } `json:"error"`
}

func readRPC(res *http.Response, id uint64) (json.RawMessage, error) {
	r := io.LimitReader(res.Body, 4<<20)
	match := func(data []byte) (json.RawMessage, error) {
		var reply rpcReply
		if err := json.Unmarshal(data, &reply); err != nil {
			return nil, errors.New("malformed MCP response")
		}
		if string(reply.ID) != fmt.Sprint(id) {
			return nil, nil
		}
		if reply.Error != nil {
			return nil, fmt.Errorf("MCP error %d", reply.Error.Code)
		}
		if reply.Result == nil {
			return nil, errors.New("missing MCP result")
		}
		return reply.Result, nil
	}
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		b, err := io.ReadAll(r)
		if err != nil {
			return nil, err
		}
		result, err := match(b)
		if err == nil && result == nil {
			err = errors.New("unexpected MCP response id")
		}
		return result, err
	}
	// Streamable HTTP may interleave notifications with the matching reply.
	scan := bufio.NewScanner(r)
	scan.Buffer(nil, 4<<20)
	var event bytes.Buffer
	for scan.Scan() {
		line := scan.Text()
		if strings.HasPrefix(line, "data:") {
			event.WriteString(strings.TrimPrefix(line, "data:"))
			event.WriteByte('\n')
		}
		if line == "" && event.Len() > 0 {
			if len(bytes.TrimSpace(event.Bytes())) > 0 {
				result, err := match(event.Bytes())
				if result != nil || err != nil {
					return result, err
				}
			}
			event.Reset()
		}
	}
	return nil, errors.New("MCP stream ended without result")
}
func (m *mcpClient) headers(r *http.Request) {
	r.Header.Set("Accept", "application/json, text/event-stream")
	if m.session != "" {
		r.Header.Set("Mcp-Session-Id", m.session)
	}
	if m.version != "" {
		r.Header.Set("MCP-Protocol-Version", m.version)
	}
}
func (m *mcpClient) close() {
	if m.session == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	r, err := request(ctx, "DELETE", m.cfg.URL, m.cfg.Token, nil)
	if err == nil {
		m.headers(r)
		if res, err := send(r); err == nil {
			res.Body.Close()
		}
	}
}

type object = map[string]any

func (m *mcpClient) rpc(ctx context.Context, method string, params object, out any) error {
	id := m.next.Add(1)
	msg := object{"jsonrpc": "2.0", "method": method, "params": params}
	if out != nil {
		msg["id"] = id
	}
	r, err := request(ctx, "POST", m.cfg.URL, m.cfg.Token, msg)
	if err != nil {
		return err
	}
	m.headers(r)
	res, err := send(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if method == "initialize" {
		m.session = res.Header.Get("Mcp-Session-Id")
	}
	if out == nil {
		return nil
	}
	data, err := readRPC(res, id)
	if err != nil {
		return err
	}
	if json.Unmarshal(data, out) != nil {
		return errors.New("invalid MCP result")
	}
	return nil
}
func (m *mcpClient) discover(ctx context.Context) ([]mcpTool, error) {
	var init struct{ ProtocolVersion string }
	err := m.rpc(ctx, "initialize", object{"protocolVersion": "2025-06-18", "capabilities": object{}, "clientInfo": object{"name": "hearth", "version": "1.0.0"}}, &init)
	if err != nil {
		return nil, err
	}
	switch init.ProtocolVersion {
	case "2025-11-25", "2025-06-18", "2025-03-26":
		m.version = init.ProtocolVersion
	default:
		return nil, errors.New("unsupported MCP protocol version")
	}
	if err := m.rpc(ctx, "notifications/initialized", object{}, nil); err != nil {
		return nil, err
	}
	params := object{}
	var list []mcpTool
	for page := 0; page < 32; page++ {
		var result struct {
			Tools      []mcpTool
			NextCursor string
		}
		if err := m.rpc(ctx, "tools/list", params, &result); err != nil {
			return nil, err
		}
		list = append(list, result.Tools...)
		if result.NextCursor == "" {
			return list, nil
		}
		params["cursor"] = result.NextCursor
	}
	return nil, errors.New("too many tool pages")
}
func (m *mcpClient) call(ctx context.Context, name string, params object) (toolResult, error) {
	var result json.RawMessage
	if err := m.rpc(ctx, "tools/call", object{"name": name, "arguments": params}, &result); err != nil {
		return toolResult{}, err
	}
	var status struct{ IsError bool }
	reportedError := json.Unmarshal(result, &status) == nil && status.IsError
	return toolResult{output: string(result), reportedError: reportedError}, nil
}
