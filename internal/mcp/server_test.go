package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cti97/the-nightshift-manager/internal/board"
)

// --------------------------------------------------------------------------- //
// A fake board: the same routes a node uses, with the calls recorded
// --------------------------------------------------------------------------- //

type boardCall struct {
	Method string
	Path   string
	Auth   string
	Body   []byte
}

type fakeBoard struct {
	t *testing.T

	mu           sync.Mutex
	calls        []boardCall
	claims       []board.ClaimedItem
	reportStatus int
	reportBody   string
	heartbeat    chan struct{}
}

func newFakeBoard(t *testing.T) *fakeBoard {
	t.Helper()
	return &fakeBoard{
		t:         t,
		heartbeat: make(chan struct{}, 1),
		claims: []board.ClaimedItem{{
			RunID: "run-1",
			Brief: "do the thing",
			Item:  board.WorkItem{ID: "item-1", Title: "#1 do the thing", Attempt: 1},
		}},
	}
}

func (f *fakeBoard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, boardCall{
		Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: body,
	})
	f.mu.Unlock()

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/nodes/heartbeat":
		select {
		case f.heartbeat <- struct{}{}:
		default:
		}
		writeJSON(w, http.StatusOK, board.HeartbeatResponse{Status: "online"})
	case r.Method == http.MethodPost && r.URL.Path == "/claim":
		writeJSON(w, http.StatusOK, f.claims)
	case strings.HasSuffix(r.URL.Path, "/start"):
		writeJSON(w, http.StatusOK, map[string]string{"status": "running"})
	case strings.HasSuffix(r.URL.Path, "/report"):
		if f.reportStatus != 0 {
			w.WriteHeader(f.reportStatus)
			_, _ = io.WriteString(w, f.reportBody)
			return
		}
		writeJSON(w, http.StatusOK, board.ReportResult{Applied: true, ItemStatus: "done"})
	case strings.HasSuffix(r.URL.Path, "/approval"):
		writeJSON(w, http.StatusOK, map[string]string{"status": "needs_approval"})
	case strings.HasSuffix(r.URL.Path, "/messages"):
		var req board.PostMessageRequest
		_ = json.Unmarshal(body, &req)
		writeJSON(w, http.StatusCreated, board.PostMessageResult{
			Message:   board.Message{ID: "message-1", ThreadID: "th-1", Author: req.Author, Body: req.Body},
			Remaining: 9,
		})
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"no such route"}}`)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeBoard) snapshot() []boardCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]boardCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *fakeBoard) callsTo(method, path string) []boardCall {
	var out []boardCall
	for _, c := range f.snapshot() {
		if c.Method == method && c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

// --------------------------------------------------------------------------- //
// A server on pipes
// --------------------------------------------------------------------------- //

type mcpConn struct {
	enc *json.Encoder
	dec *json.Decoder
	in  *io.PipeWriter
}

func startMCP(t *testing.T, fb *fakeBoard, mutate ...func(*Config)) *mcpConn {
	t.Helper()
	ts := httptest.NewServer(fb)
	t.Cleanup(ts.Close)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	cfg := Config{
		BaseURL:   ts.URL,
		Token:     "node-token",
		Node:      "node-1",
		Harness:   "test",
		Reaches:   []string{"host"},
		Slots:     1,
		Author:    "mcp",
		Heartbeat: time.Hour, // only the initial, synchronous beat
		In:        inR,
		Out:       outW,
		ErrOut:    &bytes.Buffer{},
	}
	for _, m := range mutate {
		m(&cfg)
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()

	select {
	case <-fb.heartbeat:
	case <-time.After(2 * time.Second):
		t.Fatal("the server never sent its first heartbeat")
	}

	t.Cleanup(func() {
		cancel()
		_ = inW.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("Serve did not return")
		}
		_ = outR.Close()
	})
	return &mcpConn{enc: json.NewEncoder(inW), dec: json.NewDecoder(outR), in: inW}
}

func (c *mcpConn) request(t *testing.T, id int, method string, params any) map[string]any {
	t.Helper()
	if err := c.enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		t.Fatalf("encode %s: %v", method, err)
	}
	var resp map[string]any
	if err := c.dec.Decode(&resp); err != nil {
		t.Fatalf("decode %s: %v", method, err)
	}
	return resp
}

func (c *mcpConn) notify(t *testing.T, method string, params any) {
	t.Helper()
	if err := c.enc.Encode(map[string]any{"jsonrpc": "2.0", "method": method, "params": params}); err != nil {
		t.Fatalf("notify %s: %v", method, err)
	}
}

func (c *mcpConn) initialize(t *testing.T, version string) map[string]any {
	t.Helper()
	resp := c.request(t, 1, "initialize", map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test-harness", "version": "1"},
	})
	c.notify(t, "notifications/initialized", map[string]any{})
	return resp
}

func (c *mcpConn) call(t *testing.T, id int, name string, args any) map[string]any {
	t.Helper()
	return c.request(t, id, "tools/call", map[string]any{"name": name, "arguments": args})
}

func resultOf(t *testing.T, resp map[string]any) map[string]any {
	t.Helper()
	result, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result; response = %v", resp)
	}
	return result
}

func toolText(t *testing.T, resp map[string]any) (string, bool) {
	t.Helper()
	result := resultOf(t, resp)
	content, ok := result["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("no content; response = %v", resp)
	}
	first, ok := content[0].(map[string]any)
	if !ok {
		t.Fatalf("content[0] is not an object: %v", content[0])
	}
	text, _ := first["text"].(string)
	isErr, _ := result["isError"].(bool)
	return text, isErr
}

// --------------------------------------------------------------------------- //
// Handshake and the tool list
// --------------------------------------------------------------------------- //

func TestMCPHandshakeAndToolList(t *testing.T) {
	fb := newFakeBoard(t)
	c := startMCP(t, fb)

	resp := c.initialize(t, ProtocolVersion)
	result := resultOf(t, resp)
	if result["protocolVersion"] != ProtocolVersion {
		t.Fatalf("protocolVersion = %v, want %s", result["protocolVersion"], ProtocolVersion)
	}
	info, ok := result["serverInfo"].(map[string]any)
	if !ok || info["name"] != "nsm" {
		t.Fatalf("serverInfo = %v", result["serverInfo"])
	}
	if info["version"] == "" || info["version"] == nil {
		t.Fatalf("serverInfo.version is empty: %v", info)
	}
	caps, ok := result["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities = %v", result["capabilities"])
	}
	if _, ok := caps["tools"]; !ok {
		t.Fatalf("the server does not declare the tools capability: %v", caps)
	}

	list := resultOf(t, c.request(t, 2, "tools/list", map[string]any{}))
	tools, ok := list["tools"].([]any)
	if !ok {
		t.Fatalf("tools = %v", list["tools"])
	}
	want := []string{"board_claim", "board_start", "board_report", "board_escalate", "board_thread"}
	if len(tools) != len(want) {
		t.Fatalf("tools = %d, want %d: %v", len(tools), len(want), tools)
	}
	for i, w := range want {
		tool, ok := tools[i].(map[string]any)
		if !ok || tool["name"] != w {
			t.Fatalf("tools[%d] = %v, want %s", i, tools[i], w)
		}
		if tool["description"] == "" {
			t.Fatalf("%s has no description", w)
		}
		if _, ok := tool["inputSchema"].(map[string]any); !ok {
			t.Fatalf("%s has no inputSchema: %v", w, tool)
		}
	}
}

func TestMCPServesNoAdminTools(t *testing.T) {
	fb := newFakeBoard(t)
	c := startMCP(t, fb)
	c.initialize(t, ProtocolVersion)

	list := resultOf(t, c.request(t, 2, "tools/list", map[string]any{}))
	for _, raw := range list["tools"].([]any) {
		tool := raw.(map[string]any)
		name, _ := tool["name"].(string)
		if strings.Contains(name, "admin") {
			t.Fatalf("the tool list exposes %q; a node server has no admin tools", name)
		}
	}
	resp := c.call(t, 3, "board_admin", map[string]any{})
	rpcErr, ok := resp["error"].(map[string]any)
	if !ok {
		t.Fatalf("an unknown tool was not a JSON-RPC error: %v", resp)
	}
	if code, _ := rpcErr["code"].(float64); code != codeInvalidParams {
		t.Fatalf("unknown tool code = %v, want %d", rpcErr["code"], codeInvalidParams)
	}
	for _, call := range fb.snapshot() {
		if strings.HasPrefix(call.Path, "/admin") {
			t.Fatalf("the server called an admin route: %s", call.Path)
		}
	}
}

// --------------------------------------------------------------------------- //
// The tools are the node's own calls
// --------------------------------------------------------------------------- //

func TestAClaimThroughMCPIsTheSameClaim(t *testing.T) {
	fb := newFakeBoard(t)
	c := startMCP(t, fb)
	c.initialize(t, ProtocolVersion)

	text, isErr := toolText(t, c.call(t, 2, "board_claim", map[string]any{}))
	if isErr {
		t.Fatalf("claim returned a tool error: %s", text)
	}
	for _, want := range []string{"run-1", "item-1", "do the thing"} {
		if !strings.Contains(text, want) {
			t.Fatalf("claim text does not contain %q:\n%s", want, text)
		}
	}
	claims := fb.callsTo(http.MethodPost, "/claim")
	if len(claims) != 1 {
		t.Fatalf("the board saw %d claims, want 1", len(claims))
	}
	if claims[0].Auth != "Bearer node-token" {
		t.Fatalf("claim auth = %q, want the node token", claims[0].Auth)
	}
	var body board.ClaimRequest
	if err := json.Unmarshal(claims[0].Body, &body); err != nil {
		t.Fatalf("claim body: %v", err)
	}
	if body.FreeSlots != 1 {
		t.Fatalf("free_slots = %d, want 1", body.FreeSlots)
	}

	text, isErr = toolText(t, c.call(t, 3, "board_start", map[string]any{"run_id": "run-1"}))
	if isErr {
		t.Fatalf("start returned a tool error: %s", text)
	}
	if !strings.Contains(text, "running") {
		t.Fatalf("start text = %s", text)
	}
	if starts := fb.callsTo(http.MethodPost, "/runs/run-1/start"); len(starts) != 1 {
		t.Fatalf("the board saw %d starts, want 1", len(starts))
	}
}

func TestMCPReportsATerminalRefusalAsAToolError(t *testing.T) {
	fb := newFakeBoard(t)
	fb.reportStatus = http.StatusConflict
	fb.reportBody = `{"error":{"code":"stale_lease","message":"the run was settled by the reaper"}}`
	c := startMCP(t, fb)
	c.initialize(t, ProtocolVersion)

	resp := c.call(t, 2, "board_report", map[string]any{
		"run_id": "run-1", "status": "ok", "summary": "done",
	})
	if _, ok := resp["error"]; ok {
		t.Fatalf("a board refusal became a JSON-RPC error: %v", resp)
	}
	text, isErr := toolText(t, resp)
	if !isErr {
		t.Fatalf("a 409 was not isError:true: %s", text)
	}
	if !strings.Contains(text, "stale_lease") || !strings.Contains(text, "409") {
		t.Fatalf("the tool error does not carry the board's refusal: %s", text)
	}
}

func TestMCPDefaultsUnknownTokens(t *testing.T) {
	fb := newFakeBoard(t)
	c := startMCP(t, fb)
	c.initialize(t, ProtocolVersion)

	if _, isErr := toolText(t, c.call(t, 2, "board_report", map[string]any{
		"run_id": "run-1", "status": "ok", "summary": "done",
	})); isErr {
		t.Fatal("the report was refused")
	}
	reports := fb.callsTo(http.MethodPost, "/runs/run-1/report")
	if len(reports) != 1 {
		t.Fatalf("the board saw %d reports, want 1", len(reports))
	}
	var reported board.ReportRequest
	if err := json.Unmarshal(reports[0].Body, &reported); err != nil {
		t.Fatalf("report body: %v", err)
	}
	if reported.TokenSource != "unknown" {
		t.Fatalf("token_source = %q, want unknown: a model is not a meter", reported.TokenSource)
	}

	if _, isErr := toolText(t, c.call(t, 3, "board_report", map[string]any{
		"run_id": "run-1", "status": "ok", "summary": "done",
		"tokens_in": 12, "tokens_out": 3, "token_source": "reported",
	})); isErr {
		t.Fatal("the reported-token call was refused")
	}
	reports = fb.callsTo(http.MethodPost, "/runs/run-1/report")
	var actual board.ReportRequest
	if err := json.Unmarshal(reports[len(reports)-1].Body, &actual); err != nil {
		t.Fatalf("report body: %v", err)
	}
	if actual.TokenSource != "reported" || actual.TokensIn != 12 || actual.TokensOut != 3 {
		t.Fatalf("reported body = %+v", actual)
	}
}

func TestMCPEscalateCarriesTheQuestion(t *testing.T) {
	fb := newFakeBoard(t)
	c := startMCP(t, fb)
	c.initialize(t, ProtocolVersion)

	text, isErr := toolText(t, c.call(t, 2, "board_escalate", map[string]any{
		"run_id": "run-1", "action": "delete the cache", "reason": "it is shared",
	}))
	if isErr {
		t.Fatalf("escalate returned a tool error: %s", text)
	}
	escalations := fb.callsTo(http.MethodPost, "/runs/run-1/approval")
	if len(escalations) != 1 {
		t.Fatalf("the board saw %d escalations, want 1", len(escalations))
	}
	var req board.EscalationRequest
	if err := json.Unmarshal(escalations[0].Body, &req); err != nil {
		t.Fatalf("escalation body: %v", err)
	}
	if req.Action != "delete the cache" || req.Reason != "it is shared" {
		t.Fatalf("escalation = %+v", req)
	}
	if len(req.Options) == 0 {
		t.Fatal("the escalation has no options for the operator")
	}
	if req.TokenSource != "unknown" {
		t.Fatalf("token_source = %q, want unknown", req.TokenSource)
	}
}

func TestMCPThreadPostsAsTheConfiguredAuthor(t *testing.T) {
	fb := newFakeBoard(t)
	c := startMCP(t, fb, func(cfg *Config) { cfg.Author = "night-shift" })
	c.initialize(t, ProtocolVersion)

	text, isErr := toolText(t, c.call(t, 2, "board_thread", map[string]any{
		"thread_id": "th-1", "body": "one turn",
	}))
	if isErr {
		t.Fatalf("thread returned a tool error: %s", text)
	}
	posts := fb.callsTo(http.MethodPost, "/threads/th-1/messages")
	if len(posts) != 1 {
		t.Fatalf("the board saw %d posts, want 1", len(posts))
	}
	var req board.PostMessageRequest
	if err := json.Unmarshal(posts[0].Body, &req); err != nil {
		t.Fatalf("message body: %v", err)
	}
	if req.Author != "night-shift" || req.Body != "one turn" {
		t.Fatalf("message = %+v", req)
	}
	if req.Tokens != nil {
		t.Fatalf("tokens = %v, want nil when the harness did not report them", *req.Tokens)
	}
}

// --------------------------------------------------------------------------- //
// The node half: heartbeat, bounds, protocol
// --------------------------------------------------------------------------- //

func TestMCPHeartbeatsTheHarnessCapability(t *testing.T) {
	fb := newFakeBoard(t)
	startMCP(t, fb)

	beats := fb.callsTo(http.MethodPost, "/nodes/heartbeat")
	if len(beats) == 0 {
		t.Fatal("the server never heartbeated")
	}
	var beat board.HeartbeatRequest
	if err := json.Unmarshal(beats[0].Body, &beat); err != nil {
		t.Fatalf("heartbeat body: %v", err)
	}
	found := false
	for _, cap := range beat.ProvidesLive {
		if cap == "harness:test" {
			found = true
		}
		if strings.HasPrefix(cap, "sandbox:") {
			t.Fatalf("the shim claimed confinement it cannot deliver: %v", beat.ProvidesLive)
		}
	}
	if !found {
		t.Fatalf("heartbeat provides_live = %v, want harness:test", beat.ProvidesLive)
	}
	if len(beat.ReachClasses) != 1 || beat.ReachClasses[0] != "host" {
		t.Fatalf("reach = %v", beat.ReachClasses)
	}
	if beat.Protocol != board.ProtocolMax {
		t.Fatalf("protocol = %d, want %d", beat.Protocol, board.ProtocolMax)
	}
	if beat.AgentVersion == "" {
		t.Fatal("the heartbeat does not name the agent version")
	}
}

func TestMCPRefusesAHarnessAndASandbox(t *testing.T) {
	_, err := New(Config{
		BaseURL: "http://127.0.0.1:1", Token: "node-token", Node: "node-1", Harness: "test",
		Provides: []string{"sandbox:seatbelt"}, Reaches: []string{"host"},
	})
	if err == nil {
		t.Fatal("a harness node that also claims seatbelt was accepted")
	}
}

func TestMCPClaimSlotsAreBounded(t *testing.T) {
	fb := newFakeBoard(t)
	c := startMCP(t, fb)
	c.initialize(t, ProtocolVersion)

	text, isErr := toolText(t, c.call(t, 2, "board_claim", map[string]any{"slots": 2}))
	if !isErr {
		t.Fatalf("slots=2 with a one-slot server was accepted: %s", text)
	}
	if !strings.Contains(text, "between 1 and 1") {
		t.Fatalf("the refusal does not name the bound: %s", text)
	}
	if claims := fb.callsTo(http.MethodPost, "/claim"); len(claims) != 0 {
		t.Fatalf("the server claimed %d times despite refusing the argument", len(claims))
	}
}

func TestMCPNegotiatesAKnownProtocol(t *testing.T) {
	fb := newFakeBoard(t)
	c := startMCP(t, fb)

	resp := c.initialize(t, "2024-11-05")
	result := resultOf(t, resp)
	if result["protocolVersion"] != "2024-11-05" {
		t.Fatalf("a known version was not echoed: %v", result["protocolVersion"])
	}

	// A version this binary does not know gets the newest it speaks, not a broken echo.
	other := startMCP(t, newFakeBoard(t))
	resp = other.initialize(t, "1900-01-01")
	if resultOf(t, resp)["protocolVersion"] != ProtocolVersion {
		t.Fatalf("an unknown version was not negotiated down: %v", resultOf(t, resp)["protocolVersion"])
	}
}

func TestMCPRefusesAnOversizedLine(t *testing.T) {
	fb := newFakeBoard(t)
	ts := httptest.NewServer(fb)
	defer ts.Close()

	srv, err := New(Config{
		BaseURL: ts.URL, Token: "node-token", Node: "node-1", Harness: "test",
		Reaches: []string{"host"}, Slots: 1, Author: "mcp", Heartbeat: time.Hour,
		In: strings.NewReader(strings.Repeat("x", maxLineBytes+1)), Out: io.Discard, ErrOut: io.Discard,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = srv.Serve(context.Background())
	if err == nil {
		t.Fatal("a message larger than the line cap was accepted")
	}
	if !strings.Contains(err.Error(), "line cap") {
		t.Fatalf("err = %v, want it to name the line cap", err)
	}
}

func TestMCPRejectsAMalformedRequest(t *testing.T) {
	fb := newFakeBoard(t)
	c := startMCP(t, fb)
	c.initialize(t, ProtocolVersion)

	if _, err := c.in.Write([]byte("{\"jsonrpc\":\"2.0\",\"id\":7,\"method\":\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	var resp map[string]any
	if err := c.dec.Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	rpcErr, ok := resp["error"].(map[string]any)
	if !ok {
		t.Fatalf("a malformed message was not a JSON-RPC error: %v", resp)
	}
	if code, _ := rpcErr["code"].(float64); code != codeParseError {
		t.Fatalf("code = %v, want %d", rpcErr["code"], codeParseError)
	}
}
