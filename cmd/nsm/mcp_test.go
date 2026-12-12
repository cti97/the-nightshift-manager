package main

import (
	"bytes"
	"strings"
	"testing"
)

// The CLI half: the MCP command must name the flag it needs rather than starting a server that
// cannot heartbeat or claim. The server itself is covered in internal/mcp.
func TestMCPCommandNamesTheMissingInput(t *testing.T) {
	t.Setenv("NSM_NODE_TOKEN", "node-token")
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no subcommand", []string{"mcp"}, "usage: nsm mcp serve"},
		{"no node", []string{"mcp", "serve", "--harness", "test", "--reach", "host"}, "--node is required"},
		{"no harness", []string{"mcp", "serve", "--node", "n1", "--reach", "host"}, "--harness is required"},
		{"no reach", []string{"mcp", "serve", "--node", "n1", "--harness", "test"}, "--reach is required"},
		{"bad slots", []string{"mcp", "serve", "--node", "n1", "--harness", "test", "--reach", "host", "--slots", "0"}, "--slots must be"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := run(tc.args, &out, &errOut)
			if code != 2 {
				t.Fatalf("exit = %d, want 2; stderr = %s", code, errOut.String())
			}
			if !strings.Contains(errOut.String(), tc.want) {
				t.Fatalf("stderr = %q, want it to contain %q", errOut.String(), tc.want)
			}
		})
	}
}

func TestMCPCommandRequiresTheNodeToken(t *testing.T) {
	t.Setenv("NSM_NODE_TOKEN", "")
	var out, errOut bytes.Buffer
	code := run([]string{"mcp", "serve", "--node", "n1", "--harness", "test", "--reach", "host"}, &out, &errOut)
	if code != 2 || !strings.Contains(errOut.String(), "NSM_NODE_TOKEN is required") {
		t.Fatalf("exit = %d, stderr = %q", code, errOut.String())
	}
}
