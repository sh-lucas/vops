package cli

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// ssh must get "--" before the host, so a host like -oProxyCommand=x is never an option.
func TestSSHHostIsNeverAnOption(t *testing.T) {
	dir := t.TempDir()
	rec := filepath.Join(dir, "args")
	script := filepath.Join(dir, "ssh")
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> " + rec + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VOPS_SSH", script)

	const host = "-oProxyCommand=touch pwned"
	check := func(name string, call func() error) {
		t.Helper()
		os.Remove(rec)
		if err := call(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, err := os.ReadFile(rec)
		if err != nil {
			t.Fatal(err)
		}
		args := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
		if i := slices.Index(args, host); i < 1 || args[i-1] != "--" {
			t.Fatalf("%s: want \"--\" right before the host, got %q", name, args)
		}
	}
	check("Shell", func() error { return (&Remote{Host: host}).Shell("true", nil, io.Discard) })
	check("Run", func() error { return (&Remote{Host: host}).Run([]string{"status"}, nil, io.Discard, false) })
}

// The shared connection is only a shortcut: commands use it when it is up, and connect on their own otherwise.
func TestShareConnection(t *testing.T) {
	for name, c := range map[string]struct {
		body   string
		shared bool
	}{
		"up":           {"echo vops; cat", true},
		"refused":      {"exit 255", false},
		"other output": {"echo welcome; cat", false}, // a forced command, a noisy login
	} {
		t.Run(name, func(t *testing.T) {
			script := filepath.Join(t.TempDir(), "ssh")
			if err := os.WriteFile(script, []byte("#!/bin/sh\n"+c.body+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("VOPS_SSH", script)
			t.Setenv("TMPDIR", t.TempDir())
			r := &Remote{Host: "me@host"}
			stop := r.share()
			control := sshControl
			if strings.Contains(r.GitSSH(), "ControlPath=") != c.shared {
				t.Errorf("git ssh command: %s", r.GitSSH())
			}
			if c.shared {
				if st, err := os.Stat(filepath.Dir(control)); err != nil || st.Mode().Perm() != 0o700 {
					t.Errorf("the socket's dir must be private: %v %v", st, err)
				}
			}
			stop()
			if left, _ := os.ReadDir(os.Getenv("TMPDIR")); len(left) > 0 || strings.Contains(r.GitSSH(), "Control") {
				t.Errorf("left behind: %v, %s", left, r.GitSSH())
			}
		})
	}
}
