## claude-grep

Search Claude Code and interactive Codex session history.

### Quick reference

```bash
claude-grep "pattern"              # regex search
claude-grep -s "meaning query"     # semantic search
claude-grep --json "x" | jq .      # JSON output
claude-grep -p -C 2 "error"        # prompts only, with context
claude-grep -a -d 30 "deploy"      # all projects, 30 days
claude-grep --include-automated "x"  # include jobs and subagents
claude-grep --index --include-automated  # refresh manual and worker indexes
claude-grep --index --status       # index stats
```

### Build

```bash
go build -o claude-grep .
go install .
go vet ./...
scripts/coverage.sh     # all tests + total coverage; exit 1 under 80%. CI runs this
```

### Tests

- `*_test.go` beside each file are unit tests. `e2e*_test.go` build the real binary and
  drive it in a sandbox (`newSandbox`): temp `$HOME`, fixture transcripts, fake ollama.
  A new flag, subcommand or exit path gets an e2e case, because `main()` and the `run*`
  entry points call `os.Exit` and cannot be reached from a unit test.
- Fixture transcripts get an hour-old mtime (`sandbox.session`). Search can skip the
  newest file when it is under 60s old, so a just-written fixture can vanish.
- The bench drops any project whose name contains `claude-grep`. Bench fixtures use
  their own project name, never one derived from the temp dir.
- Coverage of the child binary reaches the profile because `go test -cover` sets
  `GOCOVERDIR` for the test process; the harness builds the child with `-cover`.
- CI uploads to Codecov over OIDC with `fail_ci_if_error: true`. It was `false`, and
  every upload was rejected for seven months while CI stayed green.

### Architecture

| File | Purpose |
|------|---------|
| `main.go` | CLI flags, routing |
| `search.go` | JSONL parsing, regex search, concurrent file processing |
| `codex.go` | Codex rollout discovery, header checks and message parsing |
| `bm25.go` | BM25 query-focused paragraph compression |
| `format.go` | Terminal (colored) and JSON output |
| `index.go` | Ollama embedding, incremental indexer |
| `store.go` | Gob-based vector store on disk |
| `vector.go` | Cosine similarity, semantic search |
| `bench.go` | Session recovery bench: rank scoring + regex-baseline gate |

### Key design decisions

- Zero dependencies (stdlib only + ollama HTTP API)
- Pre-filter Claude files with `bytes.Contains` before JSON parse (10x faster)
- Gob encoding for index (fast serialize/deserialize in Go)
- Concurrent file search with fan-out/fan-in pattern
- Embedding model: `embeddinggemma` with ASYMMETRIC prefixes (`embedQuery` / `embedDoc`).
  Never call `embedRaw` directly — an unprefixed query measured 0.433 gold-rank MRR
  against 0.708 prefixed. Changing `embedModel` invalidates every vector: the gob
  carries `EmbedModel`, a mismatch forces a rebuild, and search says so rather than
  silently returning nothing
- Do not cap ollama's `num_thread`. Measured 2026-11-04: 4 threads saves about 1% of box
  CPU, and any request whose options differ from the loaded model's reloads the runner
  (1.2 to 1.7 s per switch, measured 2026-11-05)
- A dated semantic search skips projects whose newest JSONL predates the cutoff, before
  decoding the gob (a 7-day search read 4.35 GB to use 0.85 GB). A message is written
  before its file's mtime, so the result set is unchanged
- `runIndex` saves a project only when it changed (`dirty`). Saving all of them rewrote
  4.35 GB every 30 minutes
- Semantic threshold `simFloor` is MODEL-SPECIFIC and must be re-measured on every
  model change (nomic ~0.55, mxbai ~0.62, embeddinggemma 0.35). Carrying one over
  guts recall or floods it with noise
- BM25 compression: terminal output shows query-relevant chunks, not blind head truncation
- Sentence-level splitting: large paragraphs broken into sentences for finer BM25 granularity
- Stop word filtering + suffix stemming: deploy matches deployed/deploying/deployment
- Adaptive budget: 15K total chars divided among matches (3 matches=2000 each, 50=300 each)
- Cross-match content dedup: identical compressed text across sessions is collapsed
- Near-miss hints: when regex finds nothing, extracts longest literal and does relaxed search to suggest simpler patterns
- Auto-fallback: when regex finds 0 results and Ollama is running, automatically retries with semantic search
- Ladder routing: regex → tokenized → semantic, but a tokenized result that FILLS
  the result cap is held as a fallback rather than returned, so the vector layer
  answers first. Returning it immediately scored hit@10 0/6 on paraphrase queries.
  Preferring semantic outright is worse, not better: measured hit@1 3→0 on keyword
  queries, so the cheap layer keeps winning when it actually discriminates
