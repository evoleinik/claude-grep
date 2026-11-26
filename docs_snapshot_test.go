package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The docs lanes must read what origin/main holds, not a stale main checkout.
// On 2026-11-26 airshelf's main checkout was 705 commits behind, so a doc merged
// that week was unsearchable. Pins: a doc added upstream is found, a doc deleted
// upstream is gone, and an unchanged file keeps its mtime (so it is not re-embedded).
func TestDiscoverDocsReadsOriginMain(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_GREP_DOCS", "")

	up := t.TempDir()
	runGit(t, up, "init", "-q", "-b", "main")
	runGit(t, up, "config", "user.email", "test@test")
	runGit(t, up, "config", "user.name", "test")
	runGit(t, up, "config", "commit.gpgsign", "false")
	writeTestFile(t, filepath.Join(up, "learnings", "a.md"), "# A\nalpha\n")
	writeTestFile(t, filepath.Join(up, "docs", "plans", "old.md"), "# Old\nold plan\n")
	runGit(t, up, "add", ".")
	runGit(t, up, "commit", "-q", "-m", "one")

	clone := filepath.Join(t.TempDir(), "clone")
	runGit(t, up, "clone", "-q", up, clone)

	root, dirs, ok := discoverDocsDir(clone)
	if !ok {
		t.Fatal("discoverDocsDir failed")
	}
	if resolveSymlinks(root) == resolveSymlinks(clone) {
		t.Fatalf("root is the working tree %q, want the origin/main snapshot", root)
	}
	if !hasDir(dirs, filepath.Join(root, "docs", "plans")) {
		t.Fatalf("docs/plans missing from %v", dirs)
	}
	learned := filepath.Join(root, "learnings", "a.md")
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	os.Chtimes(learned, past, past)

	// Upstream moves on; the clone fetches but its working tree stays stale.
	writeTestFile(t, filepath.Join(up, "docs", "plans", "new.md"), "# New\nnew plan\n")
	runGit(t, up, "rm", "-q", "docs/plans/old.md")
	runGit(t, up, "add", ".")
	runGit(t, up, "commit", "-q", "-m", "two")
	runGit(t, clone, "fetch", "-q", "origin")

	root, _, _ = discoverDocsDir(clone)
	if _, err := os.Stat(filepath.Join(root, "docs", "plans", "new.md")); err != nil {
		t.Errorf("doc added on origin/main not in snapshot: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "docs", "plans", "old.md")); err == nil {
		t.Error("doc deleted on origin/main still in snapshot")
	}
	if _, err := os.Stat(filepath.Join(clone, "docs", "plans", "new.md")); err == nil {
		t.Fatal("test setup: working tree should not have new.md")
	}
	if info, err := os.Stat(learned); err != nil || !info.ModTime().Equal(past) {
		t.Errorf("unchanged file was rewritten (mtime %v, want %v)", info.ModTime(), past)
	}

	// Staleness reads the working tree, which still has the old plan.
	wtRoot, _, _ := discoverDocsWorkTree(clone)
	if resolveSymlinks(wtRoot) != resolveSymlinks(clone) {
		t.Errorf("discoverDocsWorkTree root = %q, want %q", wtRoot, clone)
	}
}

// No remote ref: fall back to the working tree, as before.
func TestDiscoverDocsNoRemoteUsesWorkTree(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repo := t.TempDir()
	mustInitGitRepo(t, repo)
	os.MkdirAll(filepath.Join(repo, "learnings"), 0o755)
	root, _, ok := discoverDocsDir(repo)
	if !ok || resolveSymlinks(root) != resolveSymlinks(repo) {
		t.Fatalf("ok=%v root=%q, want working tree %q", ok, root, repo)
	}
}

func writeTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func hasDir(dirs []string, want string) bool {
	for _, d := range dirs {
		if d == want {
			return true
		}
	}
	return false
}

// The tree comes from a remote, so no path in it may write or delete outside
// the snapshot root or forge a manifest line.
func TestSafeRel(t *testing.T) {
	for _, rel := range []string{"docs/plans/a.md", "README.md", "a/b/CLAUDE.md"} {
		if !safeRel(rel) {
			t.Errorf("safeRel(%q) = false, want true", rel)
		}
	}
	for _, rel := range []string{"", "../x.md", "a/../../x.md", "/etc/x.md", "a\n../../x.md",
		"a\tb.md", "a//b.md", "./a.md", "a/./b.md", "a\\b.md", "a\x00.md", "a/..", "docs/"} {
		if safeRel(rel) {
			t.Errorf("safeRel(%q) = true, want false", rel)
		}
	}
	if regularMode("120000") || !regularMode("100644") {
		t.Error("regularMode must accept 100644 and reject symlinks")
	}
}

// A forged manifest key must never be removed.
func TestReadManifestDropsUnsafeKeys(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, snapshotManifest), "../../victim.md\tabc\nok.md\tdef\n#tree\tt\n")
	m := readManifest(root)
	if _, ok := m["../../victim.md"]; ok {
		t.Error("unsafe manifest key kept")
	}
	if m["ok.md"] != "def" || m["#tree"] != "t" {
		t.Errorf("safe keys lost: %v", m)
	}
}
