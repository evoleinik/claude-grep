package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"iter"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const codexPrefix = "codex" // encodePath always starts with "-"

func isCodexIndex(project string) bool {
	return strings.HasPrefix(project, codexPrefix+"-")
}

func codexRoot() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex-app")
}

func isCodexPath(path string) bool {
	for _, root := range codexRoots(true) {
		if strings.HasPrefix(path, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func codexRoots(automated bool) []string {
	root := codexRoot()
	roots := []string{root}
	if automated {
		home := filepath.Dir(root)
		roots = append(roots, filepath.Join(home, ".codex"), filepath.Join(home, ".codex-sub"))
	}
	return roots
}

type codexSession struct {
	path, project, id string
	info              os.FileInfo
	self, automated   bool
}

// The Claude projects path identifies the requested scope even when there
// is no Claude installation. Never widen arbitrary directory searches.
func codexSessions(searchPath string, cutoff time.Time, automated bool) iter.Seq[codexSession] {
	return func(yield func(codexSession) bool) {
		home, err := os.UserHomeDir()
		base := filepath.Join(home, ".claude", "projects")
		if err != nil || (searchPath != base && filepath.Dir(searchPath) != base) {
			return
		}
		// The SSH host moves archived rollouts to a flat directory. Both
		// locations contain complete transcripts, unlike deleted Claude files.
		for _, root := range codexRoots(automated) {
			for _, pattern := range []string{
				"sessions/????/??/??/rollout-*.jsonl",
				"archived_sessions/rollout-*.jsonl",
			} {
				files, _ := filepath.Glob(filepath.Join(root, pattern))
				for _, path := range files {
					info, err := os.Lstat(path)
					if err != nil || !info.Mode().IsRegular() || info.ModTime().Before(cutoff) {
						continue
					}
					s, _, err := readCodex(path, true)
					if err != nil || s.id == "" || (s.automated && !automated) || (searchPath != base && s.project != filepath.Base(searchPath)) {
						continue
					}
					s.info = info
					if !yield(s) {
						return
					}
				}
			}
		}
	}
}

func hasCodexSessions(searchPath string, automated bool) bool {
	for range codexSessions(searchPath, time.Time{}, automated) {
		return true
	}
	return false
}

// Read only the first line during discovery. During search and indexing,
// stream the rest so concurrent scans don't retain entire 150+ MB files.
func readCodex(path string, headerOnly bool) (codexSession, []Message, error) {
	f, err := os.Open(path)
	if err != nil {
		return codexSession{}, nil, err
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	scan.Buffer(nil, math.MaxInt)
	var header struct {
		Type    string
		Payload struct {
			Originator, ID, Cwd string
			Source              json.RawMessage
			ThreadSource        string  `json:"thread_source"`
			Parent              *string `json:"parent_thread_id"`
		}
	}
	if !scan.Scan() || json.Unmarshal(scan.Bytes(), &header) != nil {
		return codexSession{}, nil, scan.Err()
	}
	p := header.Payload
	var source string
	var child struct{ Subagent *struct{} }
	json.Unmarshal(p.Source, &source)
	json.Unmarshal(p.Source, &child)
	manual := strings.HasPrefix(path, codexRoot()+string(filepath.Separator)) && p.Originator == "Codex Desktop" && source == "vscode" && p.ThreadSource == "user" && p.Parent == nil
	// Earlier CLI jobs on the subscription host used source=vscode.
	worker := child.Subagent != nil || (p.Originator == "codex_exec" && (source == "exec" || source == "vscode")) ||
		(source == "vscode" && p.ThreadSource == "automation")
	if header.Type != "session_meta" || (!manual && !worker) || strings.TrimSpace(p.ID) == "" || !filepath.IsAbs(p.Cwd) {
		return codexSession{}, nil, nil
	}
	s := codexSession{path: path, automated: worker, project: encodePath(p.Cwd), id: p.ID[:min(12, len(p.ID))]}
	s.self = p.ID == os.Getenv("CODEX_THREAD_ID")
	if headerOnly {
		return s, nil, nil
	}

	var messages, legacy []Message
	turn := func(role, text string, ts string, i int) Message {
		return Message{Type: role, Role: role, Text: text, Timestamp: ts[:min(19, len(ts))], SessionID: s.id, Project: s.project, FilePath: path, MsgIndex: i}
	}
	for scan.Scan() {
		line := scan.Bytes()
		if !bytes.Contains(line, []byte(`"event_msg"`)) {
			continue
		}
		var event struct {
			Timestamp, Type string
			Payload         struct {
				Type, Message string
				Item          struct {
					Type    string
					Content []struct{ Type, Text string }
				}
			}
		}
		if json.Unmarshal(line, &event) != nil || event.Type != "event_msg" || event.Timestamp == "" {
			continue
		}
		// Older workers recorded the visible turns directly. Prefer completed
		// items when both encodings exist, so a turn is never indexed twice.
		if event.Payload.Type != "item_completed" {
			kind := event.Payload.Type
			if worker && (kind == "agent_message" || kind == "user_message") {
				role := "assistant"
				if kind == "user_message" {
					role = "user"
				}
				if text := strings.TrimSpace(event.Payload.Message); text != "" {
					legacy = append(legacy, turn(role, text, event.Timestamp, len(legacy)))
				}
			}
			continue
		}
		item := event.Payload.Item
		var role string
		switch item.Type {
		case "UserMessage":
			role = "user"
		case "AgentMessage":
			role = "assistant"
		default:
			continue
		}
		var parts []string
		for _, part := range item.Content {
			if (part.Type == "text" || part.Type == "Text") && part.Text != "" {
				parts = append(parts, part.Text)
			}
		}
		if text := strings.TrimSpace(strings.Join(parts, " ")); text != "" {
			messages = append(messages, turn(role, text, event.Timestamp, len(messages)))
		}
	}
	if len(messages) == 0 {
		messages = legacy
	}
	return s, messages, scan.Err()
}
