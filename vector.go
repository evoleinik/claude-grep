package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// simFloor is the minimum cosine for a candidate. It is MODEL-SPECIFIC and the
// scales are not comparable: 0.55 was derived for nomic-embed-text, mxbai sits
// near 0.62, embeddinggemma near 0.35. Carrying a floor across a model change
// silently guts recall or floods it with noise, so re-measure on every change.
//
// Measured for embeddinggemma over 1200 query/distractor pairs plus 4 known-good
// golds on the real index:
//
//	distractors p50 0.186, p90 0.278, p99 0.400, max 0.533
//	gold        min 0.373, max 0.503
//
// Gold overlaps the distractor tail here, so the floor cannot separate on its own
// — ranking does that, and the floor only stops a no-match query returning junk.
// 0.35 sits under every measured gold and above the p90 of noise.
const simFloor = 0.35

type scored struct {
	entry      IndexEntry
	similarity float32
}

// Each project has a single scoring worker. If a rollout grew between
// index runs, verify the embedded prefix once and reuse the read for context.
type liveRollout struct {
	codexSession
	checked, valid bool
	messages       []Message
}

func (r *liveRollout) matchesIndex(meta FileMetadata) bool {
	if !r.checked {
		r.checked = true
		r.valid = meta.current(r.info)
		if !r.valid && meta.Messages > 0 && r.info.Size() >= meta.Size {
			_, messages, err := readCodex(r.path, false)
			r.valid = err == nil && len(messages) >= meta.Messages &&
				messageHash(messages[:meta.Messages]) == meta.MessageHash
			if r.valid {
				r.messages = messages
			}
		}
	}
	return r.valid
}

