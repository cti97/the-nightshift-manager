// Package mcp is the node-side Model Context Protocol shim (M8 T4).
//
// It speaks the tools capability of MCP over stdio — JSON-RPC 2.0, one object per line — and wraps
// the node calls that already exist: claim, start, report, escalate, thread. The server is the node:
// it heartbeats with NSM_NODE_TOKEN and declares harness:<name>, so a tool-calling harness can pull
// work as tools without a wrapper command and without ever seeing the token.
//
// Three rules make the shim honest rather than a second coordinator:
//
//  1. Every tool is one existing board call. The shim adds no state and no policy; a claim through
//     MCP is the same claim `agent run` makes.
//  2. A board refusal is a tool result with isError:true, not a JSON-RPC protocol error. The harness
//     can tell "the board said no" from "the message was malformed".
//  3. Token accounting defaults to unknown. A model is not a meter; an omitted token_source must
//     never become reported, 0 (M8 Rule 2).
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/cti97/the-nightshift-manager/internal/agent"
	"github.com/cti97/the-nightshift-manager/internal/board"
	"github.com/cti97/the-nightshift-manager/internal/caps"
	"github.com/cti97/the-nightshift-manager/internal/version"
)

const (
	// ProtocolVersion is the newest MCP revision this shim speaks. The tools capability is stable
	// across the revisions below; a client's known version is echoed, anything else gets this one.
	ProtocolVersion = "2025-06-18"
	// maxLineBytes bounds one JSON-RPC message. A tool call carries prose, not an attachment; a
	// larger line is refused rather than buffered.
	maxLineBytes = 1 << 20
	// defaultHeartbeat is the agent's own cadence (spec §10). The server is a node; a node that
	// does not heartbeat is offline and can claim nothing.
	defaultHeartbeat = 15 * time.Second
	// defaultSlots is what the shim advertises and lets the model ask for. The board's node
	// concurrency is the real cap.
	defaultSlots = 1
	// maxSlots is a sanity bound on the claim request. A model asking for more than this is not
	// describing a capacity; the board's concurrency would refuse it anyway.
	maxSlots = 64
	// maxAuthorBytes mirrors the board's prose bound closely enough to fail before the request.
	maxAuthorBytes = 128
)

var supportedProtocols = map[string]bool{
	"2024-11-05": true,
	"2025-03-26": true,
	"2025-06-18": true,
}

// Config is everything the shim needs. The CLI fills it from flags and the environment; tests fill
// it with pipes and a fake board.
type Config struct {
	BaseURL   string
	Token     string
	Node      string // label for stderr only; the board identifies the node by Token
	Harness   string // declared as harness:<name>; required
	Provides  []string
	Reaches   []string
	Slots     int
	Author    string // thread author; default "mcp"
	Heartbeat time.Duration
	In        io.Reader
	Out       io.Writer
	ErrOut    io.Writer
}

// Server is the stdio MCP server. It is safe for one reader and one heartbeat goroutine; the board
// client it holds is stateless.
type Server struct {
	cfg      Config
	c        *agent.Client
	provides []string
	// lastStatus is written only by the heartbeat path, after the initial synchronous beat.
	lastStatus string
}

func New(cfg Config) (*Server, error) {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, errors.New("mcp: a board URL is required")
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("mcp: NSM_NODE_TOKEN is required")
	}
	if strings.TrimSpace(cfg.Harness) == "" {
		return nil, errors.New("mcp: a harness name is required (it is declared as harness:<name>)")
	}
	if cfg.Slots == 0 {
		cfg.Slots = defaultSlots
	}
	if cfg.Slots < 1 || cfg.Slots > maxSlots {
		return nil, fmt.Errorf("mcp: slots must be between 1 and %d", maxSlots)
	}
	if cfg.Author == "" {
		cfg.Author = "mcp"
	}
	if len(cfg.Author) > maxAuthorBytes {
		return nil, fmt.Errorf("mcp: the thread author is %d bytes; a name is at most %d", len(cfg.Author), maxAuthorBytes)
	}
	if cfg.Heartbeat <= 0 {
		cfg.Heartbeat = defaultHeartbeat
	}
	if cfg.In == nil {
		cfg.In = os.Stdin
	}
	if cfg.Out == nil {
		cfg.Out = os.Stdout
	}
	if cfg.ErrOut == nil {
		cfg.ErrOut = os.Stderr
	}
	reaches := make([]string, 0, len(cfg.Reaches))
	for _, r := range cfg.Reaches {
		r = strings.TrimSpace(r)
		if r == "" {
			return nil, errors.New("mcp: reach classes must be non-empty")
		}
		reaches = append(reaches, r)
	}
	if len(reaches) == 0 {
		return nil, errors.New("mcp: at least one reach class is required (host, lan, wan)")
	}
	cfg.Reaches = reaches

	provides, err := caps.Parse(append(append([]string{}, cfg.Provides...), "harness:"+strings.TrimSpace(cfg.Harness)))
	if err != nil {
		return nil, fmt.Errorf("mcp: provides: %w", err)
	}
	if err := caps.ConfinementConflict(provides); err != nil {
		return nil, err
	}
	return &Server{cfg: cfg, c: agent.NewClient(cfg.BaseURL, cfg.Token), provides: provides}, nil
}

