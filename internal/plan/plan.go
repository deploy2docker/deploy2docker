// Package plan computes the changes needed to move a server from what is
// running to what the compose file describes.
package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/deploy2docker/deploy2docker/internal/compose"
	"github.com/deploy2docker/deploy2docker/internal/engine"
	"github.com/deploy2docker/deploy2docker/internal/spec"
)

// Kind is the type of an action. Policies are written in terms of kinds.
type Kind string

// Action kinds.
const (
	CreateNetwork   Kind = "create_network"
	CreateVolume    Kind = "create_volume"
	AddService      Kind = "add_service"
	UpdateImage     Kind = "update_image"
	ChangeEnv       Kind = "change_env"
	ChangeConfig    Kind = "change_config"
	RemoveService   Kind = "remove_service"
	RemoveVolume    Kind = "remove_volume"
	RunCommand      Kind = "run_command"
	Restart         Kind = "restart"
	Rollback        Kind = "rollback"
	RestoreSnapshot Kind = "restore_snapshot"
	SetupProxy      Kind = "setup_proxy"
)

// AllKinds lists every action kind, for validation and docs.
var AllKinds = []Kind{CreateNetwork, CreateVolume, AddService, UpdateImage, ChangeEnv, ChangeConfig,
	RemoveService, RemoveVolume, RunCommand, Restart, Rollback, RestoreSnapshot, SetupProxy}

// Action is one step of a plan.
type Action struct {
	Kind    Kind          `json:"kind"`
	Service string        `json:"service,omitempty"`
	Target  string        `json:"target,omitempty"` // volume, network or snapshot name
	Summary string        `json:"summary"`
	Changes []string      `json:"changes,omitempty"`
	Spec    *spec.Service `json:"spec,omitempty"`
	Command []string      `json:"command,omitempty"`
	// Volume is the volume a restore_snapshot action writes to.
	Volume string `json:"volume,omitempty"`
}