func semanticSearch(query, searchPath string, opts SearchOpts) ([]Match, error) {
	// Check ollama
	if !ollamaReachable() {
		return nil, fmt.Errorf("ollama not running — start with: ollama serve")
	}

	// Embed the query
	queryVec, err := embedQuery(query)
	if err != nil {
		return nil, fmt.Errorf("failed to embed query: %w", err)
	}

	// Load relevant indexes
	dir := indexDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("no index — run: claude-grep --index")
	}

	// Determine which projects to search
	home, _ := os.UserHomeDir()
	projectsBase := filepath.Join(home, ".claude", "projects")
	searchAll := searchPath == projectsBase

	// Time filter
	var cutoff time.Time
	if opts.MaxAge > 0 {
		cutoff = time.Now().Add(-opts.MaxAge)
	} else if opts.MaxDays > 0 {
		cutoff = time.Now().AddDate(0, 0, -opts.MaxDays)
	}

	// Codex hits always require a live, eligible rollout, even with --archived.
	liveCodex := make(map[string]*liveRollout)
	codexProjects := make(map[string]bool)
	var excludeFile string
	for s := range codexSessions(searchPath, cutoff, opts.IncludeAutomated) {
		if opts.ExcludeSelf && s.self {
			excludeFile = s.path
			continue
		}
		liveCodex[s.path] = &liveRollout{codexSession: s}
		if opts.ExcludeProject == "" || !strings.Contains(s.project, opts.ExcludeProject) {
			codexProjects[codexPrefix+s.project] = true
		}
	}

	var candidates []scored
	staleModel := false
	archivedSkipped := 0

	// Find the current session file to exclude
	if opts.ExcludeSelf && excludeFile == "" {
		excludeFile = findNewestSessionFile(searchPath, liveCodex)
	}

	// Collect the projects worth opening BEFORE doing any I/O, so the expensive
	// part is a flat list a worker pool can chew through.
	var todo []string
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".gob" {
			continue
		}
		project := e.Name()[:len(e.Name())-4]
		if isCodexIndex(project) {
			if codexProjects[project] {
				todo = append(todo, project)
			}
			continue
		}

		// Filter by project if not searching all
		if !searchAll && !inClaudeProject(project, filepath.Base(searchPath)) {
			continue
		}
		if opts.ExcludeProject != "" && strings.Contains(project, opts.ExcludeProject) {
			continue
		}
		if !opts.IncludeArchived {
			if _, statErr := os.Stat(filepath.Join(projectsBase, project)); statErr != nil {
				archivedSkipped++
				continue
			}
		}
		// A message is written before its file's mtime, so a project whose newest
		// transcript predates the cutoff holds nothing inside the window. Skip it
		// before paying for the gob decode: a default 7-day search read 4.35 GB to
		// use 0.85 GB of it (2026-11-04).
		// Zero means no transcript to judge by (archived, or empty): keep it.
		if !cutoff.IsZero() {
			if n := newestTranscript(filepath.Join(projectsBase, project)); !n.IsZero() && n.Before(cutoff) {
				continue
			}
		}
		todo = append(todo, project)
	}

	// Decoding the gobs is the whole cost of a search: ~1.5GB of them once tool
	// output is indexed, and it was being done on one core. Fan out over all of
	// them — measured 8.4s p50 sequential.
	workers := runtime.NumCPU()
	if workers > len(todo) {
		workers = len(todo)
	}
	if workers < 1 {
		workers = 1
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	jobs := make(chan string, len(todo))
	for _, p := range todo {
		jobs <- p
	}
	close(jobs)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var local []scored
			localStale := false
			for project := range jobs {
				idx := loadIndex(project)
				if len(idx.Entries) == 0 {
					continue
				}
				// Vectors from another model are not comparable.
				// nomic-embed-text and embeddinggemma are BOTH 768-dim, so
				// cosine does not error or return 0 — it returns
				// plausible-looking garbage. That is worse than a hard failure,
				// which is why this stamp is load-bearing rather than a nicety.
				if idx.EmbedModel != indexStamp {
					localStale = true
					continue
				}
				codex := isCodexIndex(project)
				automated := make(map[string]bool)
				for _, entry := range idx.Entries {
					if excludeFile != "" && entry.FilePath == excludeFile {
						continue
					}
					if opts.Role != "both" && entry.Role != opts.Role {
						continue
					}
					if !cutoff.IsZero() && entry.Timestamp != "" {
						t, err := time.Parse("2006-01-02T15:04:05", entry.Timestamp)
						if err == nil && t.Before(cutoff) {
							continue
						}
					}
					if !codex && !opts.IncludeAutomated {
						worker, ok := automated[entry.FilePath]
						if !ok {
							worker = idx.Files[entry.FilePath].Automated || automatedClaude(entry.FilePath)
							automated[entry.FilePath] = worker
						}
						if worker {
							continue
						}
					}
					if sim := cosineSimilarity(queryVec, entry.Vector); sim > simFloor {
						if codex {
							s := liveCodex[entry.FilePath]
							if s == nil || codexPrefix+s.project != project || s.id != entry.SessionID ||
								!s.matchesIndex(idx.Files[entry.FilePath]) {
								continue
							}
						}
						local = append(local, scored{entry: entry, similarity: sim})
					}
				}
			}
			mu.Lock()
			candidates = append(candidates, local...)
			if localStale {
				staleModel = true
			}
			mu.Unlock()
		}()
	}
	wg.Wait()

	if len(candidates) == 0 {
		if archivedSkipped > 0 {
			fmt.Fprintf(os.Stderr, "no live matches — %d archived projects (transcripts deleted) were not searched; add --archived\n", archivedSkipped)
		}
		if staleModel {
			return nil, fmt.Errorf("index was built with a different embedding model — rebuild: claude-grep --index --all")
		}
		return nil, nil
	}
	// Some projects answered and others are still on the old model, i.e. a rebuild
	// is in flight. Say so: partial results otherwise read as "not in my history".
	if staleModel {
		fmt.Fprintln(os.Stderr, "note: index rebuild in progress — searching only the projects already rebuilt")
	}

	// Sort by similarity descending
	// Same reason as searchCore: equal similarities must not be ordered by
	// index-iteration order, or the cap cuts arbitrarily between runs.
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].similarity != candidates[j].similarity {
			return candidates[i].similarity > candidates[j].similarity
		}
		if candidates[i].entry.FilePath != candidates[j].entry.FilePath {
			return candidates[i].entry.FilePath < candidates[j].entry.FilePath
		}
		return candidates[i].entry.MsgIndex < candidates[j].entry.MsgIndex
	})

	// Rank SESSIONS by the aggregate of their best chunks, not by their single
	// best chunk. One lucky outlier chunk from an unrelated session otherwise
	// outranks a session that is relevant throughout — and the reader scans
	// sessions, not chunks. Sum of the top-3 rewards sustained relevance while
	// staying fair to short sessions that only have one or two messages.
	candidates = rankBySessionAggregate(candidates)

	// Limit results
	limit := opts.MaxResults
	if limit <= 0 {
		limit = 10
	}
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}

	// Session ranking keeps hits together. Retain only the last parsed
	// transcript so several chunks share one read, even for large rollouts.
	var matches []Match
	var contextPath string
	var allMsgs []Message
	for _, c := range candidates {
		rollout := liveCodex[c.entry.FilePath]
		var project string
		if rollout != nil {
			project = rollout.project
		} else {
			project = extractProject(c.entry.FilePath)
		}
		msg := Message{
			Role:      c.entry.Role,
			Type:      c.entry.Role,
			Text:      c.entry.Preview,
			Timestamp: c.entry.Timestamp,
			SessionID: c.entry.SessionID,
			Project:   project,
			FilePath:  c.entry.FilePath,
			MsgIndex:  c.entry.MsgIndex,
		}

		m := Match{
			Message:    msg,
			Similarity: c.similarity,
		}

		// Only re-read file if context requested or preview is empty
		if (opts.Before > 0 || opts.After > 0) || c.entry.Preview == "" {
			if contextPath != c.entry.FilePath {
				contextPath = c.entry.FilePath
				if rollout != nil && rollout.messages != nil {
					allMsgs = rollout.messages
				} else {
					allMsgs, _, _ = readSession(contextPath, nil, nil)
				}
			}
			if len(allMsgs) > 0 {
				// Find matching message by index
				if c.entry.MsgIndex < len(allMsgs) {
					m.Message.Text = allMsgs[c.entry.MsgIndex].Text
				}

				// Context before
				if opts.Before > 0 {
					start := c.entry.MsgIndex - opts.Before
					if start < 0 {
						start = 0
					}
					for j := start; j < c.entry.MsgIndex; j++ {
						if j < len(allMsgs) {
							m.ContextBefore = append(m.ContextBefore, allMsgs[j])
						}
					}
				}

				// Context after
				if opts.After > 0 {
					end := c.entry.MsgIndex + opts.After + 1
					if end > len(allMsgs) {
						end = len(allMsgs)
					}
					for j := c.entry.MsgIndex + 1; j < end; j++ {
						m.ContextAfter = append(m.ContextAfter, allMsgs[j])
					}
				}
			}
		}

		matches = append(matches, m)
	}

	return matches, nil
}

