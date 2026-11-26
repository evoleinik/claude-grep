package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// The docs lanes read the repo's markdown as committed on its remote default
// branch, not as it sits in the main checkout's working tree. A shared main
// checkout drifts: on 2026-11-26 airshelf's sat 705 commits behind origin/main
// with 1,475 staged changes, so every doc written in three weeks was invisible.
//
// syncDocsSnapshot mirrors the committed markdown into a cache dir, one file per
// path. Only blobs whose hash changed are rewritten, so file mtimes stay put and
// refreshDocsIndex re-embeds just the changed files.

const snapshotManifest = ".claude-grep-manifest"

// docsRefs are tried in order; the first that resolves names the docs content.
var docsRefs = []string{"refs/remotes/origin/HEAD", "refs/remotes/origin/main", "refs/remotes/origin/master"}

// resolveDocsTree returns the tree id of the first remote default-branch ref.
func resolveDocsTree(repoRoot string) (string, bool) {
	for _, ref := range docsRefs {
		out, err := exec.Command("git", "-C", repoRoot, "rev-parse", "--verify", "-q", ref+"^{tree}").Output()
		if err == nil {
			if tree := strings.TrimSpace(string(out)); tree != "" {
				return tree, true
			}
		}
	}
	return "", false
}

func snapshotRoot(repoRoot string) string {
	return filepath.Join(indexDir(), "docs-snapshot", encodePath(repoRoot))
}

// wantDocPath reports whether a committed path belongs in the docs snapshot:
// markdown under a candidate dir, or a README/CLAUDE/MEMORY file at any depth.
func wantDocPath(rel string, candidates []string) bool {
	if !strings.HasSuffix(rel, ".md") {
		return false
	}
	switch strings.ToLower(filepath.Base(rel)) {
	case "readme.md", "claude.md", "memory.md":
		return true
	}
	for _, c := range candidates {
		c = strings.TrimSuffix(c, "/")
		if strings.HasPrefix(rel, c+"/") {
			return true
		}
	}
	return false
}

// syncDocsSnapshot mirrors the wanted markdown of tree into the snapshot dir and
// returns the snapshot root plus the relative paths it holds.
func syncDocsSnapshot(repoRoot, tree string, candidates []string) (string, []string, error) {
	root := snapshotRoot(repoRoot)
	old := readManifest(root)
	key := tree + " " + strings.Join(candidates, ":")
	if old["#tree"] == key {
		return root, manifestPaths(old), nil // fast path: nothing moved
	}

	out, err := exec.Command("git", "-C", repoRoot, "ls-tree", "-r", "-z", "--full-tree", tree).Output()
	if err != nil {
		return "", nil, fmt.Errorf("ls-tree %s: %w", tree, err)
	}
	want := map[string]string{} // rel path -> blob id
	for _, rec := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		// "<mode> blob <id>\t<path>"
		tab := strings.IndexByte(rec, '\t')
		if tab < 0 {
			continue
		}
		meta, rel := strings.Fields(rec[:tab]), rec[tab+1:]
		if len(meta) != 3 || meta[1] != "blob" || !regularMode(meta[0]) || !safeRel(rel) || !wantDocPath(rel, candidates) {
			continue
		}
		want[rel] = meta[2]
	}

	var fetch []string
	for rel, id := range want {
		if old[rel] != id {
			fetch = append(fetch, rel)
		}
	}
	if err := writeBlobs(repoRoot, root, want, fetch); err != nil {
		return "", nil, err
	}
	for rel := range old {
		if strings.HasPrefix(rel, "#") {
			continue
		}
		if _, ok := want[rel]; !ok && safeRel(rel) {
			os.Remove(filepath.Join(root, rel))
		}
	}
	want["#tree"] = key
	if err := writeManifest(root, want); err != nil {
		return "", nil, err
	}
	return root, manifestPaths(want), nil
}

// writeBlobs streams the given paths' blobs through one git cat-file --batch.
func writeBlobs(repoRoot, root string, ids map[string]string, rels []string) error {
	if len(rels) == 0 {
		return nil
	}
	cmd := exec.Command("git", "-C", repoRoot, "cat-file", "--batch")
	var in bytes.Buffer
	for _, rel := range rels {
		in.WriteString(ids[rel] + "\n")
	}
	cmd.Stdin = &in
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	r := bufio.NewReader(stdout)
	for _, rel := range rels {
		header, err := r.ReadString('\n')
		if err != nil {
			cmd.Wait()
			return fmt.Errorf("cat-file %s: %w", rel, err)
		}
		f := strings.Fields(header) // "<id> blob <size>"
		if len(f) != 3 {
			cmd.Wait()
			return fmt.Errorf("cat-file %s: bad header %q", rel, strings.TrimSpace(header))
		}
		size, err := strconv.Atoi(f[2])
		if err != nil {
			cmd.Wait()
			return fmt.Errorf("cat-file %s: %w", rel, err)
		}
		data := make([]byte, size+1) // body plus trailing newline
		if _, err := io.ReadFull(r, data); err != nil {
			cmd.Wait()
			return fmt.Errorf("cat-file %s: %w", rel, err)
		}
		if !safeRel(rel) {
			continue // filtered in syncDocsSnapshot; never write outside root
		}
		if err := writeFileAtomic(filepath.Join(root, rel), data[:size]); err != nil {
			cmd.Wait()
			return err
		}
	}
	return cmd.Wait()
}

// safeRel reports whether rel is a plain relative path that stays under the
// snapshot root and cannot break a manifest line. The tree comes from a remote,
// so a crafted path ("../x", "a\n../../x") must never reach a write or remove.
func safeRel(rel string) bool {
	if rel == "" || strings.ContainsAny(rel, "\x00\n\r\t\\") || filepath.IsAbs(rel) {
		return false
	}
	if filepath.Clean(rel) != rel || filepath.ToSlash(rel) != rel {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if part == ".." || part == "." || part == "" {
			return false
		}
	}
	return true
}

// regularMode accepts only plain file blobs, never symlinks (120000).
func regularMode(mode string) bool {
	return mode == "100644" || mode == "100755"
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readManifest(root string) map[string]string {
	m := map[string]string{}
	data, err := os.ReadFile(filepath.Join(root, snapshotManifest))
	if err != nil {
		return m
	}
	for _, line := range strings.Split(string(data), "\n") {
		if k, v, ok := strings.Cut(line, "\t"); ok && (k == "#tree" || safeRel(k)) {
			m[k] = v
		}
	}
	return m
}

func writeManifest(root string, m map[string]string) error {
	var b strings.Builder
	for k, v := range m {
		b.WriteString(k + "\t" + v + "\n")
	}
	return writeFileAtomic(filepath.Join(root, snapshotManifest), []byte(b.String()))
}

func manifestPaths(m map[string]string) []string {
	var out []string
	for k := range m {
		if !strings.HasPrefix(k, "#") {
			out = append(out, k)
		}
	}
	return out
}
