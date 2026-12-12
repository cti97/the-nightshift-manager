package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/cti97/the-nightshift-manager/internal/mcp"
)

const mcpUsage = `usage: nsm mcp serve --node ID --harness NAME --reach CLASS[,CLASS] [options]

Runs a Model Context Protocol server on stdio. A tool-calling harness configures it as one MCP
server and claims work through board_claim, board_start, board_report, board_escalate and
board_thread. The node token stays in this process; the model never sees it, and there are no
admin tools.

  --board URL        manager base URL (default http://127.0.0.1:8081)
  --node ID          node id, as registered with the board (required; log label only)
  --harness NAME     harness name, declared as harness:<name> (required)
  --provides LIST    additional live capabilities, comma-separated
  --reach LIST       reach classes this node can use: host, lan, wan (required)
  --slots N          claim slots this server advertises (default 1)
  --author NAME      author used for board_thread (default mcp)
  --heartbeat D      heartbeat interval (default 15s)

The node token comes from NSM_NODE_TOKEN. A harness is not a sandbox: the server declares
harness:<name> and never sandbox:<profile> (the board refuses both).`

func mcpCommand(args []string, out, errOut io.Writer) int {
	if len(args) == 0 || args[0] != "serve" {
		fmt.Fprintln(errOut, mcpUsage)
		return 2
	}
	fs := flag.NewFlagSet("mcp serve", flag.ContinueOnError)
	fs.SetOutput(errOut)
	baseURL := fs.String("board", defaultBoard, "manager base URL")
	node := fs.String("node", "", "node id, as registered with the board (required)")
	harness := fs.String("harness", "", "harness name, declared as harness:<name> (required)")
	provides := fs.String("provides", "", "additional live capabilities, comma-separated")
	reach := fs.String("reach", "", "reach classes this node can use (required)")
	slots := fs.Int("slots", 1, "claim slots this server advertises")
	author := fs.String("author", "mcp", "author used for board_thread")
	heartbeat := fs.Duration("heartbeat", 15*time.Second, "heartbeat interval")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(errOut, "mcp serve: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if strings.TrimSpace(*node) == "" {
		fmt.Fprintln(errOut, "mcp serve: --node is required")
		return 2
	}
	if strings.TrimSpace(*harness) == "" {
		fmt.Fprintln(errOut, "mcp serve: --harness is required: the capability is how work asks for this harness")
		return 2
	}
	if *slots < 1 || *slots > 64 {
		fmt.Fprintln(errOut, "mcp serve: --slots must be between 1 and 64")
		return 2
	}
	if *heartbeat <= 0 {
		fmt.Fprintln(errOut, "mcp serve: --heartbeat must be positive")
		return 2
	}
	token := os.Getenv("NSM_NODE_TOKEN")
	if token == "" {
		fmt.Fprintln(errOut, "mcp serve: NSM_NODE_TOKEN is required")
		return 2
	}
	reaches, err := listFlag("reach", *reach)
	if err != nil {
		fmt.Fprintf(errOut, "mcp serve: %v\n", err)
		return 2
	}
	if len(reaches) == 0 {
		fmt.Fprintln(errOut, "mcp serve: --reach is required: name the reach classes this node can actually use")
		return 2
	}
	providesList, err := listFlag("provides", *provides)
	if err != nil {
		fmt.Fprintf(errOut, "mcp serve: %v\n", err)
		return 2
	}
	srv, err := mcp.New(mcp.Config{
		BaseURL:   *baseURL,
		Token:     token,
		Node:      *node,
		Harness:   *harness,
		Provides:  providesList,
		Reaches:   reaches,
		Slots:     *slots,
		Author:    *author,
		Heartbeat: *heartbeat,
		In:        os.Stdin,
		Out:       out,
		ErrOut:    errOut,
	})
	if err != nil {
		fmt.Fprintf(errOut, "mcp serve: %v\n", err)
		return 2
	}
	if err := srv.Serve(context.Background()); err != nil {
		fmt.Fprintf(errOut, "mcp serve: %v\n", err)
		return 1
	}
	return 0
}