// Serve heartbeats once, then reads JSON-RPC messages until the input ends or the context is
// cancelled. The first heartbeat is synchronous so the node is eligible before the first claim.
func (s *Server) Serve(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.heartbeat(ctx)

	hbCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		s.heartbeatLoop(hbCtx)
	}()
	defer func() {
		cancel()
		<-hbDone
	}()

	sc := bufio.NewScanner(s.cfg.In)
	sc.Buffer(make([]byte, 64*1024), maxLineBytes)
	for sc.Scan() {
		if ctx.Err() != nil {
			return nil
		}
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		s.handleLine(ctx, line)
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			s.writeError(nil, codeInvalidRequest, fmt.Sprintf("a message exceeded the %d-byte line cap", maxLineBytes))
			return fmt.Errorf("mcp: a message exceeded the %d-byte line cap", maxLineBytes)
		}
		return fmt.Errorf("mcp: read: %w", err)
	}
	return nil
}

func (s *Server) heartbeatLoop(ctx context.Context) {
	t := time.NewTicker(s.cfg.Heartbeat)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.heartbeat(ctx)
		}
	}
}

// heartbeat restates what this node can do. It is a node like any other: provides_live is what the
// shim will actually advertise, and the harness capability is the only one it adds itself.
func (s *Server) heartbeat(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	resp, err := s.c.Heartbeat(ctx, board.HeartbeatRequest{
		ProvidesLive: s.provides,
		ReachClasses: s.cfg.Reaches,
		FreeSlots:    s.cfg.Slots,
		AgentVersion: version.String(),
		Protocol:     board.ProtocolMax,
	})
	if err != nil {
		if ctx.Err() == nil {
			s.logf("heartbeat: %v", err)
		}
		return
	}
	if resp.Status == s.lastStatus {
		return
	}
	switch resp.Status {
	case "online":
		s.logf("online: %d queued, %d awaiting approval", resp.Queued, resp.Approvals)
	case "incompatible":
		s.logf("board marked this node incompatible; it can claim nothing")
	default:
		s.logf("board status %q; it can claim nothing", resp.Status)
	}
	s.lastStatus = resp.Status
}

func (s *Server) logf(format string, args ...any) {
	prefix := "nsm mcp"
	if s.cfg.Node != "" {
		prefix += " " + s.cfg.Node
	}
	fmt.Fprintf(s.cfg.ErrOut, prefix+": "+format+"\n", args...)
}

// --------------------------------------------------------------------------- //
// JSON-RPC
// --------------------------------------------------------------------------- //

const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (s *Server) handleLine(ctx context.Context, line []byte) {
	var req rpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		s.writeError(nil, codeParseError, "parse error: "+err.Error())
		return
	}
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		s.writeError(req.ID, codeInvalidRequest, `invalid request: jsonrpc must be "2.0" and method is required`)
		return
	}
	if len(req.ID) == 0 {
		// MCP notifications carry no id and get no reply. The only ones this shim needs are the
		// client's "initialized" signal and a cancellation it has nothing in flight to cancel.
		return
	}
	switch req.Method {
	case "initialize":
		s.handleInitialize(req)
	case "ping":
		s.writeResult(req.ID, map[string]any{})
	case "tools/list":
		s.writeResult(req.ID, map[string]any{"tools": s.toolSpecs()})
	case "tools/call":
		s.handleToolsCall(ctx, req)
	default:
		s.writeError(req.ID, codeMethodNotFound, "method not found: "+req.Method)
	}
}

