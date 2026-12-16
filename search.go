package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// SearchStats tracks pre-filter and regex search behavior for diagnostics.
type SearchStats struct {
	FilesTotal       int
	PrefilterSkipped int
	RegexSearched    int
	TotalMatches     int // matches found before MaxResults truncation
}

// Message represents a parsed chat message from a JSONL session file.
type Message struct {
	Role      string
	Type      string // "user" or "assistant"
	Text      string
	Timestamp string
	SessionID string
	Project   string
	FilePath  string
	MsgIndex  int
}

// Match represents a search result with optional context.
type Match struct {
	Message       Message
	ContextBefore []Message
	ContextAfter  []Message
	Similarity    float32 // only for semantic search
}

// SearchOpts holds search parameters.
type SearchOpts struct {
	Role        string // "both", "user", "assistant"
	MaxResults  int
	MaxDays     int
	MaxAge      time.Duration // if non-zero, overrides MaxDays
	Before      int
	After       int
	ListOnly    bool
	ExcludeSelf bool // exclude the current (most recent) session
	// IncludeArchived pulls in projects whose transcripts Claude Code has
	// deleted. They are OFF by default and that is not a preference: their
	// vectors come from 200-char previews while live vectors come from up to
	// 2048 chars, so a short query scores them higher. Measured 2026-09-08,
	// mixing them made 100% of every top-100 archived and dropped the labeled
	// bench from 0.43 MRR to 0.00. Search them deliberately with --archived.
	IncludeArchived  bool
	IncludeAutomated bool
	// ExcludeProject drops any project whose name contains this substring.
	// Needed because indexing tool output makes a session that RAN a query
	// contain that query verbatim, so the session doing the measuring pollutes
	// the index it measures. ExcludeSelf cannot cover this: it picks the newest
	// file across all projects, which during a multi-minute run is usually some
	// other active session.
	ExcludeProject string
}

// regexSearch finds matches across session files using regex.
func regexSearch(pattern, searchPath string, opts SearchOpts) ([]Match, SearchStats, error) {
	re, err := regexp.Compile("(?i)" + pattern)
	if err != nil {
		return nil, SearchStats{}, err
	}
	return searchCore(re, extractPrefilterLiterals(pattern), nil, searchPath, opts)
}

// searchCore walks session files and collects matches. Exactly one of prefilter
// (OR-of-literals, for regex) or gate (AND-of-tokens, for tokenized recovery)
// selects which files to scan; the other must be nil.
func searchCore(re *regexp.Regexp, prefilter [][]byte, gate [][]byte, searchPath string, opts SearchOpts) ([]Match, SearchStats, error) {
	age := opts.MaxAge
	if age <= 0 {
		age = time.Duration(opts.MaxDays) * 24 * time.Hour
	}
	files, err := sessionFiles(searchPath, age, opts.ExcludeSelf, opts.IncludeAutomated)
	if err != nil {
		return nil, SearchStats{}, err
	}
	if opts.ExcludeProject != "" {
		kept := files[:0]
		for _, f := range files {
			if !strings.Contains(extractProject(f), opts.ExcludeProject) {
				kept = append(kept, f)
			}
		}
		files = kept
	}

	type fileResult struct{ matches []Match }
	results := make(chan fileResult, len(files))
	var wg sync.WaitGroup
	// Was a hardcoded 8. Indexing tool output made each file's parsed text much
	// larger, so this walk went from cheap to a third of a query's latency.
	fanout := runtime.NumCPU()
	if fanout < 4 {
		fanout = 4
	}
	sem := make(chan struct{}, fanout)
	var pfSkipped int32

	for _, f := range files {
		wg.Add(1)
		go func(fp string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			matches, skipped := searchFileTracked(fp, re, prefilter, gate, opts)
			if skipped {
				atomic.AddInt32(&pfSkipped, 1)
			}
			if len(matches) > 0 {
				results <- fileResult{matches: matches}
			}
		}(f)
	}
	go func() { wg.Wait(); close(results) }()

	var allMatches []Match
	for r := range results {
		allMatches = append(allMatches, r.matches...)
	}
	// Timestamps are second-precision and ties are common inside one session, so
	// timestamp alone is not a total order. Files are searched concurrently, so
	// without a tiebreak the winners of a tie came down to goroutine completion
	// order: five identical searches returned five different result sets, and
	// near the cap that silently drops real matches. FilePath+MsgIndex makes the
	// order total and reproducible.
	sort.Slice(allMatches, func(i, j int) bool {
		a, b := allMatches[i].Message, allMatches[j].Message
		if a.Timestamp != b.Timestamp {
			return a.Timestamp > b.Timestamp
		}
		if a.FilePath != b.FilePath {
			return a.FilePath < b.FilePath
		}
		return a.MsgIndex < b.MsgIndex
	})

	total := len(allMatches)
	if len(allMatches) > opts.MaxResults {
		allMatches = allMatches[:opts.MaxResults]
	}

	stats := SearchStats{
		FilesTotal:       len(files),
		PrefilterSkipped: int(pfSkipped),
		RegexSearched:    len(files) - int(pfSkipped),
		TotalMatches:     total,
	}
	return allMatches, stats, nil
}

