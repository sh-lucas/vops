package deploy

import (
	"context"
	"encoding/json/v2"
	"slices"
	"strings"
	"testing"

	"github.com/sh-lucas/vops/internal/podman"
)

// `ps` shows podman's args to every user of the host: secrets reach the container without being in them.
func TestSecretsNotInPodmanArgs(t *testing.T) {
	v := newEnv(t)
	p := v.ns + "/shop"
	value := "hun=ter 2\n\"$x\""
	if err := v.e.DB.SetEnv(p, "DB_PASSWORD", value); err != nil {
		t.Fatal(err)
	}
	v.commit(map[string]string{p + "/compose.yml": `services:
  web:
    image: APP
    environment: {DB_PASSWORD: "${DB_PASSWORD}", API_TOKEN: "", MSG: hi, CONTAINER_KEY: mine}
`})
	v.mustApply()
	out, err := podman.Run(context.Background(), "inspect", v.containers(p)[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	var in []struct {
		Config struct{ Env, CreateCommand []string }
	}
	if err := json.Unmarshal([]byte(out), &in); err != nil {
		t.Fatal(err)
	}
	c := in[0].Config
	for _, want := range []string{"DB_PASSWORD=" + value, "API_TOKEN=", "MSG=hi", "CONTAINER_KEY=mine"} {
		if !slices.Contains(c.Env, want) {
			t.Errorf("container env lacks %q: %q", want, c.Env)
		}
	}
	if args := strings.Join(c.CreateCommand, " "); strings.Contains(args, value) {
		t.Errorf("the secret is in podman's args: %q", args)
	}
	if plan, err := v.e.Plan(context.Background()); err != nil || plan.Changes() {
		t.Errorf("not converged: %v %v", actions(plan), err)
	}
}

func TestHideSecretsPulling(t *testing.T) {
	spec := []string{"-e", "AWS_SECRET_ACCESS_KEY=a", "-e", "DB_URL=b", "-e", "TZ=c", "--label", "x=y"}
	for _, c := range []struct {
		extra []string
		env   string
	}{
		{nil, "AWS_SECRET_ACCESS_KEY=a DB_URL=b"},
		{[]string{"--pull", "always"}, "DB_URL=b"}, // podman pulls: its credential helper must not get the container's keys
	} {
		in := slices.Concat(spec, c.extra)
		args, env := hideSecrets(in)
		if strings.Join(env, " ") != c.env || !slices.Equal(in, slices.Concat(spec, c.extra)) || len(args) != len(in) {
			t.Errorf("%v: %v %v", c.extra, args, env)
		}
	}
}
