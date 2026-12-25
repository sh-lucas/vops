package cli

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

func TestDriftNotes(t *testing.T) {
	dir := t.TempDir()
	repo, other := filepath.Join(dir, "repo"), filepath.Join(dir, "other")
	for _, v := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(v, "t")
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := output(dir, "git", args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	n := 0
	commit := func(dir string) string {
		n++ // same second, same parent: another message or it is the same commit
		git(dir, "commit", "-q", "--allow-empty", "-m", fmt.Sprint(n))
		return git(dir, "rev-parse", "HEAD")[:12]
	}
	check := func(what, got, want string) {
		t.Helper()
		if want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
	}
	git(dir, "init", "-q", "-b", "main", repo)
	first := commit(repo)
	const host = "ssh://host/~/vops"
	check("not linked to a host", hostDrift(repo, host, "0123456789ab"), "")
	check("no upstream", originDrift(repo), "")

	git(dir, "clone", "-q", "--bare", repo, filepath.Join(dir, "origin.git"))
	git(dir, "clone", "-q", repo, other)
	git(repo, "remote", "add", "origin", filepath.Join(dir, "origin.git"))
	git(repo, "remote", "add", "vops", host)
	git(repo, "fetch", "-q", "origin")
	git(repo, "branch", "-q", "-u", "origin/main")
	check("same as the host", hostDrift(repo, host, first), "")
	check("pushed", originDrift(repo), "")

	second := commit(repo)
	check("one ahead", hostDrift(repo, host, first), "1 commit here not on the host yet")
	check("--host another one", hostDrift(repo, "ssh://other/~/vops", first), "")
	check("one ahead of origin", originDrift(repo), "1 commit not pushed to origin/main")
	commit(repo)
	check("two ahead", hostDrift(repo, host, first), "2 commits here")
	git(repo, "checkout", "-q", first)
	check("behind", hostDrift(repo, host, second), "the host has 1 commit this branch doesn't")
	check("detached", originDrift(repo), "")
	check("unknown commit", hostDrift(repo, host, commit(other)), "which this repo doesn't have yet")
}

func TestHeadLine(t *testing.T) {
	var h headLine
	w := io.MultiWriter(io.Discard, &h)
	for range 3 {
		if n, err := w.Write([]byte(strings.Repeat("x", 50))); n != 50 || err != nil {
			t.Fatal(n, err)
		}
	}
	if len(h) != 64 {
		t.Fatal(len(h))
	}
}