// findSessionFiles finds JSONL files modified within the given time range.
func findSessionFiles(searchPath string, maxDays int, automated bool) ([]string, error) {
	return sessionFiles(searchPath, time.Duration(maxDays)*24*time.Hour, false, automated)
}

// A queue record can precede the entry point. Inspect top-level metadata
// only, since transcripts often quote other sessions in message text.
func automatedClaude(path string) bool {
	if filepath.Base(filepath.Dir(path)) == "subagents" || strings.HasPrefix(filepath.Base(path), "agent-") {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	scan := bufio.NewReader(f)
	for {
		line, err := scan.ReadBytes('\n')
		if bytes.Contains(line, []byte(`"entrypoint"`)) {
			var rec struct{ Entrypoint string }
			if json.Unmarshal(line, &rec) == nil && rec.Entrypoint != "" {
				return rec.Entrypoint == "sdk-py" || rec.Entrypoint == "sdk-cli"
			}
		}
		if err != nil {
			return false
		}
	}
}

func sessionFiles(searchPath string, maxAge time.Duration, excludeSelf, automated bool) ([]string, error) {
	cutoff := time.Now().Add(-maxAge)
	files, err := claudeFiles(searchPath, cutoff)
	// A project with enough Codex chats no longer auto-widens to all
	// projects. Keep its Claude worktrees in scope in both search modes.
	home, _ := os.UserHomeDir()
	if base := filepath.Dir(searchPath); base == filepath.Join(home, ".claude", "projects") {
		entries, _ := os.ReadDir(base)
		name := filepath.Base(searchPath)
		for _, e := range entries {
			if e.IsDir() && e.Name() != name && inClaudeProject(e.Name(), name) {
				more, _ := claudeFiles(filepath.Join(base, e.Name()), cutoff)
				files = append(files, more...)
			}
		}
	}
	if !automated {
		kept := files[:0]
		for _, path := range files {
			if !automatedClaude(path) {
				kept = append(kept, path)
			}
		}
		files = kept
	}
	foundSelf := false
	for s := range codexSessions(searchPath, cutoff, automated) {
		if excludeSelf && s.self {
			foundSelf = true
			continue
		}
		files = append(files, s.path)
	}
	// Prefer the full thread ID when available. A different session may
	// be writing at the same time.
	if excludeSelf && !foundSelf {
		files = excludeNewestFile(files)
	}
	return files, err
}

func inClaudeProject(project, scope string) bool {
	return project == scope || strings.HasPrefix(project, scope+"--claude-worktrees-")
}

func claudeFiles(searchPath string, cutoff time.Time) ([]string, error) {
	var files []string

	err := filepath.Walk(searchPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // skip errors
		}
		if info.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".jsonl") {
			return nil
		}
		if info.ModTime().Before(cutoff) {
			return nil
		}
		files = append(files, path)
		return nil
	})

	return files, err
}