func (s *Server) handleInitialize(req rpcRequest) {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &p); err != nil {
			s.writeError(req.ID, codeInvalidParams, "initialize: "+err.Error())
			return
		}
	}
	negotiated := ProtocolVersion
	if supportedProtocols[p.ProtocolVersion] {
		negotiated = p.ProtocolVersion
	} else if p.ProtocolVersion != "" {
		s.logf("client requested MCP %s; answering with %s", p.ProtocolVersion, negotiated)
	}
	s.writeResult(req.ID, map[string]any{
		"protocolVersion": negotiated,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": "nsm", "version": version.String()},
		"instructions": "Claim work with board_claim; call board_start with the run_id it returns; " +
			"finish with board_report. board_escalate parks the run for a human; board_thread posts one turn.",
	})
}

func (s *Server) handleToolsCall(ctx context.Context, req rpcRequest) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if len(req.Params) == 0 {
		s.writeError(req.ID, codeInvalidParams, "tools/call: params are required")
		return
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		s.writeError(req.ID, codeInvalidParams, "tools/call: "+err.Error())
		return
	}
	if strings.TrimSpace(p.Name) == "" {
		s.writeError(req.ID, codeInvalidParams, "tools/call: name is required")
		return
	}
	if !knownTool(p.Name) {
		s.writeError(req.ID, codeInvalidParams, "unknown tool: "+p.Name)
		return
	}
	if len(p.Arguments) == 0 {
		p.Arguments = json.RawMessage("{}")
	}
	out, err := s.callTool(ctx, p.Name, p.Arguments)
	if err != nil {
		s.writeToolError(req.ID, err)
		return
	}
	s.writeToolResult(req.ID, out)
}

func (s *Server) write(v any) {
	if err := json.NewEncoder(s.cfg.Out).Encode(v); err != nil {
		s.logf("write: %v", err)
	}
}

func (s *Server) writeResult(id json.RawMessage, result any) {
	s.write(rpcResponse{JSONRPC: "2.0", ID: id, Result: result})
}

func (s *Server) writeError(id json.RawMessage, code int, message string) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	s.write(rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: message}})
}

func (s *Server) writeToolResult(id json.RawMessage, v any) {
	text := "ok"
	if v != nil {
		raw, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			text = fmt.Sprintf("%v", v)
		} else {
			text = string(raw)
		}
	}
	s.writeResult(id, map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
		"isError": false,
	})
}

func (s *Server) writeToolError(id json.RawMessage, err error) {
	s.writeResult(id, map[string]any{
		"content": []map[string]any{{"type": "text", "text": err.Error()}},
		"isError": true,
	})
}

// --------------------------------------------------------------------------- //
// Tools
// --------------------------------------------------------------------------- //

const (
	toolClaim    = "board_claim"
	toolStart    = "board_start"
	toolReport   = "board_report"
	toolEscalate = "board_escalate"
	toolThread   = "board_thread"
)

func knownTool(name string) bool {
	switch name {
	case toolClaim, toolStart, toolReport, toolEscalate, toolThread:
		return true
	}
	return false
}

type toolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func (s *Server) toolSpecs() []toolSpec {
	return []toolSpec{
		{
			Name: toolClaim,
			Description: "Claim up to slots items for this node. Returns the claims, including the " +
				"run_id and brief. Call board_start with the run_id before working.",
			InputSchema: object(map[string]any{
				"slots": map[string]any{
					"type": "integer", "minimum": 1, "maximum": s.cfg.Slots,
					"description": "how many items to ask for (default 1)",
				},
			}),
		},
		{
			Name:        toolStart,
			Description: "Tell the board this claimed run has begun. Call it once per run_id.",
			InputSchema: object(map[string]any{
				"run_id": map[string]any{"type": "string", "minLength": 1},
			}, "run_id"),
		},
		{
			Name: toolReport,
			Description: "Finish a run with status ok or error. token_source defaults to unknown; " +
				"pass reported only when the numbers are measured, never 0 as a guess.",
			InputSchema: object(map[string]any{
				"run_id":          map[string]any{"type": "string", "minLength": 1},
				"status":          map[string]any{"type": "string", "enum": []string{"ok", "error"}},
				"summary":         map[string]any{"type": "string"},
				"tokens_in":       tokenProp(),
				"tokens_out":      tokenProp(),
				"reserved_tokens": tokenProp(),
				"token_source":    tokenSourceProp(),
				"error":           map[string]any{"type": "string"},
				"transcript_path": map[string]any{"type": "string"},
			}, "run_id", "status"),
		},
		{
			Name: toolEscalate,
			Description: "Park the run for a human decision. action is a short verb; reason is " +
				"what the operator reads. The run ends and the item waits for approval.",
			InputSchema: object(map[string]any{
				"run_id":          map[string]any{"type": "string", "minLength": 1},
				"action":          map[string]any{"type": "string", "minLength": 1},
				"reason":          map[string]any{"type": "string", "minLength": 1},
				"options":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"tokens_in":       tokenProp(),
				"tokens_out":      tokenProp(),
				"reserved_tokens": tokenProp(),
				"token_source":    tokenSourceProp(),
			}, "run_id", "action", "reason"),
		},
		{
			Name: toolThread,
			Description: "Post one turn to a thread as this node. Turns alternate; body is prose. " +
				"tokens is the measured cost if you have it, otherwise omit it.",
			InputSchema: object(map[string]any{
				"thread_id": map[string]any{"type": "string", "minLength": 1},
				"body":      map[string]any{"type": "string", "minLength": 1},
				"tokens":    tokenProp(),
			}, "thread_id", "body"),
		},
	}
}

func object(props map[string]any, required ...string) map[string]any {
	m := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		m["required"] = required
	}
	return m
}

func tokenProp() map[string]any {
	return map[string]any{"type": "integer", "minimum": 0, "maximum": 1000000000}
}

func tokenSourceProp() map[string]any {
	return map[string]any{
		"type": "string", "enum": []string{"reported", "estimated", "unknown"},
		"description": "where the numbers came from; omitted means unknown, never reported zero",
	}
}

func (s *Server) callTool(ctx context.Context, name string, raw json.RawMessage) (any, error) {
	switch name {
	case toolClaim:
		return s.toolClaim(ctx, raw)
	case toolStart:
		return s.toolStart(ctx, raw)
	case toolReport:
		return s.toolReport(ctx, raw)
	case toolEscalate:
		return s.toolEscalate(ctx, raw)
	case toolThread:
		return s.toolThread(ctx, raw)
	}
	return nil, fmt.Errorf("unknown tool: %s", name)
}

func decodeArgs(raw json.RawMessage, v any) error {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("arguments: %w", err)
	}
	return nil
}

func (s *Server) toolClaim(ctx context.Context, raw json.RawMessage) (any, error) {
	var a struct {
		Slots *int `json:"slots"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	slots := defaultSlots
	if a.Slots != nil {
		slots = *a.Slots
	}
	if slots < 1 || slots > s.cfg.Slots {
		return nil, fmt.Errorf("slots must be between 1 and %d", s.cfg.Slots)
	}
	items, err := s.c.Claim(ctx, slots)
	if err != nil {
		return nil, toolError(err)
	}
	if items == nil {
		items = []board.ClaimedItem{}
	}
	return items, nil
}

func (s *Server) toolStart(ctx context.Context, raw json.RawMessage) (any, error) {
	var a struct {
		RunID string `json:"run_id"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.RunID) == "" {
		return nil, errors.New("run_id is required")
	}
	if err := s.c.Start(ctx, a.RunID); err != nil {
		return nil, toolError(err)
	}
	return map[string]string{"status": "running"}, nil
}