- Tokenized tokens are stop-word filtered. The AND gate is per session FILE, and
  files run tens of KB, so keeping "the"/"and"/"for" admitted nearly every session
- Short-pattern warning: patterns with longest literal ≤3 chars get a stderr hint to use `-s` instead
- Match `CODEX_THREAD_ID` against the full header ID before shortening it for display.
  Fall back to the newest file only if no thread matches and the file is recent.
- JSON output (`--json`) preserves full uncompressed text

### Codex rollouts

Even over SSH, `session_meta` reports `Codex Desktop` as the originator. Require
`source=vscode`, `thread_source=user` and no parent thread. Derive the project
from `encodePath(cwd)` and the session ID from the header's `id`. Only the index
key gets the `codex` prefix.

Use only `event_msg` events with `item_completed` for `UserMessage` and
`AgentMessage`. Other records duplicate turns or contain hidden tool context.
Match regexes and check required tokens against the extracted text.

Archived Codex chats still have full transcripts. Even with `--archived`, skip
Codex vectors if the file is gone. A rewritten rollout can grow, so check
`FileMetadata.MessageHash` before reusing vectors for earlier messages.

### What gets indexed for Claude Code (measured 2026-09-08)

`extractText` keeps content blocks of type `text`, `tool_use` and `tool_result`.
Tool output IS indexed.

That reverses a same-day decision made on reasoning rather than measurement. The
argument for excluding it was good: tool output is 13x the text by volume, it is
mostly `ls -l` dumps and file listings, and 5x more entries of noise looked
certain to crowd out real conversation. Every part of that was true except the
conclusion.

On the 17-query corpus, adding tool output:

    text only        hit@1 11  hit@3 13  hit@10 14  MRR 0.709
    text + tools     hit@1 13  hit@3 14  hit@10 16  MRR 0.808

The two worst-ranked queries were exactly the ones whose topic lives mostly in
tool output (decisionPack 21 -> 9, admin-merge 19 -> 8). The predicted crowd-out
did not happen, because 512-char chunking and session-aggregate ranking already
absorb a population imbalance — the same two mechanisms that fixed the archived
crowd-out earlier that day.

The lesson is not "index everything". It is that a volume argument alone does not
predict ranking behaviour, and this is cheap to measure: `model-bakeoff.py
--include-tools` on SkyPilot answers it in minutes.

`flattenToolPayload` sorts object values before joining, because Go map order is
random and an index that reordered between runs would embed identical input to
different vectors.

### Benchmarking recall

`--bench` takes either form:

```bash
claude-grep --bench bench/queries-labeled.json   # labeled: scores rank, can exit 1
claude-grep --bench bench/queries.json           # unlabeled: found/layer only
```

An UNLABELED corpus only proves something came back. It reported 100% while
hit@10 was 0/6, because the tokenized layer answers first with the 100-result
cap and the ladder never reaches the vector layer. Label rows with
`expect_session` (any prefix of the session id) and/or `expect_project` to score
the 1-based rank of that session. The gate has no magic threshold: the ladder
must beat a plain OR-of-words regex over the same corpus.

### Choosing an embedding model

A full reindex is ~6h on box (CPU-bound, no GPU; concurrency plateaus at 4
workers / ~8.4 embeds per second, so there is no local speedup left). Comparing
models against the real index therefore costs most of a day each.

```bash
python3 bench/model-bakeoff.py --models embeddinggemma,mxbai-embed-large
```

It indexes a SUBSET — every labeled target session in full, plus N capped
distractor sessions — and scores the same session-rank metric as the real bench.
Minutes per model, and doc embeddings cache under ~/.cache/claude-grep-bakeoff
so re-running the metric is free. Absolute ranks are optimistic against the full
197k index because the subset is smaller; it is a RELATIVE comparison, which is
what picking a model needs. `claude-grep --bench` stays the gate.

Add a candidate as one row in that file's MODELS table: query prefix, doc
prefix, and its OWN similarity floor. Never reuse another model's floor.

### Agent telemetry

Usage is logged to `~/.claude/search-index/usage.jsonl` (one JSONL line per search).
Run `claude-grep --usage` to see stats: hit rate, empty patterns, BRE usage, retry chains.

Use this data to improve the tool:
- Empty patterns → add hints or new features
- BRE patterns still appearing → CLAUDE.md needs stronger wording
- Retry chains → default scope may be too narrow
- Flag frequency → understand agent vs human usage patterns