// readSession applies optional file-level filters. Codex rollouts mostly
// contain tool traffic, which must not satisfy the AND gate or be copied
// into the lowercased search buffer.
func readSession(path string, prefilter, gate [][]byte) (messages []Message, skipped bool, err error) {
	var data []byte
	codex := isCodexPath(path)
	if codex {
		_, messages, err = readCodex(path, false)
		// The messages are already parsed. Match the regex directly.
		if err != nil || gate == nil {
			return messages, false, err
		}
		for _, msg := range messages {
			data = append(data, msg.Text...)
			data = append(data, '\n')
		}
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, false, err
	}

	// File selection: AND-gate (tokenized) takes precedence over OR-prefilter (regex).
	if gate != nil {
		if !containsAllTokens(data, gate) {
			return nil, true, nil
		}
	} else if !prefilterMatch(data, prefilter) {
		return nil, true, nil
	}

	if !codex {
		messages = parseJSONL(path, data)
	}
	return messages, false, nil
}

// searchFileTracked searches a single JSONL file and reports whether the prefilter skipped it.
func searchFileTracked(filepath string, re *regexp.Regexp, prefilter [][]byte, gate [][]byte, opts SearchOpts) (matches []Match, prefilterSkipped bool) {
	messages, skipped, err := readSession(filepath, prefilter, gate)
	if err != nil || len(messages) == 0 {
		return nil, skipped
	}

	for i, msg := range messages {
		if opts.Role != "both" && msg.Type != opts.Role {
			continue
		}
		if !re.MatchString(msg.Text) {
			continue
		}

		m := Match{Message: msg}

		// Context before
		if opts.Before > 0 {
			start := i - opts.Before
			if start < 0 {
				start = 0
			}
			for j := start; j < i; j++ {
				m.ContextBefore = append(m.ContextBefore, messages[j])
			}
		}

		// Context after
		if opts.After > 0 {
			end := i + opts.After + 1
			if end > len(messages) {
				end = len(messages)
			}
			for j := i + 1; j < end; j++ {
				m.ContextAfter = append(m.ContextAfter, messages[j])
			}
		}

		matches = append(matches, m)
	}

	return matches, false
}

// parseJSONL parses a JSONL file into messages.
func parseJSONL(fpath string, data []byte) []Message {
	sessionID := extractSessionID(fpath)
	project := extractProject(fpath)

	var messages []Message
	idx := 0

	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(line) == 0 {
			continue
		}

		var raw map[string]json.RawMessage
		if err := json.Unmarshal(line, &raw); err != nil {
			continue
		}

		// Get type field
		var msgType string
		if t, ok := raw["type"]; ok {
			json.Unmarshal(t, &msgType)
		}
		if msgType != "user" && msgType != "assistant" {
			continue
		}

		// Get timestamp
		var timestamp string
		if ts, ok := raw["timestamp"]; ok {
			json.Unmarshal(ts, &timestamp)
			if len(timestamp) > 19 {
				timestamp = timestamp[:19]
			}
		}

		// Get message content
		text := extractText(raw)
		if text == "" {
			continue
		}

		msg := Message{
			Role:      msgType,
			Type:      msgType,
			Text:      text,
			Timestamp: timestamp,
			SessionID: sessionID,
			Project:   project,
			FilePath:  fpath,
			MsgIndex:  idx,
		}

		// Deduplicate: same timestamp+role → keep latest
		if len(messages) > 0 {
			prev := &messages[len(messages)-1]
			if prev.Timestamp == timestamp && prev.Role == msgType {
				*prev = msg
				continue
			}
		}

		messages = append(messages, msg)
		idx++
	}

	// Fix MsgIndex after dedup
	for i := range messages {
		messages[i].MsgIndex = i
	}

	return messages
}

