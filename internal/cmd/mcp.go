package cmd

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
)

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func (a *App) serveMCP(c CLI) int {
	in := a.In
	if in == nil {
		in = os.Stdin
	}
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 4096), 1024*1024)
	enc := json.NewEncoder(a.Out)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req mcpRequest
		if json.Unmarshal(line, &req) != nil {
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": "parse error"}})
			continue
		}
		if req.Method == "" {
			if len(req.ID) > 0 && string(req.ID) != "null" {
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32600, "message": "invalid request"}})
			}
			continue
		}
		if len(req.ID) == 0 || string(req.ID) == "null" {
			// Notification (e.g. notifications/initialized): no response.
			continue
		}
		var result any
		var rpcErr map[string]any
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "switchboard", "version": Version},
			}
		case "ping":
			result = map[string]any{}
		case "tools/list":
			result = map[string]any{"tools": mcpTools()}
		case "tools/call":
			result, rpcErr = a.callMCPTool(c, req.Params)
		default:
			rpcErr = map[string]any{"code": -32601, "message": "method not found"}
		}
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if rpcErr != nil {
			resp["error"] = rpcErr
		} else {
			resp["result"] = result
		}
		if enc.Encode(resp) != nil {
			return 1
		}
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintln(a.Err, "sb: mcp read error")
		return 1
	}
	return 0
}

func mcpTools() []map[string]any {
	return []map[string]any{
		{
			"name":        "sb_jobs",
			"description": "List local exec, headless and Rex job states, newest first.",
			"annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false},
			"inputSchema": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
				"updated_since": map[string]any{"type": "string", "format": "date-time", "description": "Exclusive RFC3339 lower bound"},
				"repo":          map[string]any{"type": "string"},
				"state":         map[string]any{"type": "string"},
				"limit":         map[string]any{"type": "integer", "minimum": 1},
			}},
		},
		{
			"name":        "sb_route",
			"description": "Dry-run route a coding task to the best flat-rate AI subscription (Claude, Codex, Antigravity) without launching.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task":    map[string]any{"type": "string", "description": "Task prompt to route"},
					"account": map[string]any{"type": "string", "description": "Optional tool/profile pin"},
				},
				"required": []string{"task"},
			},
		},
		{
			"name":        "sb_exec",
			"description": "Stripe and run a coding task non-interactively on the best available subscription CLI (claude -p, codex exec, agy --print, or grok -p). If that account hits a rate or usage limit mid-task, the job is handed off to the next eligible account with a short briefing (not for pinned accounts). The last content item is JSON naming the account that ran last and the handoff chain.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task":    map[string]any{"type": "string", "description": "Task prompt to execute headlessly"},
					"account": map[string]any{"type": "string", "description": "Optional tool/profile pin; disables handoff"},
				},
				"required": []string{"task"},
			},
		},
		{
			"name":        "sb_status",
			"description": "Check account health (ok, cooldown, out_of_credits, signed_out, unknown), login status and local cooldowns across all configured AI CLI accounts.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			"name":        "sb_usage",
			"description": "Read normalized quota and remaining headroom across all configured AI CLI accounts.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			"name":        "sb_cooldown",
			"description": "Report a rate-limit (429) cooldown for an account so switchboard temporarily routes around it. sb_exec sets cooldowns itself when a CLI reports a limit, so this is only needed for limits seen elsewhere.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"account":  map[string]any{"type": "string", "description": "Account id (e.g. codex/work)"},
					"duration": map[string]any{"type": "string", "description": "Cooldown duration (e.g. 1h, 30m)"},
				},
				"required": []string{"account"},
			},
		},
	}
}

func (a *App) callMCPTool(c CLI, raw json.RawMessage) (any, map[string]any) {
	var call struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if json.Unmarshal(raw, &call) != nil {
		return nil, map[string]any{"code": -32602, "message": "invalid params"}
	}
	str := func(k string) (string, bool) {
		v, exists := call.Arguments[k]
		if !exists || v == nil {
			return "", true
		}
		s, ok := v.(string)
		return s, ok
	}
	var out, diag bytes.Buffer
	sub := *a
	sub.Out, sub.Err = &out, &diag
	// Isolate headless child stdio from the MCP JSON-RPC stream: launches
	// without a terminal use sub.In, sub.Out and sub.Err.
	headlessOnly := false
	sub.In, sub.Terminal = bytes.NewReader(nil), &headlessOnly
	args := []string{}
	if c.Config != "" {
		args = append(args, "--config", c.Config)
	}
	if c.NoLog {
		args = append(args, "--no-log")
	}
	switch call.Name {
	case "sb_jobs":
		args = append(args, "--json", "jobs")
		invalid := map[string]any{"code": -32602, "message": "invalid job filters"}
		for key, v := range call.Arguments {
			switch key {
			case "limit":
				n, ok := v.(float64)
				if !ok || int(n) <= 0 || float64(int(n)) != n {
					return nil, invalid
				}
				args = append(args, fmt.Sprintf("--limit=%d", int(n)))
			case "updated_since", "repo", "state":
				s, ok := v.(string)
				if !ok {
					return nil, invalid
				}
				if key == "updated_since" {
					key = "updated-since"
				}
				args = append(args, "--"+key+"="+s)
			default:
				return nil, invalid
			}
		}
	case "sb_route":
		task, ok1 := str("task")
		acct, ok2 := str("account")
		if !ok1 || !ok2 || task == "" {
			return nil, map[string]any{"code": -32602, "message": "invalid params"}
		}
		if acct != "" {
			args = append(args, "--account="+acct)
		}
		args = append(args, "--dry-run", "--json", "run", "--", task)
	case "sb_exec":
		if c.DryRun {
			args = append(args, "--dry-run")
		}
		task, ok1 := str("task")
		acct, ok2 := str("account")
		if !ok1 || !ok2 || task == "" {
			return nil, map[string]any{"code": -32602, "message": "invalid params"}
		}
		if acct != "" {
			args = append(args, "--account="+acct)
		}
		args = append(args, "exec", "--", task)
		sub.report = &execReport{Handoffs: []handoffStep{}}
	case "sb_status":
		args = append(args, "--json", "status")
	case "sb_usage":
		args = append(args, "--json", "usage")
	case "sb_cooldown":
		acct, ok1 := str("account")
		dur, ok2 := str("duration")
		if !ok1 || !ok2 || acct == "" {
			return nil, map[string]any{"code": -32602, "message": "invalid params"}
		}
		args = append(args, "--json", "cooldown")
		if dur != "" {
			args = append(args, "--duration="+dur)
		}
		args = append(args, "--", acct)
	default:
		return nil, map[string]any{"code": -32602, "message": "unknown tool"}
	}
	code := sub.Run(args)
	if call.Name == "sb_jobs" && code == 2 {
		return nil, map[string]any{"code": -32602, "message": "invalid job filters or configuration"}
	}
	text := out.String()
	if text == "" {
		text = diag.String()
	}
	if code != 0 && diag.Len() > 0 && out.Len() > 0 {
		text = out.String() + "\n" + diag.String()
	}
	if code != 0 {
		text = fmt.Sprintf("exit %d: %s", code, text)
	}
	content := []map[string]any{{"type": "text", "text": text}}
	// Account ids and limit kinds only; empty when nothing was launched.
	if sub.report != nil && sub.report.Account != "" {
		if b, err := json.Marshal(sub.report); err == nil {
			content = append(content, map[string]any{"type": "text", "text": string(b)})
		}
	}
	return map[string]any{
		"content": content,
		"isError": code != 0,
	}, nil
}
