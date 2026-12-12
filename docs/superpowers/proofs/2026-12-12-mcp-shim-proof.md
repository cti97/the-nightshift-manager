# The MCP shim against a real board

Run on 2026-12-12 against `bin/nsm` built from `main` (`1324bc7`) plus the MCP shim, a real
`nsm manager serve`, and a real `nsm mcp serve` driven over stdio by a small Python client. The
model is a fake provider — it is there for placement, not for inference. One node (`proof-mcp`,
`harness:test`, reach `host`, concurrency 1) and one item (`mcp proof`, needs `harness:test`).

## The driver

The driver spawns the server with a real node token and speaks JSON-RPC over its stdin/stdout:

```sh
nsm mcp serve --board http://127.0.0.1:21861 --node <node_id> \
  --harness test --reach host --slots 1 --heartbeat 1s
```

It sends `initialize`, `notifications/initialized`, `tools/list`, then `tools/call` for
`board_claim`, `board_start` and `board_report`. The server's stderr is a file; stdout is the
protocol.

## Step → observation

| step | observation |
|---|---|
| `initialize` | `protocolVersion: 2025-06-18`, `serverInfo: nsm`, the `tools` capability |
| `tools/list` | `board_claim`, `board_escalate`, `board_report`, `board_start`, `board_thread` |
| `board_claim` | item `bb4ee5d4…`, run `451d7c8a…`, brief `prove the mcp shim`; placement `proof-mcp via proof-1 @host` |
| `board_start` | `{"status": "running"}` |
| `board_report` | `{"applied": true, "item_status": "done"}`; `token_source` omitted |
| the board | item `done`; runs 1, spent 0, `unmetered_runs: 1`; run `token_source: unknown` |
| the server's stderr | `online: 1 queued, 0 awaiting approval` |

## What the proof found

1. **The server has to heartbeat before it can claim.** It is a node, not a tool dispatcher: the
   first beat is synchronous in `Serve`, and the driver's claim succeeded with the node already
   online. A shim that only answered tool calls would have sat offline forever.
2. **The default `unknown` survives the whole path.** The driver omitted `token_source`; the shim
   set `unknown`; the board recorded `unmetered_runs: 1` rather than `reported, 0`. That is M8 Rule
   2 end to end, with a model-facing caller that is not a meter.
3. **stdout stayed a protocol stream.** The heartbeat line went to stderr; every stdout line was
   JSON-RPC. A harness can read the stream without filtering logs.
4. **The tool result is parseable data, not prose.** The claim result is a text block containing
   pretty-printed JSON; the driver read the `run_id` from it and passed it to `board_start` without
   guessing.

## What this proof does not show

- **No real model or harness.** The fake provider exists so placement has a row; what a harness does
  with the claim is its own business.
- **No escalation or thread call by hand.** Their request shapes are covered by
  `TestMCPEscalateCarriesTheQuestion` and `TestMCPThreadPostsAsTheConfiguredAuthor`; the board routes
  are the ones the command executor already uses.
- **No long heartbeat.** The interval was 1s for the proof; the default is 15s.
- **No HTTP transport, resources, prompts or sampling.** The shim is the tools capability over
  stdio, deliberately.
- **No admin tool.** `TestMCPServesNoAdminTools` pins the closed list, and the proof's only calls
  were the node routes.