// extractText pulls text content from the message field.
func extractText(raw map[string]json.RawMessage) string {
	// Try message.content first
	var msgObj map[string]json.RawMessage
	if m, ok := raw["message"]; ok {
		if err := json.Unmarshal(m, &msgObj); err != nil {
			// Try data.message
			if d, ok := raw["data"]; ok {
				var dataObj map[string]json.RawMessage
				if err := json.Unmarshal(d, &dataObj); err == nil {
					if dm, ok := dataObj["message"]; ok {
						json.Unmarshal(dm, &msgObj)
					}
				}
			}
		}
	}

	if msgObj == nil {
		return ""
	}

	contentRaw, ok := msgObj["content"]
	if !ok {
		return ""
	}

	// Try as string
	var strContent string
	if err := json.Unmarshal(contentRaw, &strContent); err == nil {
		return strings.TrimSpace(strContent)
	}

	// Try as array of content blocks
	var blocks []map[string]json.RawMessage
	if err := json.Unmarshal(contentRaw, &blocks); err == nil {
		var texts []string
		for _, block := range blocks {
			var blockType string
			if t, ok := block["type"]; ok {
				json.Unmarshal(t, &blockType)
			}
			switch blockType {
			case "text":
				var text string
				if t, ok := block["text"]; ok {
					json.Unmarshal(t, &text)
				}
				if text != "" {
					texts = append(texts, text)
				}
			case "tool_use", "tool_result":
				// Tool output IS indexed, decided on measurement 2026-09-08.
				// It is 13x the text by volume and looks like noise (ls output,
				// file listings), and the first instinct was to exclude it. The
				// 17-query corpus disagreed: hit@1 11 -> 13, MRR 0.709 -> 0.808,
				// and the two worst cases (decisionPack 21 -> 9, admin-merge
				// 19 -> 8) were exactly the ones whose topic lives mostly here.
				// The feared crowd-out does not happen because 512-char chunks
				// and session-aggregate ranking already absorb the imbalance.
				key := "content"
				if blockType == "tool_use" {
					key = "input"
				}
				raw, ok := block[key]
				if !ok {
					continue
				}
				if text := flattenToolPayload(raw); text != "" {
					texts = append(texts, text)
				}
			}
		}
		return strings.TrimSpace(strings.Join(texts, " "))
	}

	return ""
}

// flattenToolPayload renders a tool_use input or tool_result content as plain
// text. Both are free-form: a string, an array of blocks, or an object. The
// aim is readable words for the embedder, not faithful JSON.
func flattenToolPayload(raw json.RawMessage) string {
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return strings.TrimSpace(str)
	}
	var blocks []map[string]json.RawMessage
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			var t string
			if v, ok := b["text"]; ok && json.Unmarshal(v, &t) == nil && t != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) > 0 {
			return strings.TrimSpace(strings.Join(parts, " "))
		}
	}
	// Objects (a tool's input) keep their values; the JSON punctuation around
	// them carries no meaning for an embedding.
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) == nil {
		var parts []string
		for _, v := range obj {
			var sv string
			if json.Unmarshal(v, &sv) == nil {
				parts = append(parts, sv)
			} else {
				parts = append(parts, string(v))
			}
		}
		sort.Strings(parts) // map order is random; keep the index reproducible
		return strings.TrimSpace(strings.Join(parts, " "))
	}
	return strings.TrimSpace(string(raw))
}

