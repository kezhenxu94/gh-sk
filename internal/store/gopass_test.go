package store

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gopasspw/gopass/pkg/appdir"
)

// newTestGopass opens a throwaway gopass store (git-backed) encrypted to a
// throwaway gpg key. It needs gpg; without it the test is skipped, unless
// GHSK_GOPASS_TESTS=1 (as in CI) makes that a failure.
func newTestGopass(t *testing.T) (Gopass, string) {
	t.Helper()
	if _, err := exec.LookPath("gpg"); err != nil {
		if os.Getenv("GHSK_GOPASS_TESTS") == "1" {
			t.Fatal("gpg not found")
		}
		t.Skip("gpg not found")
	}
	// A short GNUPGHOME keeps the gpg-agent socket path under the OS limit.
	gnupg, err := os.MkdirTemp("/tmp", "ghsk-gpg")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GNUPGHOME", gnupg)
	t.Cleanup(func() {
		_ = exec.Command("gpgconf", "--kill", "gpg-agent").Run()
		_ = os.RemoveAll(gnupg)
	})
	// Keep gopass away from the real config and stores.
	t.Setenv("GOPASS_HOMEDIR", t.TempDir())
	t.Setenv("GOPASS_CONFIG", "")
	t.Setenv("GOPASS_CONFIG_NOSYSTEM", "1")
	dir := t.TempDir()
	t.Setenv("PASSWORD_STORE_DIR", dir)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "gh-sk-test")
	}
	run := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	run("gpg", "--batch", "--passphrase", "", "--quick-gen-key", "gh-sk-test", "default", "default", "never")
	var fpr string
	for _, line := range strings.Split(run("gpg", "--with-colons", "--list-secret-keys", "gh-sk-test"), "\n") {
		if f := strings.Split(line, ":"); f[0] == "fpr" {
			fpr = f[9]
			break
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ".gpg-id"), []byte(fpr+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("git", "init", "-q")
	run("git", "add", ".gpg-id")
	run("git", "commit", "-q", "-m", "init")

	g, err := NewGopass()
	if err != nil {
		t.Fatal(err)
	}
	return g, dir
}

func TestBatchSyncMetadata(t *testing.T) {
	g, root := newTestGopass(t)
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	mount := t.TempDir()
	recipients, err := os.ReadFile(filepath.Join(root, ".gpg-id"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mount, ".gpg-id"), recipients, 0o600); err != nil {
		t.Fatal(err)
	}
	git(mount, "init", "-q")
	git(mount, "add", ".gpg-id")
	git(mount, "commit", "-qm", "init")
	config := filepath.Join(appdir.UserConfig(), "config")
	git(root, "config", "--file", config, "mounts.gh-sk/github.com/o/r/env/production.path", mount)
	g, err = NewGopass()
	if err != nil {
		t.Fatal(err)
	}
	items := []Item{
		{Kind: Secret, Scope: "github.com/o/r", Name: "A", Value: "first"},
		{Kind: Secret, Scope: "github.com/o/r/env/production", Name: "B", Value: "second"},
		{Kind: Variable, Scope: "github.com/o/other", Name: "C", Value: "third"},
		{Kind: Variable, Scope: "github.com/o/r/env/production", Name: "D", Value: "fourth"},
	}
	for i, item := range items {
		if err := g.Set(item); err != nil {
			t.Fatal(err)
		}
		items[i], err = g.Get(item.Kind, item.Scope, item.Name)
		if err != nil {
			t.Fatal(err)
		}
	}
	rootRemote := addPushCountingRemote(t, root, git)
	mountRemote := addPushCountingRemote(t, mount, git)
	assertGit := func(dir, remote, oldHead string, files, pushes int) {
		t.Helper()
		if got := git(dir, "rev-list", "--count", oldHead+"..HEAD"); got != "1" {
			t.Errorf("%s: got %s new commits, want 1", dir, got)
		}
		if got := git(dir, "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD"); len(strings.Split(got, "\n")) != files {
			t.Errorf("%s: commit changed %q, want %d files", dir, got, files)
		}
		if head, remoteHead := git(dir, "rev-parse", "HEAD"), git(remote, "rev-parse", "refs/heads/batch-test"); head != remoteHead {
			t.Errorf("%s: local HEAD %s differs from remote %s", dir, head, remoteHead)
		}
		if data, err := os.ReadFile(filepath.Join(remote, "push-count")); err != nil || strings.Count(string(data), "push\n") != pushes {
			t.Errorf("%s: got push log %q (%v), want %d pushes", dir, data, err, pushes)
		}
		if got := git(dir, "status", "--porcelain"); got != "" {
			t.Errorf("%s: uncommitted changes: %s", dir, got)
		}
	}

	rootHead, mountHead := git(root, "rev-parse", "HEAD"), git(mount, "rev-parse", "HEAD")
	batch, save := BatchSyncMetadata(g)
	if err := save(); err != nil {
		t.Fatal(err)
	}
	if git(root, "rev-parse", "HEAD") != rootHead || git(mount, "rev-parse", "HEAD") != mountHead {
		t.Fatal("empty batch wrote a commit")
	}
	synced := time.Now().UTC()
	meta := Meta{SyncedAt: synced, GitHubUpdatedAt: synced.Truncate(time.Second)}
	for _, item := range items {
		if err := batch.SetMeta(item.Kind, item.Scope, item.Name, meta); err != nil {
			t.Fatal(err)
		}
	}
	if git(root, "rev-parse", "HEAD") != rootHead || git(mount, "rev-parse", "HEAD") != mountHead {
		t.Fatal("metadata was committed before saving the batch")
	}
	if err := save(); err != nil {
		t.Fatal(err)
	}
	assertGit(root, rootRemote, rootHead, 2, 1)
	assertGit(mount, mountRemote, mountHead, 2, 1)
	for _, old := range items {
		got, err := g.Get(old.Kind, old.Scope, old.Name)
		if err != nil || got.Value != old.Value || !got.Modified.Equal(old.Modified) || !got.Meta.SyncedAt.Equal(meta.SyncedAt) || !got.Meta.GitHubUpdatedAt.Equal(meta.GitHubUpdatedAt) {
			t.Errorf("%s: metadata or value was not preserved: %v", old.Name, err)
		}
	}

	// A missing final entry must not leave a successful update staged.
	rootHead = git(root, "rev-parse", "HEAD")
	batch, save = BatchSyncMetadata(g)
	meta.GitHubUpdatedAt = meta.GitHubUpdatedAt.Add(time.Second)
	if err := batch.SetMeta(Secret, items[0].Scope, items[0].Name, meta); err != nil {
		t.Fatal(err)
	}
	if err := batch.SetMeta(Secret, items[0].Scope, "MISSING", meta); err != nil {
		t.Fatal(err)
	}
	if err := save(); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing entry error = %v, want ErrNotFound", err)
	}
	assertGit(root, rootRemote, rootHead, 1, 2)

	git(root, "config", "--file", config, "core.autopush", "false")
	g, err = NewGopass()
	if err != nil {
		t.Fatal(err)
	}
	rootHead = git(root, "rev-parse", "HEAD")
	batch, save = BatchSyncMetadata(g)
	for _, item := range []Item{items[0], items[2]} {
		if err := batch.SetMeta(item.Kind, item.Scope, item.Name, meta); err != nil {
			t.Fatal(err)
		}
	}
	if err := save(); err != nil {
		t.Fatal(err)
	}
	if got := git(root, "rev-list", "--count", rootHead+"..HEAD"); got != "1" {
		t.Errorf("with autopush disabled: got %s new commits, want 1", got)
	}
	if got := git(rootRemote, "rev-parse", "refs/heads/batch-test"); got != rootHead {
		t.Error("remote advanced with autopush disabled")
	}
}

