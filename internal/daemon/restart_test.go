package daemon

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A closed terminal or tab must not kill `podman restart` between its stop and its start.
func TestRestartSurvivesDisconnect(t *testing.T) {
	d := testDaemon(t)
	dir := t.TempDir()
	stopped, started, bin := filepath.Join(dir, "stopped"), filepath.Join(dir, "started"), filepath.Join(dir, "podman")
	script := `#!/bin/sh
case "$1" in
ps) echo '[{"Id":"0123456789abcdef","State":"running","Labels":{"vops.project":"shop","vops.service":"web"}}]';;
restart) touch ` + stopped + `; sleep 0.3; touch ` + started + `;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VOPS_PODMAN", bin)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for range 500 {
			if _, err := os.Stat(stopped); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	r := httptest.NewRequest("POST", "http://vops/api/restart", strings.NewReader(`{"project":"shop","service":"web"}`)).WithContext(ctx)
	r.Header.Set("X-Vops", "1")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	d.API(true).ServeHTTP(w, r)
	if _, err := os.Stat(started); err != nil {
		t.Fatalf("the client left and the container stayed stopped (%d %s)", w.Code, w.Body)
	}
}