func extractSessionID(fpath string) string {
	base := filepath.Base(fpath)
	ext := filepath.Ext(base)
	id := strings.TrimSuffix(base, ext)
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func extractProject(fpath string) string {
	if isCodexPath(fpath) {
		s, _, _ := readCodex(fpath, true)
		return s.project
	}
	return filepath.Base(filepath.Dir(fpath))
}

// extractPrefilterLiterals extracts literal byte strings from a regex pattern
// for fast file-level pre-filtering with bytes.Contains. For alternation
// patterns like (a|b|c), returns each branch's longest literal. Returns nil
// if no useful literals can be extracted (pre-filter is skipped).
func extractPrefilterLiterals(pattern string) [][]byte {
	p := stripOuterGroup(pattern)
	parts := splitTopLevelPipe(p)

	var literals [][]byte
	for _, part := range parts {
		lit := longestLiteral(strings.Trim(part, "()"))
		if lit == "" {
			return nil // can't pre-filter this branch
		}
		literals = append(literals, []byte(strings.ToLower(lit)))
	}
	if len(literals) == 0 {
		return nil
	}
	return literals
}

// stripOuterGroup removes a single matching outer group from a pattern.
// (a|b) → a|b, (?:a|b) → a|b, (?i:a|b) → a|b
func stripOuterGroup(s string) string {
	if len(s) < 2 || s[0] != '(' || s[len(s)-1] != ')' {
		return s
	}
	depth := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '(' {
			depth++
		} else if s[i] == ')' {
			depth--
		}
		if depth == 0 && i < len(s)-1 {
			return s // outer parens don't match each other
		}
	}
	inner := s[1 : len(s)-1]
	for _, prefix := range []string{"?:", "?i:", "?i"} {
		if strings.HasPrefix(inner, prefix) {
			return inner[len(prefix):]
		}
	}
	return inner
}

// splitTopLevelPipe splits a pattern on | that aren't inside parentheses.
func splitTopLevelPipe(s string) []string {
	var parts []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case '|':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

// longestLiteral finds the longest contiguous non-metacharacter substring.
func longestLiteral(s string) string {
	best := ""
	var current strings.Builder

	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && i+1 < len(s) {
			current.WriteByte(s[i+1])
			i++
			continue
		}
		if isRegexMeta(c) {
			if current.Len() > len(best) {
				best = current.String()
			}
			current.Reset()
			continue
		}
		current.WriteByte(c)
	}
	if current.Len() > len(best) {
		best = current.String()
	}
	return best
}

func isRegexMeta(c byte) bool {
	return c == '.' || c == '+' || c == '*' || c == '?' ||
		c == '^' || c == '$' || c == '{' || c == '}' ||
		c == '[' || c == ']' || c == '(' || c == ')' ||
		c == '|' || c == '\\'
}

// findNewestSessionFile returns the path of the most recently modified .jsonl
// file under searchPath, if modified within the last 60 seconds.
func findNewestSessionFile(searchPath string, codex map[string]*liveRollout) string {
	var newest string
	var newestMod time.Time

	filepath.Walk(searchPath, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".jsonl") {
			return nil
		}
		if info.ModTime().After(newestMod) {
			newestMod = info.ModTime()
			newest = path
		}
		return nil
	})

	for _, s := range codex {
		if s.info.ModTime().After(newestMod) {
			newestMod = s.info.ModTime()
			newest = s.path
		}
	}
	if time.Since(newestMod) > 60*time.Second {
		return ""
	}
	return newest
}

// excludeNewestFile removes the most recently modified file from the list.
// Used to skip the current session's file (which is being written to right now).
func excludeNewestFile(files []string) []string {
	if len(files) <= 1 {
		return files
	}

	newestIdx := 0
	var newestMod time.Time
	for i, f := range files {
		info, err := os.Stat(f)
		if err != nil {
			continue
		}
		if info.ModTime().After(newestMod) {
			newestMod = info.ModTime()
			newestIdx = i
		}
	}

	// Only exclude if modified within the last 60 seconds (likely current session)
	if time.Since(newestMod) > 60*time.Second {
		return files
	}

	return append(files[:newestIdx], files[newestIdx+1:]...)
}

// prefilterMatch checks if file data contains any of the prefilter literals.
// Returns true if prefilter is nil/empty (disabled) or any literal matches.
func prefilterMatch(data []byte, literals [][]byte) bool {
	if len(literals) == 0 {
		return true
	}
	lower := bytes.ToLower(data)
	for _, lit := range literals {
		if bytes.Contains(lower, lit) {
			return true
		}
	}
	return false
}
