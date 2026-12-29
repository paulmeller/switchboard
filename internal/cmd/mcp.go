package cmd

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
)

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func (a *App) checkMCP(c CLI) int {
	var replies bytes.Buffer
	server := *a
	server.In = bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"initialize"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
`)
	server.Out = &replies
	var init struct {
		ID     int
		Result struct {
			ProtocolVersion string
			ServerInfo      struct{ Name, Version string }
		}
	}
	var list struct {
		ID     int
		Result struct {
			Tools []struct {
				Name        string
				Annotations mcpHints
			}
		}
	}
	dec := json.NewDecoder(&replies)
	info := &init.Result.ServerInfo
	if server.serveMCP(c) != 0 || dec.Decode(&init) != nil || init.ID != 1 ||
		info.Name != "switchboard" || info.Version == "" || init.Result.ProtocolVersion == "" ||
		dec.Decode(&list) != nil || list.ID != 2 || len(list.Result.Tools) == 0 {
		return a.fail(1, "MCP handshake failed")
	}
	var tools []map[string]any
	var names []string
	for _, tool := range list.Result.Tools {
		tools = append(tools, map[string]any{"name": tool.Name, "read_only": tool.Annotations.ReadOnly})
		names = append(names, tool.Name)
	}
	return a.emit(c, map[string]any{"ok": true, "server": info.Name, "version": info.Version, "protocol": init.Result.ProtocolVersion, "tools": tools}, []string{
		fmt.Sprintf("OK %s %s (MCP %s)", info.Name, info.Version, init.Result.ProtocolVersion),
		"Tools: " + strings.Join(names, ", "),
	})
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

type mcpHints struct {
	ReadOnly    bool `json:"readOnlyHint"`
	Destructive bool `json:"destructiveHint"`
	Idempotent  bool `json:"idempotentHint"`
	OpenWorld   bool `json:"openWorldHint"`
}

func mcpTools() []map[string]any {
	read := mcpHints{ReadOnly: true, Idempotent: true, OpenWorld: true}
	return []map[string]any{
		{"name": "sb_council", "description": "Run a prompt in parallel and compare replies, optionally validating against a local JSON Schema.", "inputSchema": map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"prompt"}, "properties": map[string]any{
				"prompt": map[string]string{"type": "string"}, "members": map[string]string{"type": "string", "description": "Comma-separated tools or tool/profile targets"},
				"schema": map[string]string{"type": "string"}, "cwd": map[string]string{"type": "string"}, "timeout": map[string]string{"type": "string", "description": "Per-member duration, e.g. 2m"},
			},
		}, "annotations": mcpHints{Destructive: true, OpenWorld: true}},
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
			"annotations": read,
			"description": "Dry-run route a coding task to the best flat-rate AI subscription (Claude, Codex, Antigravity) without launching.",
			"inputSchema": map[string]any{
				"type": "object", "additionalProperties": false,
				"properties": map[string]any{
					"task":    map[string]any{"type": "string", "description": "Task prompt to route"},
					"account": map[string]any{"type": "string", "description": "Optional tool/profile pin"},
				},
				"required": []string{"task"},
			},
		},
		{
			"name":        "sb_exec",
			"annotations": mcpHints{Destructive: true, OpenWorld: true},
			"description": "Stripe and run a coding task non-interactively on the best available subscription CLI (claude -p, codex exec, agy --print, or grok -p). If that account hits a rate or usage limit mid-task, the job is handed off to the next eligible account with a short briefing (not for pinned accounts). The last content item is JSON naming the account that ran last and the handoff chain.",
			"inputSchema": map[string]any{
				"type": "object", "additionalProperties": false,
				"properties": map[string]any{
					"clientRequestId": map[string]any{"type": "string", "pattern": validRequestID.String()},
					"machine":         map[string]any{"type": "string", "description": "Local hostname, short name or local"},
					"task":            map[string]any{"type": "string", "description": "Task prompt to execute headlessly"},
					"account":         map[string]any{"type": "string", "description": "Optional tool/profile pin; disables handoff"},
				},
				"required": []string{"task"},
			},
		},
		{
			"name":        "sb_status",
			"annotations": read,
			"description": "Check account health (ok, cooldown, out_of_credits, signed_out, unknown), login status and local cooldowns across all configured AI CLI accounts.",
			"inputSchema": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{}},
		},
		{
			"name":        "sb_usage",
			"annotations": read,
			"description": "Read normalized quota and remaining headroom across all configured AI CLI accounts.",
			"inputSchema": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{}},
		},
		{
			"name":        "sb_cooldown",
			"annotations": mcpHints{},
			"description": "Report a rate-limit (429) cooldown for an account so switchboard temporarily routes around it. sb_exec sets cooldowns itself when a CLI reports a limit, so this is only needed for limits seen elsewhere.",
			"inputSchema": map[string]any{
				"type": "object", "additionalProperties": false,
				"properties": map[string]any{
					"account":  map[string]any{"type": "string", "description": "Account id (e.g. codex/work)"},
					"duration": map[string]any{"type": "string", "description": "Cooldown duration (e.g. 1h, 30m)"},
				},
				"required": []string{"account"},
			},
		},
	}
}

// One struct per tool, matching its inputSchema. A pointer tells an omitted
// argument from an empty one where the CLI treats them differently.
type (
	mcpNoArgs      struct{}
	mcpCouncilArgs struct {
		Prompt  string `json:"prompt"`
		Members string `json:"members"`
		Schema  string `json:"schema"`
		CWD     string `json:"cwd"`
		Timeout string `json:"timeout"`
	}
	mcpJobsArgs struct {
		UpdatedSince *string `json:"updated_since"`
		Repo         *string `json:"repo"`
		State        *string `json:"state"`
		// JSON Schema counts 2.0 as an integer, so decoding into int would not do.
		Limit *float64 `json:"limit"`
	}
	mcpRouteArgs struct {
		Task    string `json:"task"`
		Account string `json:"account"`
	}
	mcpExecArgs struct {
		Task            string  `json:"task"`
		Account         string  `json:"account"`
		ClientRequestID *string `json:"clientRequestId"`
		Machine         string  `json:"machine"`
	}
	mcpCooldownArgs struct {
		Account  string `json:"account"`
		Duration string `json:"duration"`
	}
)

// decodeArgs fills the struct dst points to from a call's arguments. Names must
// equal a json tag (encoding/json alone ignores case) and null is not a value,
// so a misspelt or mistyped account pin is never silently dropped.
func decodeArgs(raw json.RawMessage, dst any) bool {
	if len(raw) == 0 {
		return true
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	known := map[string]bool{}
	for t, i := reflect.TypeOf(dst).Elem(), 0; i < t.NumField(); i++ {
		known[t.Field(i).Tag.Get("json")] = true
	}
	for name, value := range fields {
		if !known[name] || string(value) == "null" {
			return false
		}
	}
	return json.Unmarshal(raw, dst) == nil
}

func (a *App) callMCPTool(c CLI, raw json.RawMessage) (any, map[string]any) {
	var call struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if json.Unmarshal(raw, &call) != nil {
		return nil, map[string]any{"code": -32602, "message": "invalid params"}
	}
	invalid := func(msg string) (any, map[string]any) {
		return nil, map[string]any{"code": -32602, "message": msg}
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
	if c.NoLog || call.Name == "sb_route" {
		args = append(args, "--no-log")
	}
	switch call.Name {
	case "sb_jobs":
		var in mcpJobsArgs
		if !decodeArgs(call.Arguments, &in) {
			return invalid("invalid job filters")
		}
		args = append(args, "--json", "jobs")
		if in.Limit != nil {
			n := int(*in.Limit)
			if n <= 0 || float64(n) != *in.Limit {
				return invalid("invalid job filters")
			}
			args = append(args, fmt.Sprintf("--limit=%d", n))
		}
		if in.UpdatedSince != nil {
			args = append(args, "--updated-since="+*in.UpdatedSince)
		}
		if in.Repo != nil {
			args = append(args, "--repo="+*in.Repo)
		}
		if in.State != nil {
			args = append(args, "--state="+*in.State)
		}
	case "sb_council":
		var in mcpCouncilArgs
		if !decodeArgs(call.Arguments, &in) || strings.TrimSpace(in.Prompt) == "" {
			return invalid("invalid params")
		}
		if c.DryRun {
			args = append(args, "--dry-run")
		}
		if c.NoModelCheck {
			args = append(args, "--no-model-check")
		}
		args = append(args, "--json", "council", "--prompt-file=-")
		sub.In = strings.NewReader(in.Prompt)
		for _, flag := range [][2]string{{"members", in.Members}, {"schema", in.Schema}, {"cwd", in.CWD}, {"timeout", in.Timeout}} {
			if flag[1] != "" {
				args = append(args, "--"+flag[0]+"="+flag[1])
			}
		}
	case "sb_route":
		var in mcpRouteArgs
		if !decodeArgs(call.Arguments, &in) || in.Task == "" {
			return invalid("invalid params")
		}
		if in.Account != "" {
			args = append(args, "--account="+in.Account)
		}
		args = append(args, "--dry-run", "--json", "run", "--", in.Task)
	case "sb_exec":
		var in mcpExecArgs
		if !decodeArgs(call.Arguments, &in) || in.Task == "" {
			return invalid("invalid params")
		}
		if c.DryRun {
			args = append(args, "--dry-run")
		}
		if in.Account != "" {
			args = append(args, "--account="+in.Account)
		}
		if id := in.ClientRequestID; id != nil {
			if !validRequestID.MatchString(*id) {
				return invalid("invalid clientRequestId")
			}
			args = append(args, "--client-request-id="+*id)
		}
		// An empty machine means local, the same as none.
		if in.Machine != "" {
			args = append(args, "--machine="+in.Machine)
		}
		args = append(args, "exec", "--", in.Task)
		sub.report = &execReport{Handoffs: []handoffStep{}}
	case "sb_status", "sb_usage":
		if !decodeArgs(call.Arguments, &mcpNoArgs{}) {
			return invalid("invalid params")
		}
		args = append(args, "--json", strings.TrimPrefix(call.Name, "sb_"))
	case "sb_cooldown":
		var in mcpCooldownArgs
		if !decodeArgs(call.Arguments, &in) || in.Account == "" {
			return invalid("invalid params")
		}
		args = append(args, "--json", "cooldown")
		if in.Duration != "" {
			args = append(args, "--duration="+in.Duration)
		}
		args = append(args, "--", in.Account)
	default:
		return invalid("unknown tool")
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
