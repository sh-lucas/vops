package deploy

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Git replaces a changed file, and a container keeps the inode it mounted: say it, and never restart by itself.
func TestStaleMountedFile(t *testing.T) {
	v := newEnv(t)
	ctx := context.Background()
	p := v.ns + "/shop"
	os.MkdirAll(filepath.Join(v.repo, p), 0o755)
	os.WriteFile(filepath.Join(v.repo, p, "app.db"), []byte("0"), 0o644)
	os.WriteFile(filepath.Join(v.repo, p, ".gitignore"), []byte("app.db\n"), 0o644)
	compose := `services:
  web:
    image: APP
    volumes: ["./web.conf:/web.conf:ro", "./b.conf:/b.conf:ro", "./html:/html:ro", "./app.db:/app.db"]
`
	v.commit(map[string]string{p + "/compose.yml": compose, p + "/web.conf": "a\n", p + "/b.conf": "a\n", p + "/html/index.html": "a\n"})
	v.mustApply()
	warnings := func() string {
		t.Helper()
		plan, err := v.e.Plan(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if plan.Changes() {
			t.Fatalf("a changed file must not deploy anything: %s", actions(plan))
		}
		return strings.Join(plan.Warnings, "\n")
	}
	if w := warnings(); w != "" {
		t.Fatalf("nothing changed: %s", w)
	}
	time.Sleep(1100 * time.Millisecond) // podman's start time is in seconds
	// what the app writes and what a dir shows live is not stale
	os.WriteFile(filepath.Join(v.repo, p, "app.db"), []byte("1"), 0o644)
	v.commit(map[string]string{p + "/html/index.html": "b\n"})
	if w := warnings(); w != "" {
		t.Fatalf("only mounted files of the repo count: %s", w)
	}
	v.commit(map[string]string{p + "/web.conf": "b\n", p + "/b.conf": "b\n"})
	if w := warnings(); w != p+"/web still runs with the old web.conf, b.conf: vops restart "+p+" web" {
		t.Fatalf("got %q", w)
	}
	time.Sleep(1100 * time.Millisecond)
	if err := v.e.Restart(ctx, p, "web"); err != nil {
		t.Fatal(err)
	}
	if w := warnings(); w != "" {
		t.Fatalf("after the restart: %s", w)
	}
}