func (s *Server) toolReport(ctx context.Context, raw json.RawMessage) (any, error) {
	var a struct {
		RunID          string `json:"run_id"`
		Status         string `json:"status"`
		Summary        string `json:"summary"`
		TokensIn       int    `json:"tokens_in"`
		TokensOut      int    `json:"tokens_out"`
		ReservedTokens int    `json:"reserved_tokens"`
		TokenSource    string `json:"token_source"`
		Error          string `json:"error"`
		Transcript     string `json:"transcript_path"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.RunID) == "" {
		return nil, errors.New("run_id is required")
	}
	if a.Status != "ok" && a.Status != "error" {
		return nil, errors.New(`status must be "ok" or "error"`)
	}
	if a.TokensIn < 0 || a.TokensOut < 0 || a.ReservedTokens < 0 {
		return nil, errors.New("token counts must be non-negative")
	}
	source, err := normalizeTokenSource(a.TokenSource)
	if err != nil {
		return nil, err
	}
	res, err := s.c.Report(ctx, a.RunID, board.ReportRequest{
		Status:         a.Status,
		TokenSource:    source,
		Summary:        a.Summary,
		TokensIn:       a.TokensIn,
		TokensOut:      a.TokensOut,
		ReservedTokens: a.ReservedTokens,
		Error:          a.Error,
		Transcript:     a.Transcript,
	})
	if err != nil {
		return nil, toolError(err)
	}
	return res, nil
}

func (s *Server) toolEscalate(ctx context.Context, raw json.RawMessage) (any, error) {
	var a struct {
		RunID          string   `json:"run_id"`
		Action         string   `json:"action"`
		Reason         string   `json:"reason"`
		Options        []string `json:"options"`
		TokensIn       int      `json:"tokens_in"`
		TokensOut      int      `json:"tokens_out"`
		ReservedTokens int      `json:"reserved_tokens"`
		TokenSource    string   `json:"token_source"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.RunID) == "" || strings.TrimSpace(a.Action) == "" || strings.TrimSpace(a.Reason) == "" {
		return nil, errors.New("run_id, action and reason are required")
	}
	if a.TokensIn < 0 || a.TokensOut < 0 || a.ReservedTokens < 0 {
		return nil, errors.New("token counts must be non-negative")
	}
	source, err := normalizeTokenSource(a.TokenSource)
	if err != nil {
		return nil, err
	}
	if len(a.Options) == 0 {
		a.Options = []string{"allow it for this run", "deny"}
	}
	if err := s.c.Escalate(ctx, a.RunID, board.EscalationRequest{
		Action:         a.Action,
		Reason:         a.Reason,
		Options:        a.Options,
		TokensIn:       a.TokensIn,
		TokensOut:      a.TokensOut,
		ReservedTokens: a.ReservedTokens,
		TokenSource:    source,
	}); err != nil {
		return nil, toolError(err)
	}
	return map[string]string{"status": "needs_approval"}, nil
}

func (s *Server) toolThread(ctx context.Context, raw json.RawMessage) (any, error) {
	var a struct {
		ThreadID string `json:"thread_id"`
		Body     string `json:"body"`
		Tokens   *int   `json:"tokens"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.ThreadID) == "" {
		return nil, errors.New("thread_id is required")
	}
	if strings.TrimSpace(a.Body) == "" {
		return nil, errors.New("body is required")
	}
	if a.Tokens != nil && *a.Tokens < 0 {
		return nil, errors.New("tokens must be non-negative")
	}
	res, err := s.c.PostMessage(ctx, a.ThreadID, board.PostMessageRequest{
		Author: s.cfg.Author,
		Body:   a.Body,
		Tokens: a.Tokens,
	})
	if err != nil {
		return nil, toolError(err)
	}
	return res, nil
}

func normalizeTokenSource(raw string) (string, error) {
	switch strings.TrimSpace(raw) {
	case "":
		// A model is not a meter. Omitted must not become "reported, 0" — that is the lie M8
		// Rule 2 exists to prevent.
		return "unknown", nil
	case "reported", "estimated", "unknown":
		return strings.TrimSpace(raw), nil
	default:
		return "", fmt.Errorf("token_source %q must be reported, estimated or unknown", raw)
	}
}

// toolError turns a board refusal into a tool result the model can read. A 4xx is a verdict (stop,
// fix the request); a 5xx or a dead board is not the model's mistake, but both are isError:true so
// the harness can branch on it rather than on English.
func toolError(err error) error {
	var se *agent.StatusError
	if errors.As(err, &se) {
		code := se.Code
		if code == "" {
			code = "no code"
		}
		return fmt.Errorf("board refused %s %s (%s): %s", se.Path, se.Status, code, se.Body)
	}
	return fmt.Errorf("board call failed: %w", err)
}
