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
	return strings.HasPrefix(path, codexRoot()+string(filepath.Separator))
}

type codexSession struct {
	path, project, id string
	info              os.FileInfo
	self              bool
}

// The Claude projects path identifies the requested scope even when there
// is no Claude installation. Never widen arbitrary directory searches.
func codexSessions(searchPath string, cutoff time.Time) iter.Seq[codexSession] {
	return func(yield func(codexSession) bool) {
		home, err := os.UserHomeDir()
		base := filepath.Join(home, ".claude", "projects")
		if err != nil || (searchPath != base && filepath.Dir(searchPath) != base) {
			return
		}
		// The SSH host moves archived rollouts to a flat directory. Both
		// locations contain complete transcripts, unlike deleted Claude files.
		for _, pattern := range []string{
			"sessions/????/??/??/rollout-*.jsonl",
			"archived_sessions/rollout-*.jsonl",
		} {
			files, _ := filepath.Glob(filepath.Join(codexRoot(), pattern))
			for _, path := range files {
				info, err := os.Lstat(path)
				if err != nil || !info.Mode().IsRegular() || info.ModTime().Before(cutoff) {
					continue
				}
				s, _, err := readCodex(path, true)
				if err != nil || s.id == "" || (searchPath != base && s.project != filepath.Base(searchPath)) {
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

func hasCodexSessions(searchPath string) bool {
	for range codexSessions(searchPath, time.Time{}) {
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
			Originator, Source, ID, Cwd string
			ThreadSource                string  `json:"thread_source"`
			Parent                      *string `json:"parent_thread_id"`
		}
	}
	if !scan.Scan() || json.Unmarshal(scan.Bytes(), &header) != nil {
		return codexSession{}, nil, scan.Err()
	}
	p := header.Payload
	if header.Type != "session_meta" || p.Originator != "Codex Desktop" || p.Source != "vscode" ||
		p.ThreadSource != "user" || p.Parent != nil || strings.TrimSpace(p.ID) == "" || !filepath.IsAbs(p.Cwd) {
		return codexSession{}, nil, nil
	}
	s := codexSession{path: path, project: encodePath(p.Cwd), id: p.ID[:min(12, len(p.ID))]}
	s.self = p.ID == os.Getenv("CODEX_THREAD_ID")
	if headerOnly {
		return s, nil, nil
	}

	var messages []Message
	for scan.Scan() {
		line := scan.Bytes()
		if !bytes.Contains(line, []byte(`"item_completed"`)) ||
			(!bytes.Contains(line, []byte(`"UserMessage"`)) && !bytes.Contains(line, []byte(`"AgentMessage"`))) {
			continue
		}
		var event struct {
			Timestamp, Type string
			Payload         struct {
				Type string
				Item struct {
					Type    string
					Content []struct{ Type, Text string }
				}
			}
		}
		if json.Unmarshal(line, &event) != nil || event.Type != "event_msg" || event.Payload.Type != "item_completed" || event.Timestamp == "" {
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
			messages = append(messages, Message{
				Type: role, Role: role, Text: text, Timestamp: event.Timestamp[:min(19, len(event.Timestamp))],
				SessionID: s.id, Project: s.project, FilePath: path, MsgIndex: len(messages),
			})
		}
	}
	return s, messages, scan.Err()
}
