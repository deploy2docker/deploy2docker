package plan

import (
	"strings"
	"testing"

	"github.com/deploy2docker/deploy2docker/internal/compose"
	"github.com/deploy2docker/deploy2docker/internal/engine"
)

const base = `
name: app
services:
  web:
    image: nginx:1
    environment: {TOKEN: secret}
  db:
    image: postgres:16
    volumes: ["pgdata:/var/lib/postgresql/data"]
volumes:
  pgdata: {}
`

func load(t *testing.T, src string) *compose.Project {
	t.Helper()
	p, err := compose.Parse([]byte(src), "app", func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// running builds a State where every service of p is deployed as described.
func running(p *compose.Project) State {
	st := State{Services: map[string]engine.Observed{}, Volumes: []string{"app_pgdata"}, Networks: []string{"app_default"}}
	for _, s := range p.Services {
		st.Services[s.Name] = engine.Observed{ContainerID: "id-" + s.Name, State: "running", Spec: s, SpecHash: s.Hash()}
	}
	return st
}

func kinds(pl *Plan) string {
	var k []string
	for _, a := range pl.Actions {
		k = append(k, string(a.Kind)+":"+a.Service+a.Target)
	}
	return strings.Join(k, " ")
}

func TestComputeFresh(t *testing.T) {
	p := load(t, base)
	pl := Compute(p, State{Services: map[string]engine.Observed{}}, "h", Options{})
	want := "create_network:app_default create_volume:app_pgdata add_service:db add_service:web"
	if got := kinds(pl); got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}
	if len(pl.ID) != 12 {
		t.Errorf("id = %q", pl.ID)
	}
}

func TestComputeNoChanges(t *testing.T) {
	p := load(t, base)
	if pl := Compute(p, running(p), "h", Options{}); !pl.Empty() {
		t.Fatalf("expected empty plan, got %s", kinds(pl))
	}
}

func TestComputeClassifiesChanges(t *testing.T) {
	p := load(t, base)
	st := running(p)
	cases := map[string]string{
		"image:":         strings.Replace(base, "nginx:1", "nginx:2", 1),
		"change_env:":    strings.Replace(base, "TOKEN: secret", "TOKEN: other", 1),
		"change_config:": strings.Replace(base, "image: nginx:1\n", "image: nginx:2\n    command: [x]\n", 1),
	}
	for want, src := range cases {
		pl := Compute(load(t, src), st, "h", Options{})
		if len(pl.Actions) != 1 {
			t.Fatalf("%s: got %s", want, kinds(pl))
		}
		k := string(pl.Actions[0].Kind) + ":"
		if want == "image:" {
			want = "update_image:"
		}
		if k != want {
			t.Errorf("got %s want %s", k, want)
		}
	}
}

func TestEnvValuesNeverInRedactedPlan(t *testing.T) {
	p := load(t, base)
	st := running(p)
	pl := Compute(load(t, strings.Replace(base, "TOKEN: secret", "TOKEN: topsecret", 1)), st, "h", Options{})
	r := pl.Redacted()
	for _, a := range r.Actions {
		for _, c := range a.Changes {
			if strings.Contains(c, "topsecret") {
				t.Errorf("change leaks value: %s", c)
			}
		}
		if a.Spec != nil && strings.Contains(a.Spec.Env["TOKEN"], "topsecret") {
			t.Error("redacted spec leaks value")
		}
	}
	if pl.Actions[0].Spec.Env["TOKEN"] != "topsecret" {
		t.Error("the stored plan must keep the real value to apply it")
	}
	if r.Actions[0].Changes[0] != "env: ~TOKEN" {
		t.Errorf("changes = %v", r.Actions[0].Changes)
	}
}

func TestRemovals(t *testing.T) {
	p := load(t, base)
	st := running(p)
	st.Volumes = append(st.Volumes, "app_old")
	only := load(t, "name: app\nservices:\n  web:\n    image: nginx:1\n    environment: {TOKEN: secret}\nvolumes:\n  pgdata: {}\n")
	pl := Compute(only, st, "h", Options{})
	if got := kinds(pl); got != "remove_service:db" {
		t.Errorf("got %s", got)
	}
	if len(pl.Warnings) != 1 || !strings.Contains(pl.Warnings[0], "app_old") {
		t.Errorf("warnings = %v", pl.Warnings)
	}
	pl = Compute(only, st, "h", Options{PruneVolumes: true})
	if got := kinds(pl); got != "remove_service:db remove_volume:app_old" {
		t.Errorf("got %s", got)
	}
}

func TestStoppedServiceIsRestarted(t *testing.T) {
	p := load(t, base)
	st := running(p)
	o := st.Services["web"]
	o.State = "exited"
	st.Services["web"] = o
	if got := kinds(Compute(p, st, "h", Options{})); got != "restart:web" {
		t.Errorf("got %s", got)
	}
}

func TestPlanIDTracksStateAndContent(t *testing.T) {
	p := load(t, base)
	empty := State{Services: map[string]engine.Observed{}}
	a := Compute(p, empty, "h", Options{})
	b := Compute(p, empty, "h", Options{})
	if a.ID != b.ID {
		t.Error("same inputs should give the same id")
	}
	c := Compute(p, empty, "other-host", Options{})
	if a.ID == c.ID {
		t.Error("host must change the id")
	}
	if err := a.Verify(); err != nil {
		t.Error(err)
	}
	a.Actions[0].Target = "tampered"
	if err := a.Verify(); err == nil {
		t.Error("tampering must be detected")
	}
}

func TestStateHash(t *testing.T) {
	p := load(t, base)
	s1 := running(p)
	s2 := running(p)
	if s1.Hash() != s2.Hash() {
		t.Fatal("unstable hash")
	}
	o := s2.Services["web"]
	o.ContainerID = "new"
	s2.Services["web"] = o
	if s1.Hash() == s2.Hash() {
		t.Error("container change must change the hash")
	}
}

func TestUploadsArePartOfThePlanID(t *testing.T) {
	p := load(t, base)
	empty := State{Services: map[string]engine.Observed{}}
	a := Compute(p, empty, "h", Options{})
	id := a.ID
	a.SetUploads([]Upload{{Image: "app:dev", LocalID: "sha256:1"}})
	if a.ID == id {
		t.Error("uploads must change the plan id")
	}
	if err := a.Verify(); err != nil {
		t.Error(err)
	}
	a.Uploads[0].LocalID = "sha256:2"
	if err := a.Verify(); err == nil {
		t.Error("a changed upload must be detected")
	}
	b := Compute(p, empty, "h", Options{})
	b.Add(Action{Kind: Restart, Service: "web"})
	if b.ID == id || b.Verify() != nil {
		t.Error("Add must recompute the id")
	}
}

const withDomain = `
name: app
services:
  web:
    image: nginx:1
    x-d2d: {domain: app.example.com, port: 80}
`

func TestProxySetupPlannedOnce(t *testing.T) {
	p := load(t, withDomain)
	pl := Compute(p, State{Services: map[string]engine.Observed{}}, "h", Options{})
	if got := kinds(pl); !strings.HasPrefix(got, "setup_proxy:d2d-proxy ") {
		t.Fatalf("got %s", got)
	}
	st := running(p)
	st.Proxy = true
	if pl := Compute(p, st, "h", Options{}); !pl.Empty() {
		t.Fatalf("expected empty plan with proxy running, got %s", kinds(pl))
	}
	st.Proxy = false
	if got := kinds(Compute(p, st, "h", Options{})); got != "setup_proxy:d2d-proxy" {
		t.Fatalf("proxy gone: got %s", got)
	}
	if pl := Compute(load(t, base), State{Services: map[string]engine.Observed{}}, "h", Options{}); strings.Contains(kinds(pl), "setup_proxy") {
		t.Fatal("setup_proxy planned without any domains")
	}
}

func TestDomainChangeIsConfigChange(t *testing.T) {
	p := load(t, withDomain)
	st := running(p)
	st.Proxy = true
	p2 := load(t, strings.Replace(withDomain, "app.example.com", "new.example.com", 1))
	if got := kinds(Compute(p2, st, "h", Options{})); got != "change_config:web" {
		t.Fatalf("got %s", got)
	}
}

func TestProxyIsPartOfStateHash(t *testing.T) {
	a := State{Services: map[string]engine.Observed{}}
	b := a
	b.Proxy = true
	if a.Hash() == b.Hash() {
		t.Fatal("proxy state not hashed")
	}
}
