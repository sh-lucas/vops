package deploy

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sh-lucas/vops/internal/compose"
	"github.com/sh-lucas/vops/internal/proxy"
	"github.com/sh-lucas/vops/internal/store"
)

// fakeHost is an engine with n projects of two networks each, on a podman script that logs its calls to calls.
func fakeHost(tb testing.TB, n int) (e *Engine, calls string) {
	tb.Helper()
	dir := tb.TempDir()
	repo := filepath.Join(dir, "vops")
	calls = filepath.Join(dir, "calls")
	bin := filepath.Join(dir, "podman")
	// p1's default network exists with another definition; back is as compose says (no label, plain)
	script := `#!/bin/sh
echo "$*" >> ` + calls + `
case "$1 $2" in
"ps -a") echo "[]";;
"network ls") echo '[{"name":"podman"},{"name":"vops-p1","labels":{"vops.nethash":"old"}},{"name":"vops-p1-back"}]';;
"network inspect") case "$*" in *vops-p1) echo old;; *vops-p1-back) echo "<no value>";; *) exit 125;; esac;;
esac
`
	os.WriteFile(bin, []byte(script), 0o755)
	tb.Setenv("VOPS_PODMAN", bin)
	for i := range n {
		p := filepath.Join(repo, fmt.Sprintf("p%d", i))
		os.MkdirAll(p, 0o755)
		os.WriteFile(filepath.Join(p, "compose.yml"), []byte("services:\n  web: {image: app, networks: [default, back]}\nnetworks: {back: {}}\n"), 0o644)
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "c"}} {
		if _, err := git(context.Background(), repo, args...); err != nil {
			tb.Fatal(err)
		}
	}
	db, err := store.Open(filepath.Join(dir, "vops.db"), filepath.Join(dir, "key"))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { db.Close() })
	return &Engine{Repo: repo, DB: db, Routes: proxy.NewTable()}, calls
}

// A plan runs every 30s and on every dashboard refresh: its podman calls must not grow with the projects.
func TestPlanPodmanCalls(t *testing.T) {
	e, calls := fakeHost(t, 5)
	plan, err := e.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(plan.Warnings, "\n"); strings.Count(got, "will be recreated") != 1 || !strings.Contains(got, "p1: network vops-p1 changed") {
		t.Errorf("warnings: %q", got)
	}
	b, _ := os.ReadFile(calls)
	if lines := strings.Split(strings.TrimSpace(string(b)), "\n"); len(lines) != 2 {
		t.Errorf("%d podman calls for 5 projects, want 2 (ps, network ls):\n%s", len(lines), b)
	}
}

func BenchmarkPlan(b *testing.B) {
	e, _ := fakeHost(b, 10)
	imgs := map[string]store.DeployImage{}
	for i := range 3 {
		imgs[fmt.Sprintf("svc%d", i)] = store.DeployImage{Image: "registry.example.test/team/app:latest", Digest: "sha256:" + strings.Repeat("ab", 32)}
	}
	for i := range 10 {
		for range historyLimit {
			if _, err := e.DB.AddDeploy(store.Deploy{Project: fmt.Sprintf("p%d", i), Commit: "c", Images: imgs}); err != nil {
				b.Fatal(err)
			}
		}
	}
	for b.Loop() {
		if _, err := e.Plan(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
}

// Networks are read once per project: the ones created on the way count (two keys with one name, vops as external).
func TestEnsureNetworksSeesItsOwn(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "podman")
	script := `#!/bin/sh
for last; do :; done
case "$1 $2" in
"network ls") echo "[]";;
"network create") mkdir "` + dir + `/net-$last" || exit 1;;
esac
`
	os.WriteFile(bin, []byte(script), 0o755)
	t.Setenv("VOPS_PODMAN", bin)
	os.WriteFile(filepath.Join(dir, "compose.yml"), []byte(`services:
  web: {image: app, networks: [a, b, ext]}
networks:
  a: {name: one}
  b: {name: one}
  ext: {external: true, name: vops}
`), 0o644)
	proj, err := compose.Load(dir, "shop", []string{"compose.yml"}, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if err := (&Engine{}).ensureNetworks(context.Background(), io.Discard, &ProjectPlan{Path: "shop", nets: proj.NetworkDefs()}, true); err != nil {
		t.Fatal(err)
	}
}
