package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The remote app server records every turn twice and gives child runs the
// same originator. Only completed UI messages from user threads count.
func (sb *sandbox) rollout(cwd, id, fields, body string) string {
	sb.t.Helper()
	dir := filepath.Join(sb.home, ".codex-app", "sessions", "2026", "12", "15")
	path := filepath.Join(dir, "rollout-2026-12-15T19-25-55-"+id+".jsonl")
	head := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q,"originator":"Codex Desktop",%s,"base_instructions":%q}}`, id, cwd, fields, strings.Repeat("x", 70000))
	sb.writeFile(path, head+"\n"+body)
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		sb.t.Fatal(err)
	}
	return path
}

const desktopUser = `"source":"vscode","thread_source":"user"`

func codexTurn(kind, text string) string {
	block := "Text"
	if kind == "UserMessage" {
		block = "text"
	}
	return fmt.Sprintf(`{"timestamp":"%s.123Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":%q,"content":[{"type":%q,"text":%q}]}}}`+"\n", recentTS(), kind, block, text)
}

func TestE2ECodexRemote(t *testing.T) {
	sb := newSandbox(t)
	body := `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"oranges signal"}]}}` + "\n" +
		codexTurn("UserMessage", "oranges signal") +
		codexTurn("Reasoning", "hidden signal") +
		codexTurn("CommandExecution", "hidden signal") +
		codexTurn("AgentMessage", "orchard signal") +
		codexTurn("AgentMessage", "citrus signal")
	id := "aaaaaaaa-bbbb-7ccc-8ddd-eeeeeeeeeeee"
	path := sb.rollout(sb.cwd, id, desktopUser, body)
	for i, fields := range []string{
		`"source":"exec","thread_source":"user"`,
		`"source":{"subagent":{"thread_spawn":{}}},"thread_source":"subagent"`,
		`"source":"vscode","thread_source":"automation"`,
		desktopUser + `,"parent_thread_id":"parent"`,
	} {
		sb.rollout(sb.cwd, fmt.Sprintf("child-%d", i), fields, codexTurn("UserMessage", "hidden signal"))
	}
	// No Claude project or Ollama yet. A literal must work immediately.
	r := sb.run("--json", "-p", "-A", "2", "signal").want(t, 0, "orchard signal", "citrus signal").lacks(t, "hidden")
	var hits []JSONMatch
	if err := json.Unmarshal([]byte(r.stdout), &hits); err != nil || len(hits) != 1 ||
		hits[0].Session != id[:12] || hits[0].Project != sb.project() || hits[0].Role != "user" || len(hits[0].ContextAfter) != 2 {
		t.Fatalf("unexpected user matches %s (%v)", r.stdout, err)
	}
	sb.run("-r", "signal").want(t, 0, "orchard signal", "citrus signal").lacks(t, "oranges", "hidden")
	sb.fakeOllama()
	sb.run("--index").want(t, 0, "1 files indexed")
	sb.run("--index", "--status").want(t, 0, "files:    1", "vectors:  3")
	sb.run("-s", "-p", "-A", "1", "oranges signal").want(t, 0, id[:12], "orchard signal").lacks(t, "hidden")
	sb.run("--index").want(t, 0, "0 files indexed, 1 skipped")

	// One new chat and one new reply between scheduled passes.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString(codexTurn("AgentMessage", "marzipan")); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-30 * time.Minute)
	if err = os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	sb.rollout(sb.cwd, "bbbbbbbb-9876-7ccc-8ddd-eeeeeeeeeeee", desktopUser, codexTurn("UserMessage", "elderberry"))
	sb.run("--index").want(t, 0, "1 new of 4 messages", "2 files indexed")
	sb.run("--index", "--status").want(t, 0, "files:    2", "vectors:  5")
	sb.run("-s", "-r", "marzipan").want(t, 0, id[:12])
	sb.run("-s", "-p", "elderberry").want(t, 0, "bbbbbbbb-987")
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	sb.run("-s", "--archived", "marzipan").want(t, 1).lacks(t, id[:12])
}

func TestE2ECodexMixedProjects(t *testing.T) {
	sb := newSandbox(t)
	sb.seed()
	sb.fakeOllama()
	const token = "crystalline"
	sb.rollout(sb.cwd, "cccccccc-abcd", desktopUser, codexTurn("UserMessage", token))
	sb.rollout(sb.cwd+"-other", "cccccccc-efgh", desktopUser, codexTurn("UserMessage", token))
	sb.session(sb.project()+"-private", "private-chat", you(token))
	sb.session(sb.project()+"--claude-worktrees-branch", "worktree", you(token))
	sb.run("--index").want(t, 0, "11 files indexed")
	sb.run("-s", "-H", "1", token).want(t, 1).lacks(t, "private-chat", "worktree")
	for _, mode := range [][]string{nil, {"-s"}} {
		sb.run(append(mode, token)...).want(t, 0, "cccccccc-abc", "worktree").lacks(t, "cccccccc-efg", "private-chat")
		sb.run(append(mode, "-a", token)...).want(t, 0, "cccccccc-abc", "cccccccc-efg", "private-chat")
		sb.run(append(mode, "deploy")...).want(t, 0, "sess-deploy")
	}
}

// Archiving a chat on the SSH host moves its complete rollout out of the
// dated tree. It is still a real conversation with its original id.
func TestE2ECodexArchived(t *testing.T) {
	sb := newSandbox(t)
	sb.fakeOllama()
	file := sb.rollout(sb.cwd, "cccccccc-2345", desktopUser, codexTurn("UserMessage", "hazelnut"))
	dir := filepath.Join(sb.home, ".codex-app", "archived_sessions")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(file, filepath.Join(dir, filepath.Base(file))); err != nil {
		t.Fatal(err)
	}
	sb.run("-p", "hazelnut").want(t, 0, "cccccccc-234")
	sb.run("--index").want(t, 0, "1 files indexed")
	sb.run("-s", "hazelnut").want(t, 0, "cccccccc-234")
}

func TestE2ECodexLiveAppend(t *testing.T) {
	sb := newSandbox(t)
	sb.fakeOllama()
	own := "cccccccc-2345"
	t.Setenv("CODEX_THREAD_ID", own)
	mine := sb.rollout(sb.cwd, own, desktopUser, codexTurn("UserMessage", "nectarine"))
	other := sb.rollout(sb.cwd, "cccccccc-4567", desktopUser, codexTurn("UserMessage", "nectarine"))
	sb.run("--index").want(t, 0, "2 files indexed")
	// Another conversation is active too. Its last indexed turn must remain
	// searchable as new turns arrive before the next scheduled pass.
	file, err := os.OpenFile(other, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.WriteString(codexTurn("AgentMessage", "nectarine update")); err != nil {
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-15 * time.Second)
	if err = os.Chtimes(mine, now, now); err != nil {
		t.Fatal(err)
	}
	sb.run("-p", "nectarine").want(t, 0, "cccccccc-456").lacks(t, "cccccccc-234")
	sb.run("-s", "nectarine").want(t, 0, "cccccccc-456").lacks(t, "cccccccc-234")
	sb.run("-r", "^[[:alnum:]]+ update").want(t, 0, "nectarine update")
}

func TestE2EIncludeAutomated(t *testing.T) {
	sb := newSandbox(t)
	sb.fakeOllama()
	sb.session(sb.project(), "human", you("almond manual"))
	for _, kind := range []string{"sdk-py", "sdk-cli"} {
		path := sb.session(sb.project(), kind)
		sb.writeFile(path, "{\"type\":\"queue-operation\"}\n{\"entrypoint\":\""+kind+"\"}\n")
		sb.appendTurns(path, time.Now().Add(-time.Hour), you("almond bot"))
	}
	sb.session(filepath.Join(sb.project(), "human", "subagents"), "agent-review", ai("almond nested"))
	sb.rollout(sb.cwd, "remote-user", desktopUser, codexTurn("UserMessage", "almond manual"))
	sb.rollout(sb.cwd, "remote-child", `"source":{"subagent":{"thread_spawn":{}}},"thread_source":"subagent"`, codexTurn("AgentMessage", "almond child"))
	for _, dir := range []string{".codex", ".codex-sub", ".codex-curate"} {
		p := filepath.Join(sb.home, dir, "sessions", "2026", "12", "15", "rollout-job.jsonl")
		data := fmt.Sprintf(`{"type":"session_meta","payload":{"originator":"codex_exec","source":"exec","id":"job%s","cwd":%q}}
{"timestamp":"%s","type":"event_msg","payload":{"type":"agent_message","message":"almond worker"}}
{"timestamp":"%s","type":"event_msg","payload":{"type":"agent_reasoning","message":"almond secret"}}
`, dir, sb.cwd, recentTS(), recentTS())
		sb.writeFile(p, data)
		past := time.Now().Add(-time.Hour)
		if err := os.Chtimes(p, past, past); err != nil {
			t.Fatal(err)
		}
	}
	sb.run("--index", "--include-automated").want(t, 0, "8 files indexed")
	for _, mode := range [][]string{nil, {"-s"}} {
		sb.run(append(mode, "-a", "--json", "almond")...).want(t, 0, "human", "remote-user").lacks(t, "job.", "remote-child", "agent-review", "sdk-")
		sb.run(append(mode, "-a", "almond", "--include-automated", "--json")...).want(t, 0, "human", "remote-user", "remote-child", "job.codex", "job.codex-su", "agent-review", "sdk-py", "sdk-cli").lacks(t, "job.codex-cu", "secret")
	}
}
