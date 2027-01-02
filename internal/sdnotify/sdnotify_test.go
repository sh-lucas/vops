package sdnotify

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func systemd(t *testing.T) *net.UnixConn {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s")
	c, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	t.Setenv("NOTIFY_SOCKET", path)
	return c
}

func read(c *net.UnixConn, wait time.Duration) string {
	b := make([]byte, 64)
	c.SetReadDeadline(time.Now().Add(wait))
	n, _ := c.Read(b)
	return string(b[:n])
}

func TestNotify(t *testing.T) {
	c := systemd(t)
	if err := Notify("READY=1"); err != nil || read(c, time.Second) != "READY=1" {
		t.Fatalf("READY=1 didn't arrive: %v", err)
	}
	t.Setenv("NOTIFY_SOCKET", "")
	if err := Notify("READY=1"); err != nil {
		t.Fatalf("outside systemd: %v", err)
	}
}

// Systemd restarts a unit that stops pinging: a hung process must stop, a recovered one must go on.
func TestWatchdogPingsOnlyWhileHealthy(t *testing.T) {
	c := systemd(t)
	t.Setenv("WATCHDOG_USEC", strconv.Itoa(int((20 * time.Millisecond).Microseconds())))
	t.Setenv("WATCHDOG_PID", "")
	ctx, cancel := context.WithCancel(t.Context())
	checks := make(chan error)
	done := make(chan struct{})
	go func() {
		defer close(done)
		Watchdog(ctx, func(context.Context) error { return <-checks })
	}()
	checks <- nil
	if got := read(c, time.Second); got != "WATCHDOG=1" {
		t.Fatalf("healthy: %q", got)
	}
	checks <- errors.New("hung")
	checks <- errors.New("hung") // the first answer is fully handled by now
	if got := read(c, 50*time.Millisecond); got != "" {
		t.Fatalf("unhealthy, but pinged: %q", got)
	}
	checks <- nil
	if got := read(c, time.Second); got != "WATCHDOG=1" {
		t.Fatalf("healthy again: %q", got)
	}
	cancel()
	select {
	case checks <- nil: // it was in the middle of a check
		<-done
	case <-done:
	}
}

func TestNoWatchdog(t *testing.T) {
	systemd(t)
	healthy := func(context.Context) error { t.Error("checked"); return nil }
	for name, env := range map[string][2]string{"unit without WatchdogSec": {"", ""}, "another process's": {"1000000", "1"}} {
		t.Setenv("WATCHDOG_USEC", env[0])
		t.Setenv("WATCHDOG_PID", env[1])
		done := make(chan struct{})
		go func() { Watchdog(t.Context(), healthy); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: it keeps running", name)
		}
	}
}