// Plan is a reviewed, hashable set of actions.
type Plan struct {
	ID        string    `json:"id"`
	Project   string    `json:"project"`
	Host      string    `json:"host"`
	CreatedAt time.Time `json:"created_at"`
	StateHash string    `json:"state_hash"`
	Actions   []Action  `json:"actions"`
	// Uploads are locally built images copied to the server before the
	// actions run. The local image ID is part of the plan, so a rebuilt
	// image needs a new plan.
	Uploads  []Upload `json:"uploads,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// Upload is an image copied from the deployer's Docker to the server.
type Upload struct {
	Image   string `json:"image"`
	LocalID string `json:"local_id"`
}

// State is what is currently on the server for a project.
type State struct {
	Services map[string]engine.Observed
	Volumes  []string
	Networks []string
	// Proxy is true when the shared Caddy proxy is running on the server.
	Proxy bool
}

// Hash fingerprints the state so apply can detect drift since planning.
func (s State) Hash() string {
	h := sha256.New()
	names := make([]string, 0, len(s.Services))
	for n := range s.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		o := s.Services[n]
		fmt.Fprintf(h, "svc %s %s %s\n", n, o.ContainerID, o.SpecHash)
	}
	for _, v := range s.Volumes {
		fmt.Fprintf(h, "vol %s\n", v)
	}
	for _, n := range s.Networks {
		fmt.Fprintf(h, "net %s\n", n)
	}
	fmt.Fprintf(h, "proxy %t\n", s.Proxy)
	return hex.EncodeToString(h.Sum(nil))
}

// Options tune Compute.
type Options struct {
	// PruneVolumes adds remove_volume actions for project volumes that the
	// compose file no longer declares.
	PruneVolumes bool
}

// Compute diffs the desired project against the observed state.
func Compute(p *compose.Project, st State, host string, o Options) *Plan {
	pl := &Plan{Project: p.Name, Host: host, StateHash: st.Hash(), Warnings: append([]string(nil), p.Warnings...)}

	if !st.Proxy {
		for _, s := range p.Services {
			if len(s.Domains) > 0 {
				pl.Actions = append(pl.Actions, Action{Kind: SetupProxy, Target: spec.ProxyContainer,
					Summary: "set up the shared HTTPS proxy (Caddy) on ports 80 and 443"})
				break
			}
		}
	}
	haveNet := toSet(st.Networks)
	for _, n := range neededNetworks(p) {
		if !haveNet[n] {
			pl.Actions = append(pl.Actions, Action{Kind: CreateNetwork, Target: n, Summary: "create network " + n})
		}
	}
	haveVol := toSet(st.Volumes)
	wantVol := map[string]bool{}
	for _, v := range p.Volumes {
		name := spec.VolumeName(p.Name, v)
		wantVol[name] = true
		if !haveVol[name] {
			pl.Actions = append(pl.Actions, Action{Kind: CreateVolume, Target: name, Summary: "create volume " + name})
		}
	}

	desired := map[string]bool{}
	for _, s := range p.Services {
		s := s
		desired[s.Name] = true
		cur, exists := st.Services[s.Name]
		if !exists {
			pl.Actions = append(pl.Actions, Action{Kind: AddService, Service: s.Name, Spec: &s, Summary: fmt.Sprintf("add %s (%s)", s.Name, s.Image)})
			continue
		}
		if cur.SpecHash == s.Hash() {
			if cur.State != "running" {
				pl.Actions = append(pl.Actions, Action{Kind: Restart, Service: s.Name, Summary: fmt.Sprintf("start %s (currently %s)", s.Name, cur.State)})
			}
			continue
		}
		pl.Actions = append(pl.Actions, changeAction(cur.Spec, s))
	}

	var removed []string
	for name := range st.Services {
		if !desired[name] {
			removed = append(removed, name)
		}
	}
	sort.Strings(removed)
	for _, name := range removed {
		pl.Actions = append(pl.Actions, Action{Kind: RemoveService, Service: name, Summary: "remove " + name + " (no longer in the compose file)"})
	}

	for _, v := range st.Volumes {
		if wantVol[v] {
			continue
		}
		if o.PruneVolumes {
			pl.Actions = append(pl.Actions, Action{Kind: RemoveVolume, Target: v, Summary: "remove volume " + v + " and ALL its data"})
		} else {
			pl.Warnings = append(pl.Warnings, fmt.Sprintf("volume %s is no longer declared; it is kept (plan with --prune-volumes to remove it)", v))
		}
	}
	pl.finish()
	return pl
}

func changeAction(from, to spec.Service) Action {
	fields := from.Diff(to)
	a := Action{Service: to.Name, Spec: &to}
	switch {
	case len(fields) == 1 && fields[0] == "image":
		a.Kind = UpdateImage
		a.Summary = fmt.Sprintf("update %s image %s -> %s", to.Name, from.Image, to.Image)
		a.Changes = []string{"image: " + from.Image + " -> " + to.Image}
	case len(fields) == 1 && fields[0] == "env":
		a.Kind = ChangeEnv
		a.Summary = fmt.Sprintf("change %s environment", to.Name)
	default:
		a.Kind = ChangeConfig
		a.Summary = fmt.Sprintf("change %s (%s)", to.Name, strings.Join(fields, ", "))
	}
	for _, f := range fields {
		switch f {
		case "image":
			if a.Kind != UpdateImage {
				a.Changes = append(a.Changes, "image: "+from.Image+" -> "+to.Image)
			}
		case "env":
			a.Changes = append(a.Changes, "env: "+strings.Join(spec.EnvChanges(from.Env, to.Env), " "))
		default:
			a.Changes = append(a.Changes, f+" changed")
		}
	}
	return a
}

func neededNetworks(p *compose.Project) []string {
	set := map[string]bool{}
	for _, s := range p.Services {
		for _, n := range s.Networks {
			set[n] = true
		}
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func toSet(l []string) map[string]bool {
	m := make(map[string]bool, len(l))
	for _, s := range l {
		m[s] = true
	}
	return m
}

// NewManual builds a plan from explicit actions (run, restart, rollback,
// restore).
func NewManual(project, host string, st State, actions []Action) *Plan {
	pl := &Plan{Project: project, Host: host, StateHash: st.Hash(), Actions: actions}
	pl.finish()
	return pl
}

// Add appends an action and recomputes the plan ID.
func (pl *Plan) Add(a Action) {
	pl.Actions = append(pl.Actions, a)
	pl.finish()
}

// SetUploads records the images to upload and recomputes the plan ID.
func (pl *Plan) SetUploads(u []Upload) {
	pl.Uploads = u
	pl.finish()
}

func (pl *Plan) finish() {
	pl.CreatedAt = time.Now().UTC().Truncate(time.Second)
	h := sha256.New()
	b, _ := json.Marshal(struct {
		Project, Host, StateHash string
		Actions                  []Action
		Uploads                  []Upload `json:",omitempty"`
	}{pl.Project, pl.Host, pl.StateHash, pl.Actions, pl.Uploads})
	h.Write(b)
	pl.ID = hex.EncodeToString(h.Sum(nil))[:12]
}

// Verify recomputes the plan ID from its content, detecting edits to a
// stored plan file.
func (pl *Plan) Verify() error {
	c := *pl
	created := c.CreatedAt
	c.finish()
	c.CreatedAt = created
	if c.ID != pl.ID {
		return fmt.Errorf("plan %s has been modified since it was created", pl.ID)
	}
	return nil
}

// Empty reports whether there is nothing to do.
func (pl *Plan) Empty() bool { return len(pl.Actions) == 0 }

// Redacted returns a copy safe to show to an agent or write to the audit
// log: env values are hashed.
func (pl *Plan) Redacted() *Plan {
	c := *pl
	c.Actions = make([]Action, len(pl.Actions))
	for i, a := range pl.Actions {
		if a.Spec != nil {
			r := a.Spec.Redacted()
			a.Spec = &r
		}
		c.Actions[i] = a
	}
	return &c
}

// Volumes returns the volumes an action may touch, used to decide what to
// snapshot.
func (a Action) Volumes(st State) []string {
	var out []string
	add := func(s *spec.Service) {
		if s == nil {
			return
		}
		for _, m := range s.Mounts {
			if m.Type == spec.MountVolume {
				out = append(out, m.Source)
			}
		}
	}
	switch a.Kind {
	case RemoveVolume:
		out = append(out, a.Target)
	case RestoreSnapshot:
		out = append(out, a.Volume)
	default:
		add(a.Spec)
		if o, ok := st.Services[a.Service]; ok {
			add(&o.Spec)
		}
	}
	return out
}
