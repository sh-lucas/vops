package cli

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// The plan is about the commit on the host. What this repo knows and the host (or origin) doesn't is said here,
// in the client: it works with any host version, and notes go to stderr.

// planHere runs `vops plan` on the host and says when that isn't the plan of this repo's HEAD.
func planHere(g globals, args []string) error {
	var head headLine
	if err := forward(g, "plan", args, os.Stdin, io.MultiWriter(os.Stdout, &head)); err != nil {
		return err
	}
	if m := regexp.MustCompile(`^commit ([0-9a-f]{12})\n`).FindSubmatch(head); m != nil {
		noteHost(g, string(m[1]))
	}
	return nil
}

// headLine keeps the first bytes written to it.
type headLine []byte

func (h *headLine) Write(p []byte) (int, error) {
	*h = append(*h, p[:min(len(p), 64-len(*h))]...)
	return len(p), nil
}

func noteHost(g globals, commit string) {
	r, err := g.remote()
	if err != nil || r == nil {
		return
	}
	if s := hostDrift(repoRoot(), r.GitURL(), commit); s != "" {
		fmt.Fprintln(os.Stderr, "note:", s)
	}
}

func noteOrigin(root string) {
	if s := originDrift(root); s != "" {
		fmt.Fprintln(os.Stderr, "note:", s)
	}
}

// hostDrift compares HEAD with the commit the host is at ("" = same, or the repo is linked to another host).
func hostDrift(root, host, commit string) string {
	if url, _ := output(root, "git", "remote", "get-url", "vops"); root == "" || commit == "" || url != host {
		return ""
	}
	if _, err := output(root, "git", "cat-file", "-e", commit+"^{commit}"); err != nil {
		return fmt.Sprintf("the host is at %.12s, which this repo doesn't have yet: vops sync merges it", commit)
	}
	if n := countCommits(root, commit+"..HEAD"); n > 0 {
		return fmt.Sprintf("%s here not on the host yet, so not in this plan: vops sync", commits(n))
	}
	if n := countCommits(root, "HEAD.."+commit); n > 0 {
		return fmt.Sprintf("the host has %s this branch doesn't: vops sync merges them", commits(n))
	}
	return ""
}

// originDrift says when HEAD has commits its upstream (what a ci deploys from) doesn't. Silent without an upstream.
func originDrift(root string) string {
	upstream, err := output(root, "git", "rev-parse", "--abbrev-ref", "@{upstream}")
	if err != nil || strings.HasPrefix(upstream, "vops/") {
		return ""
	}
	if n := countCommits(root, "@{upstream}..HEAD"); n > 0 {
		return fmt.Sprintf("%s not pushed to %s: git push", commits(n), upstream)
	}
	return ""
}

func countCommits(root, revs string) int {
	out, _ := output(root, "git", "rev-list", "--count", revs)
	n, _ := strconv.Atoi(out)
	return n
}

func commits(n int) string {
	if n == 1 {
		return "1 commit"
	}
	return strconv.Itoa(n) + " commits"
}
