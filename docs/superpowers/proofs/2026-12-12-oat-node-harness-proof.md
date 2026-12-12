# A real harness: `oat node` from open-agent-team

Run on 2026-12-12 against `bin/nsm` built from `main` (`ab3c331`) and
[open-agent-team](https://github.com/cti97/open-agent-team) at `fa5f73c` (the first run) and the
same checkout plus the action-scoped grant change (the approval run). The oat side ran its own demo
fixture: a throwaway repository with a failing test, a scripted model, a bare `origin` and a stub
`gh`. No network, no GPU and no real pull request.

This is the cross-repo version of the M8 proof: the earlier one wrapped a shell script, which proves
the board around a harness. This one runs a real program that has its own contract, worktrees,
checks, held-out tests and review, and asks whether the two coordinate through the seam and nothing
else. Two runs are recorded: one with `--yes` (no human), and one through the board's approval gate.

## The first run: `--yes`, no human in the loop

The node was started with a real binary and an absolute harness path, because the run directory is
empty and only `PATH`/`HOME` survive from the agent:

```sh
NSM_NODE_TOKEN=… nsm agent run --board http://127.0.0.1:19653 \
  --node <node_id> --provides harness:oat --reach host \
  --sandbox-root /tmp/nsm-oat/runs \
  --executor command --harness oat \
  --run-cmd '/Users/ixici/git/open-agent-team/.venv/bin/oat node \
    --repo /tmp/nsm-oat/demo --yes --gh /tmp/nsm-oat/bin/gh --no-publish'
```

The item was filed through the board's own API as `#1 add multiply`, needed only `harness:oat`, and
was placed on the node through the ordinary candidate path (`proof-oat via proof-1 @host`).

| step | observation |
|---|---|
| placement | item `64e8f9ec…`, needs `harness:oat`, placed on `proof-oat` through the model row `proof-1` |
| claim | run `7bc760ee…`, attempt 1 |
| the harness | `oat node` read `NSM_BRIEF_FILE`, mapped the title to issue `#1`, and ran its six roles |
| oat's result | `phase: delivered`, candidate `b71d09f`, review `PASS`, checks exit `0`, holdouts `H1`/`H2`/`H3` passed |
| the board | item `done`; the summary is oat's output, including `issue #1 …` and `prepare`/`contract`/`build`/`verify` |
| the ledger | `runs: 1 | spent: 0 | unmetered: 1`; `token_source: unknown`, input/output `0` |

The ledger line is the point of the exercise. oat's scripted endpoint reports no usage, so it writes
no `NSM_USAGE.json`; the board records the run as *unknown* rather than free. That is M8's Rule 2
holding against a real harness, not a test double.

## The second run: the board's approval gate

The first run's `--yes` is an auto-approval — the board never had a chance to answer. The second
run removed both `--yes` and oat's fallback `--approve-on-retry`, so the only way it could finish
was the board's grant arriving on the retry. The harness printed what it received before running:

```sh
NSM_NODE_TOKEN=… nsm agent run --board http://127.0.0.1:20552 \
  --node <node_id> --provides harness:oat --reach host \
  --sandbox-root /tmp/nsm-oat-approval/runs \
  --executor command --harness oat \
  --run-cmd 'echo approval=${NSM_APPROVED_ACTION:-none} note=${NSM_APPROVED_NOTE:-none}; \
    /Users/ixici/git/open-agent-team/.venv/bin/oat node \
    --repo /tmp/nsm-oat-approval/demo --gh /tmp/nsm-oat-approval/bin/gh --no-publish'
```

| step | observation |
|---|---|
| item filed | `#1 add multiply`, needs `harness:oat`; claimed on the first poll |
| attempt 1 | oat exits **75** with `NSM-ESCALATE: approve_contract \| contract for issue #1 needs approval…`; item `needs_approval` |
| the approvals list | `action: approve_contract`, reason carries oat's own sentence and the holdout note |
| operator approves | `POST /admin/approvals/<item>` → `200`, item `queued` |
| attempt 2 | claim carries the grant; the harness's own line reads `approval=approve_contract note=approved in the proof`; oat logs `resuming at phase 'contract'` |
| outcome | item `done`; runs `(escalated, unknown)` then `(ok, unknown)`; ledger `unmetered_runs: 2` |

The `contract auto-approved (--yes)` line in oat's log is the option name, not the CLI flag: the
flag was not passed. The grant set `yes`, and the proof's `approval=approve_contract` line is the
evidence that the action reached the harness.

## What the proof found

1. **The oat docs' nsm example did not run.** At `fa5f73c`, `README.md` and `docs/agent-workflow.md`
   showed `nsm agent run … --repo /srv/oat`, but `nsm agent run` has no `--repo` flag, and it requires
   `--node`, `--reach` and an absolute `--sandbox-root`. The working invocation is the one above;
   the two docs were corrected in the working tree (not in that commit).
2. **The approval grant was invisible to a command harness.** `commandEnv` exported the item and
   the attempt but not `approval_granted`, so a harness could only guess from `NSM_ATTEMPT` whether
   a human had approved — and a lost lease produces the same attempt. This was the blocking defect
   in the second run: without a signal, oat escalated again after the approval. The fix exports
   `NSM_APPROVED_ACTION` and `NSM_APPROVED_NOTE` on the claim that consumes the grant; the action
   is what matters, because a grant names exactly one. A bare `NSM_APPROVED=1` would have been
   simpler and wrong: an approval to file an item would have authorised a contract. A claim with
   no grant (a lost lease) exports nothing, so the harness fails closed.
3. **`--no-publish` still reports `phase: delivered`.** The PR is not opened — the report says so in
   a note and `pr_url` is empty — but a client that reads only `phase` would believe one exists.
   `verified` (or `delivered (dry run)`) would be truer; the board's summary shows
   `phase=delivered pr=(not opened)`, so this is wording, not a lost delivery.
4. **The two coordinators stay apart.** `oat node` never touched the board's token, and the board
   never learned what a contract is; the shared vocabulary is the item/run/brief variables, the
   exit code, the usage file and the action-scoped grant.

## What this proof does not show

- **No real model.** The demo's scripted provider stands in for weights; the model-facing path is
  covered by oat's own suite. This proof is about the board/harness seam, not model quality.
- **No publish.** `--no-publish` plus a stub `gh`; the push and draft-PR path is oat's own delivery
  proof and tests. The board's release channel was not involved.
- **No lost-lease retry.** The absence of `NSM_APPROVED_ACTION` on a reaper requeue is covered by
  `TestAHarnessWithoutAGrantSeesNoApproval`; running the 300 s reaper window by hand would prove the
  clock, not the protocol.
- **Nothing on a Pi.** No item was placed on a steward, and no sandbox-requiring item was involved.
