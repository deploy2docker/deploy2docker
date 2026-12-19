package policy

import (
	"testing"

	"github.com/deploy2docker/deploy2docker/internal/engine"
	"github.com/deploy2docker/deploy2docker/internal/plan"
	"github.com/deploy2docker/deploy2docker/internal/spec"
)

func TestDecide(t *testing.T) {
	p, err := Parse([]byte(`
auto: [update_image, restart]
needs_approval: [restart]
deny: [remove_volume]
`))
	if err != nil {
		t.Fatal(err)
	}
	cases := map[plan.Kind]Decision{
		plan.UpdateImage:  Auto,
		plan.Restart:      NeedsApproval, // strictest list wins
		plan.RemoveVolume: Deny,
		plan.ChangeEnv:    NeedsApproval, // unlisted
	}
	for k, want := range cases {
		if got := p.Decide(k); got != want {
			t.Errorf("%s: got %s want %s", k, got, want)
		}
	}
}

func TestParseRejects(t *testing.T) {
	bad := []string{
		"auto: [launch_missiles]\n",
		"unknown_key: 1\n",
		"default_host: prod\n",
		"hosts:\n  prod: {socket: /x}\n",
		"snapshot_before:\n  on: [nope]\n",
	}
	for _, src := range bad {
		if _, err := Parse([]byte(src)); err == nil {
			t.Errorf("expected error for %q", src)
		}
	}
}

func TestDefaultDeniesVolumeRemoval(t *testing.T) {
	d := Default()
	if d.Decide(plan.RemoveVolume) != Deny {
		t.Error("default must deny remove_volume")
	}
	if d.Decide(plan.UpdateImage) != Auto || d.Decide(plan.Rollback) != Auto {
		t.Error("default must let image updates and rollbacks through")
	}
}

func TestEvaluateSnapshots(t *testing.T) {
	p, err := Parse([]byte(`
auto: [update_image]
snapshot_before:
  volumes: [pgdata]
  on: [remove_service, run_command]
`))
	if err != nil {
		t.Fatal(err)
	}
	db := spec.Service{Name: "db", Image: "postgres", Mounts: []spec.Mount{{Type: spec.MountVolume, Source: "app_pgdata", Target: "/d"}, {Type: spec.MountVolume, Source: "app_cache", Target: "/c"}}}
	st := plan.State{
		Services: map[string]engine.Observed{"db": {Spec: db}},
		Volumes:  []string{"app_pgdata", "app_cache"},
	}
	pl := plan.NewManual("app", "h", st, []plan.Action{
		{Kind: plan.UpdateImage, Service: "db", Spec: &db},
		{Kind: plan.RemoveService, Service: "db"},
	})
	v := p.Evaluate(pl, st)
	if v.Decision != NeedsApproval {
		t.Errorf("decision = %s", v.Decision)
	}
	if len(v.Snapshot) != 1 || v.Snapshot[0] != "app_pgdata" {
		t.Errorf("snapshot = %v (only listed volumes, only for listed actions)", v.Snapshot)
	}

	p.SnapshotBefore.Volumes = []string{"*"}
	if v := p.Evaluate(pl, st); len(v.Snapshot) != 2 {
		t.Errorf("wildcard snapshot = %v", v.Snapshot)
	}
	only := plan.NewManual("app", "h", st, []plan.Action{{Kind: plan.UpdateImage, Service: "db", Spec: &db}})
	if v := p.Evaluate(only, st); len(v.Snapshot) != 0 || v.Decision != Auto {
		t.Errorf("image update should not snapshot: %+v", v)
	}
}

func TestResolveHost(t *testing.T) {
	p, err := Parse([]byte("hosts:\n  prod: {ssh: deploy@prod}\n  staging: {ssh: deploy@staging, socket: /run/docker.sock}\ndefault_host: prod\n"))
	if err != nil {
		t.Fatal(err)
	}
	if a, _, _ := p.ResolveHost(""); a != "deploy@prod" {
		t.Errorf("default = %s", a)
	}
	if a, s, _ := p.ResolveHost("staging"); a != "deploy@staging" || s != "/run/docker.sock" {
		t.Errorf("named = %s %s", a, s)
	}
	if a, _, _ := p.ResolveHost("ssh://x@y"); a != "ssh://x@y" {
		t.Errorf("literal = %s", a)
	}
	if _, _, err := Default().ResolveHost(""); err == nil {
		t.Error("no host should be an error")
	}
}

func TestKeep(t *testing.T) {
	if Default().SnapshotBefore.KeepCount() != DefaultKeep {
		t.Error("default keep")
	}
	p, err := Parse([]byte("snapshot_before:\n  keep: 0\n"))
	if err != nil || p.SnapshotBefore.KeepCount() != 0 {
		t.Errorf("keep 0 means keep all: %v", err)
	}
	if _, err := Parse([]byte("snapshot_before:\n  keep: -1\n")); err == nil {
		t.Error("negative keep must be rejected")
	}
}

func TestApproveInClientIsOptIn(t *testing.T) {
	if Default().MCP.ApproveInClient {
		t.Fatal("approve_in_client must be off by default")
	}
	p, err := Parse([]byte("mcp:\n  approve_in_client: true\n"))
	if err != nil || !p.MCP.ApproveInClient {
		t.Fatalf("parse: %v %+v", err, p)
	}
	if _, err := Parse([]byte("mcp:\n  approve_anything: true\n")); err == nil {
		t.Fatal("unknown mcp key accepted")
	}
}

func TestProxyPorts(t *testing.T) {
	p, err := Parse([]byte("proxy: {http_port: 8080, https_port: 8443}\n"))
	if err != nil || p.Proxy.HTTPPort != 8080 || p.Proxy.HTTPSPort != 8443 {
		t.Fatalf("parse: %v %+v", err, p)
	}
	if _, err := Parse([]byte("proxy: {https_port: 70000}\n")); err == nil {
		t.Fatal("out-of-range port accepted")
	}
}