func addPushCountingRemote(t *testing.T, dir string, git func(string, ...string) string) string {
	t.Helper()
	remote := t.TempDir()
	git(remote, "init", "--bare", "-q")
	git(dir, "branch", "-M", "batch-test")
	git(dir, "remote", "add", "origin", remote)
	git(dir, "push", "-u", "origin", "batch-test")
	hook := filepath.Join(remote, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nprintf 'push\\n' >> push-count\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return remote
}

func TestGopass(t *testing.T) {
	g, dir := newTestGopass(t)
	testStore(t, g, "github.com/o/r/env/prod")
	testStore(t, g, "github.com/o/r/@dependabot")

	// Values round-trip exactly, which raw gopass secrets would not.
	for _, v := range []string{"no newline", "trailing\n", "crlf\r\nline\r\n", "", "kind: github-variable"} {
		if err := g.Set(Item{Kind: Secret, Scope: "github.com/o", Name: "X", Value: v}); err != nil {
			t.Fatal(err)
		}
		if it, err := g.Get(Secret, "github.com/o", "X"); err != nil || it.Value != v {
			t.Errorf("Get(%q) = %q, %v", v, it.Value, err)
		}
	}

	// Modified is stored in the entry: file times are ignored, and SetMeta keeps it.
	before, _ := g.Get(Secret, "github.com/o", "X")
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "gh-sk/github.com/o/X.gpg"), future, future); err != nil {
		t.Fatal(err)
	}
	if err := g.SetMeta(Secret, "github.com/o", "X", Meta{SyncedAt: future}); err != nil {
		t.Fatal(err)
	}
	if after, _ := g.Get(Secret, "github.com/o", "X"); before.Modified.IsZero() || !after.Modified.Equal(before.Modified) {
		t.Errorf("Modified %v -> %v", before.Modified, after.Modified)
	}

	// Every write is committed, so `gopass sync` / git can carry it.
	if out, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output(); err != nil || len(out) != 0 {
		t.Errorf("uncommitted changes: %q, %v", out, err)
	}

	// SetAll commits (and so pushes) once for all items.
	commits := func() int {
		out, err := exec.Command("git", "-C", dir, "rev-list", "--count", "HEAD").Output()
		n, _ := strconv.Atoi(strings.TrimSpace(string(out)))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	n := commits()
	lastSync := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	meta := Meta{SyncedAt: lastSync, GitHubUpdatedAt: lastSync}
	if err := SetAll(g, []Item{
		{Kind: Secret, Scope: "github.com/b", Name: "A", Value: "a", Meta: meta, Modified: lastSync},
		{Kind: Variable, Scope: "github.com/b", Name: "B", Value: "b", Meta: meta, Modified: lastSync.Add(time.Minute)},
	}); err != nil {
		t.Fatal(err)
	}
	if got := commits() - n; got != 1 {
		t.Errorf("SetAll made %d commits, want 1", got)
	}
	if out, _ := exec.Command("git", "-C", dir, "status", "--porcelain").Output(); len(out) != 0 {
		t.Errorf("SetAll left uncommitted changes: %q", out)
	}
	if it, err := g.Get(Secret, "github.com/b", "A"); err != nil || it.Value != "a" || it.ChangedSinceSync() || !it.Meta.GitHubUpdatedAt.Equal(lastSync) {
		t.Errorf("copy did not preserve A's value and synced state: %+v, %v", it, err)
	}
	if it, err := g.Get(Variable, "github.com/b", "B"); err != nil || it.Value != "b" || !it.ChangedSinceSync() || !it.Meta.GitHubUpdatedAt.Equal(lastSync) {
		t.Errorf("copy did not preserve B's value and modified state: %+v, %v", it, err)
	}

	if err := g.Set(Item{Kind: Secret, Scope: "github.com/../..", Name: "X", Value: "v"}); err == nil {
		t.Error("Set outside the gh-sk prefix should fail")
	}
}

// An entry that cannot be decrypted (e.g. encrypted only to another machine's
// key) breaks listing its own scope, never other scopes.
func TestGopassListSkipsOtherScopes(t *testing.T) {
	g, dir := newTestGopass(t)
	if err := g.Set(Item{Kind: Secret, Scope: "github.com/o/r", Name: "OK", Value: "v"}); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "gh-sk/github.com/o/other/BAD.gpg")
	if err := os.MkdirAll(filepath.Dir(bad), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("not encrypted to us"), 0o600); err != nil {
		t.Fatal(err)
	}
	if items, err := g.List(Secret, "github.com/o/r"); err != nil || len(items) != 1 || items[0].Name != "OK" {
		t.Errorf("List(github.com/o/r) = %+v, %v", items, err)
	}
	if _, err := g.List(Secret, "github.com/o"); err == nil {
		t.Error("List(github.com/o) should fail on the undecryptable child entry")
	}
}
