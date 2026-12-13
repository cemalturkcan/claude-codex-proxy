package main

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"syscall"
)

type codexCommand func(context.Context, ...string) *exec.Cmd

func generate(ctx context.Context, turn Turn, emit func(Event) error) error {
	return runCodex(ctx, turn, emit, func(ctx context.Context, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "codex", args...)
	})
}

func codexProcess(ctx context.Context, command codexCommand, args ...string) *exec.Cmd {
	cmd := command(ctx, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	return cmd
}

func codexArgs(ctx context.Context, command codexCommand) ([]string, error) {
	data, err := codexProcess(ctx, command, "mcp", "list", "--json").Output()
	if err != nil {
		return nil, codexFailure(ctx, "Cannot list Codex MCP servers")
	}
	var servers []struct {
		Name    string
		Enabled bool
	}
	if json.Unmarshal(data, &servers) != nil {
		return nil, codexFailure(ctx, "Invalid Codex MCP server list")
	}
	args := []string{"app-server", "--stdio", "--disable", "apps", "--disable", "plugins", "--disable", "hooks", "--disable", "shell_tool", "--disable", "multi_agent", "--disable", "multi_agent_v2", "-c", "web_search=disabled"}
	for _, s := range servers {
		if !s.Enabled {
			continue
		}
		if s.Name == "" || strings.ContainsAny(s.Name, ".=\r\n") {
			return nil, codexFailure(ctx, "Unsupported Codex MCP server name")
		}
		args = append(args, "-c", "mcp_servers."+s.Name+".enabled=false")
	}
	return args, nil
}

func runCodex(ctx context.Context, turn Turn, emit func(Event) error, command codexCommand) error {
	args, err := codexArgs(ctx, command)
	if err != nil {
		return err
	}
	cmd := codexProcess(ctx, command, args...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return codexFailure(ctx, "Cannot open Codex input")
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return codexFailure(ctx, "Cannot open Codex output")
	}
	defer out.Close()
	if err := cmd.Start(); err != nil {
		return codexFailure(ctx, "Cannot start Codex App Server")
	}
	defer func() { cmd.Cancel(); cmd.Wait() }()

	encoder, decoder := json.NewEncoder(in), json.NewDecoder(out)
	send := func(method string, params Object) error {
		req := Object{"method": method, "params": params}
		if method != "initialized" {
			req["id"] = method
		}
		if err := encoder.Encode(req); err != nil {
			return codexFailure(ctx, "Cannot send "+method+" to Codex")
		}
		return nil
	}
	if err := send("initialize", Object{"clientInfo": Object{"name": "claude-codex-proxy", "version": "1"}, "capabilities": Object{"experimentalApi": true}}); err != nil {
		return err
	}
	var threadID string
	start := func() error {
		params := Object{"threadId": threadID, "input": turn.Input}
		if turn.Effort != "" {
			params["effort"] = turn.Effort
		}
		if turn.OutputSchema != nil {
			params["outputSchema"] = turn.OutputSchema
		}
		return send("turn/start", params)
	}
	for {
		var msg codexMessage
		if err := decoder.Decode(&msg); err != nil {
			return codexFailure(ctx, "Codex App Server stopped before the turn completed")
		}
		if msg.Error != nil {
			return msg.Error.apiError()
		}
		p := msg.Params
		switch msg.Method {
		case "":
			switch msg.ID {
			case "initialize":
				if err := send("initialized", Object{}); err != nil {
					return err
				}
				if err := send("thread/start", Object{
					"model": astra, "modelProvider": "openai", "allowProviderModelFallback": false,
					"ephemeral": true, "environments": []string{}, "sandbox": "read-only", "approvalPolicy": "never",
					"baseInstructions": turn.Instructions, "dynamicTools": turn.Tools,
					"config": Object{"model_context_window": 872000},
				}); err != nil {
					return err
				}
			case "thread/start":
				if msg.Result.Model != astra {
					return codexFailure(ctx, "Codex selected a different model")
				}
				threadID = msg.Result.Thread.ID
				if threadID == "" {
					return codexFailure(ctx, "Codex returned no thread ID")
				}
				if len(turn.History) > 0 {
					if err := send("thread/inject_items", Object{"threadId": threadID, "items": turn.History}); err != nil {
						return err
					}
				} else if err := start(); err != nil {
					return err
				}
			case "thread/inject_items":
				if err := start(); err != nil {
					return err
				}
			}
		case "model/rerouted":
			return codexFailure(ctx, "Codex rerouted the model")
		case "item/agentMessage/delta":
			if err := emit(Event{Text: p.Delta}); err != nil {
				return err
			}
		case "thread/tokenUsage/updated":
			total := p.TokenUsage.Total
			if err := emit(Event{InputTokens: total.InputTokens, OutputTokens: total.OutputTokens}); err != nil {
				return err
			}
		case "item/tool/call":
			return emit(Event{ToolID: p.CallID, ToolName: p.Tool, Arguments: p.Arguments})
		case "error":
			if !p.WillRetry && p.Error != nil {
				return p.Error.apiError()
			}
		case "turn/completed":
			if p.Turn.Error != nil {
				return p.Turn.Error.apiError()
			}
			if p.Turn.Status != "completed" {
				return codexFailure(ctx, "Codex turn "+p.Turn.Status)
			}
			return nil
		default:
			if msg.ID != nil {
				return codexFailure(ctx, "Unexpected Codex request: "+msg.Method)
			}
		}
	}
}

type codexMessage struct {
	ID     any
	Method string
	Result struct {
		Thread struct{ ID string }
		Model  string
	}
	Error  *codexError
	Params struct {
		Delta      string
		TokenUsage struct {
			Total struct{ InputTokens, OutputTokens int }
		}
		CallID, Tool string
		Arguments    json.RawMessage
		Error        *codexError
		WillRetry    bool
		Turn         struct {
			Status string
			Error  *codexError
		}
	}
}

type codexError struct {
	Code           int
	Message        string
	CodexErrorInfo any
}

func codexFailure(ctx context.Context, message string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return &APIError{Status: 502, Kind: "api_error", Message: message}
}

func (e codexError) apiError() error {
	status := 502
	switch e.Code {
	case -32602:
		status = 400
	case -32001, 429:
		status = 429
	}
	switch info := e.CodexErrorInfo.(type) {
	case string:
		switch info {
		case "usageLimitExceeded", "rateLimitExceeded", "sessionBudgetExceeded", "apiKeySpendLimitExceeded", "projectSpendLimitExceeded", "organizationSpendLimitExceeded":
			status = 429
		case "contextWindowExceeded":
			return &APIError{400, "invalid_request_error", "capability_rejected: prompt_too_long"}
		case "badRequest":
			status = 400
		case "unauthorized":
			status = 401
		case "modelNotFound":
			status = 404
		case "serverOverloaded", "flexUnavailable", "policyCapacityUnavailable":
			status = 529
		}
	case Object:
		for _, v := range info {
			details, _ := v.(Object)
			if n, ok := details["httpStatusCode"].(float64); ok && n >= 400 && n < 600 {
				status = int(n)
			}
		}
	}
	kind := map[int]string{400: "invalid_request_error", 401: "authentication_error", 403: "permission_error", 404: "not_found_error", 413: "request_too_large", 429: "rate_limit_error", 529: "overloaded_error"}[status]
	if kind == "" {
		kind = "api_error"
	}
	return &APIError{Status: status, Kind: kind, Message: e.Message}
}
