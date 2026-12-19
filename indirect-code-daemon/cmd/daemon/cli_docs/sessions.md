# Indirect Code Sessions & Recovery

The daemon owns all session state on disk under `<slot>/sessions/`. The browser UI only mirrors snapshots.

## On-Disk Storage Formats

### v2 Tiered Segmented Format (default)

```text
<slot>/sessions/<sessionId>/
  meta.json             # O(1) session metadata (status, title, options, skills, widgets, bgTasks, goal)
  manifest.json         # warm/cold segment manifest
  turn.idx              # fixed-record turn index for random-access history pagination
  seg-NNNNNN.turns      # warm-tier uncompressed turn segment records
  seg-NNNNNN.diffs      # warm-tier file-change balloon diff records
  seg-NNNNNN.turns.zst  # cold-tier seekable Zstandard compressed turn archive
  seg-NNNNNN.diffs.zst  # cold-tier seekable Zstandard compressed diff archive
  seg-NNNNNN.fidx       # cold-tier frame index for random-access seeks
  attachments/          # user-uploaded attachments
```

Inline images are externalized to `<slot>/blobs/` (content-addressed SHA-256 blobs).

### Legacy v1 Format

`<slot>/sessions/<sessionId>.jsonl` stores one JSON line per turn (`"kind":"turn"`) followed by a trailing metadata line (`"kind":"meta"`). Sessions auto-migrate to v2 when opened cleanly without a WAL.

### Active-Turn Write-Ahead Log (WAL)

While a turn is running (`status: "running"`), frozen session files remain untouched and incremental events append to `<slot>/sessions/<sessionId>.wal.jsonl`:

- Line 1 is always `{"v":1,"type":"header","header":{...}}`.
- Subsequent lines record `msg`, `usage`, `compaction`, `todos`, `queue`, `title`, `model`, `options`, `turn_state`, `widgets`, `skills`, `session_grants`, `goal`, `bg_task`, `bg_chunk`, `bg_finish`, and `meta` events.
- At turn completion, the daemon checkpoints into v2 segments + `meta.json` and deletes `<id>.wal.jsonl`.

### Background Runner Files

Every `bash` / `run_code` command runs inside a detached `--runner`:

- `<root>/runners/<jobId>.state.json`: durable recovery contract (PID, process identity, command PID/PGID, status, paths).
- `<root>/runners/<jobId>.disposition`: `background`, `inline`, `suppressed`, or `cancelled`.
- `<root>/runners/out/<sessionId>__<jobId>__<startedAt>.log`: GC-exempt output log copied to `<root>/brain/<sessionId>/` at terminal transitions.

## Forensics and Non-Destructive Repair

### Inspect a session

```bash
indirect-code sessions inspect <sessionId> --json
```

Reports `metaValid`, WAL line counts, `walCorruptLines`, `walTornTail`, `danglingToolCalls` (assistant `ToolCallBlock` without a matching `ToolResultBlock`), stuck `"running"` status when inactive in the daemon, and dead orphan runner states referencing the session.

### Create a backup

```bash
indirect-code sessions backup <sessionId>
```

Copies all session files (`<id>/`, `<id>.jsonl`, `<id>.wal.jsonl`, `<id>.turn.json`) into `<slot>/backups/session-<id>-<YYYYMMDD-HHMMSS>/`.

### Repair a broken session

```bash
indirect-code sessions repair <sessionId> --dry-run
indirect-code sessions repair <sessionId>
```

Safety invariants:

- **Refuses active sessions**: if the session has an active turn in the daemon, repair exits with code `2` and instructs you to stop/cancel the turn first.
- **Automatic backup**: non-dry-run repairs always call backup before mutating any file.
- **Repair actions**:
  - `--drop-corrupt-tail`: strips only a corrupt final trailing WAL line (`walTornTail`) atomically; refuses silent skipping when interior WAL lines are corrupt.
  - `--close-dangling-tools`: detects unresolved tool calls after the latest compaction boundary and inserts synthetic `tool_result` error blocks (`TOOL_OUTCOME_UNKNOWN — session repaired; verify external state before retrying`) immediately after their originating assistant message so upstream LLM APIs never reject orphaned `tool_use` blocks.
  - `--reset-status`: resets stuck `"running"` status to `"idle"` and clears stale turn/approval deadlines.
  - When no specific repair flags are passed, all three safe repairs are evaluated.

## Safe Inspection & Export

`sessions show <id>` and `sessions export <id>` strip cryptographic thinking signatures (`signature`, `encrypted_content`, `thought_signature`) and inline image bytes, and wrap untrusted transcript excerpts in quoted-data framing (`<<<TRANSCRIPT_DATA ... >>>`) to defend against prompt injection and replay leaks.
