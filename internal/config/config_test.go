package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSecretsRecipients(t *testing.T) {
	c, err := Parse([]byte("secrets:\n  recipients: [\"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl alice\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	empty, _ := Parse([]byte("secrets: {recipients: []}\n"))
	if !empty.Equal(Config{}.Defaults()) {
		t.Fatal("an empty list must equal no list (no plan change)")
	}
	if d := strings.Join(Config{}.Defaults().Diff(c), ","); d != "secrets.recipients: none -> [alice]" {
		t.Fatalf("diff: %q", d)
	}
	if _, err := Parse([]byte("secrets: {recipients: [\"bob\"]}\n")); err == nil {
		t.Fatal("a recipient that isn't a key must be refused")
	}
	path := filepath.Join(t.TempDir(), "config.yml")
	WriteLockFile(path, Config{}.Defaults())
	if b, _ := os.ReadFile(path); strings.Contains(string(b), "secrets") {
		t.Fatalf("an empty secrets block must not reach the lock:\n%s", b)
	}
}

// What vops.yml may say: defaults fill the blanks, a typo or a value that makes no sense is refused before it reaches the lock.
func TestParse(t *testing.T) {
	c, err := Parse([]byte("domain: Example.COM\nhttps: \"off\"\npreview_ttl: 12h\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Domain != "example.com" || c.HTTP != ":80" || c.HTTPS != "off" || c.UI != "127.0.0.1:9984" || c.TLS != "auto" || c.Snapshots != "on" || c.SnapshotKeep != 5 || c.ImageKeep != 10 {
		t.Fatalf("%+v", c)
	}
	if max, ttl := c.Previews(); max != 5 || ttl != 12*time.Hour {
		t.Fatalf("previews: %d %s", max, ttl)
	}
	if empty, err := Parse(nil); err != nil || !empty.Equal(Config{}.Defaults()) {
		t.Fatalf("empty file: %+v %v", empty, err)
	}
	for yml, want := range map[string]string{
		"domian: x.com":                "domian",
		"domain: \"x.com/a\"":          "not a domain",
		"domain: localhost":            "not a domain",
		"email: me":                    "not an email",
		"http: \"80\"":                 "host:port",
		"ui: 9984":                     "host:port",
		"tls: \"on\"":                  "tls must be",
		"snapshots: \"yes\"":           "snapshots must be",
		"snapshot_keep: -1":            "snapshot_keep",
		"image_keep: -1":               "image_keep",
		"preview_max: -1":              "preview_max",
		"preview_ttl: soon":            "preview_ttl",
		"preview_ttl: 0d":              "preview_ttl",
		"preview_ttl: -3h":             "preview_ttl",
		"secrets: {recipients: [bob]}": "not an ssh public key",
	} {
		if _, err := Parse([]byte(yml)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error with %q", yml, err, want)
		}
	}
}

// The lock is what the daemon runs from: it gives back exactly the config applied, and the template init writes is valid.
func TestLockRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	if c, err := Read(path); err != nil || !c.Equal(Config{}.Defaults()) {
		t.Fatalf("missing lock: %+v %v", c, err)
	}
	c, err := Parse([]byte(Template("example.com", "me@example.com")))
	if err != nil || c.Domain != "example.com" || c.Email != "me@example.com" {
		t.Fatalf("template: %+v %v", c, err)
	}
	c.PreviewMax, c.UI = 9, "off"
	if err := WriteLockFile(path, c); err != nil {
		t.Fatal(err)
	}
	if got, err := Read(path); err != nil || !got.Equal(c) {
		t.Fatalf("lock: %v %v", err, got.Diff(c))
	}
}

// Only what the proxy's sockets or certificates depend on restarts it: that is the only change that interrupts the sites.
func TestProxyListeners(t *testing.T) {
	base := Config{Domain: "example.com", Email: "a@b.c"}.Defaults()
	for name, c := range map[string]struct {
		change func(*Config)
		want   bool
	}{
		"nothing":    {func(*Config) {}, false},
		"domain":     {func(c *Config) { c.Domain = "x.com" }, false},
		"ui":         {func(c *Config) { c.UI = "off" }, false},
		"snapshots":  {func(c *Config) { c.SnapshotKeep = 1 }, false},
		"http":       {func(c *Config) { c.HTTP = ":8080" }, true},
		"https":      {func(c *Config) { c.HTTPS = "off" }, true},
		"tls":        {func(c *Config) { c.TLS = "off" }, true},
		"email":      {func(c *Config) { c.Email = "d@e.f" }, true},
		"cloudflare": {func(c *Config) { c.Cloudflare = true }, true},
		"acme":       {func(c *Config) { c.ACMEDirectory = "https://x/dir" }, true},
	} {
		next := base
		c.change(&next)
		if got := base.ProxyListeners(next); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
	plain, mail := base, base
	plain.TLS, mail.TLS, mail.Email = "off", "off", "d@e.f"
	if plain.ProxyListeners(mail) {
		t.Error("the email only matters with certificates")
	}
}

// SetFields edits the user's file: values change, comments and the other keys stay.
func TestSetFields(t *testing.T) {
	b, err := SetFields([]byte("# mine\ndomain: old.com # the site\ntls: off\n"), map[string]string{"domain": "new.com", "preview_max": "3"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# mine", `domain: "new.com" # the site`, "tls: off", "preview_max: 3"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("no %q in:\n%s", want, b)
		}
	}
	if b, err := SetFields(nil, map[string]string{"domain": "new.com"}); err != nil || strings.TrimSpace(string(b)) != `domain: "new.com"` {
		t.Errorf("empty file: %q %v", b, err)
	}
}