// newestTranscript returns the latest mtime of any JSONL under dir, or the zero
// time when there is none, including when dir is gone (an archived project).
func newestTranscript(dir string) time.Time {
	var newest time.Time
	filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".jsonl") {
			return nil
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		return nil
	})
	return newest
}

// rankBySessionAggregate reorders chunks so that sessions appear in order of
// their aggregate relevance, best chunk first within each session. Input must
// already be sorted by similarity descending.
func rankBySessionAggregate(in []scored) []scored {
	const topK = 3
	type grp struct {
		key   string
		score float32
		items []scored
	}
	idx := map[string]int{}
	var groups []grp
	for _, c := range in {
		k := c.entry.FilePath + "\x00" + c.entry.SessionID
		i, ok := idx[k]
		if !ok {
			idx[k] = len(groups)
			groups = append(groups, grp{key: k})
			i = len(groups) - 1
		}
		g := &groups[i]
		if len(g.items) < topK {
			g.score += c.similarity
		}
		g.items = append(g.items, c)
	}
	sort.SliceStable(groups, func(a, b int) bool {
		if groups[a].score != groups[b].score {
			return groups[a].score > groups[b].score
		}
		return groups[a].key < groups[b].key // total order, see searchCore
	})
	// Emit at most topK chunks per session. Without this a few large sessions
	// eat the result cap and push whole sessions past it: measured, regrouping
	// alone moved four targets out of the top 100 entirely, one of them from
	// rank 1. The reader wants many sessions with their best lines, not one
	// session's every line.
	out := make([]scored, 0, len(in))
	for _, g := range groups {
		n := len(g.items)
		if n > topK {
			n = topK
		}
		out = append(out, g.items[:n]...)
	}
	return out
}

func cosineSimilarity(a, b []float32) float32 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}

	var dot, normA, normB float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		normA += float64(a[i]) * float64(a[i])
		normB += float64(b[i]) * float64(b[i])
	}

	denom := math.Sqrt(normA) * math.Sqrt(normB)
	if denom == 0 {
		return 0
	}

	return float32(dot / denom)
}
