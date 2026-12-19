// Package policy decides which plan actions may run automatically, which
// need a human, and which are never allowed.
package policy

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/deploy2docker/deploy2docker/internal/plan"
	"github.com/deploy2docker/deploy2docker/internal/spec"
)

// DefaultFile is the policy file name looked up next to the compose file.
const DefaultFile = "d2d-policy.yaml"

// Decision for an action or a plan. Higher is stricter.
type Decision int

// Decisions.
const (
	Auto Decision = iota
	NeedsApproval
	Deny
)

func (d Decision) String() string {
	switch d {
	case Auto:
		return "auto"
	case NeedsApproval:
		return "needs_approval"
	default:
		return "deny"
	}
}

// MarshalText makes decisions readable in JSON.
func (d Decision) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

// Host is a named deploy target.
type Host struct {
	SSH    string `yaml:"ssh"`
	Socket string `yaml:"socket"`
}

// ProxyConfig configures the shared Caddy proxy.
type ProxyConfig struct {
	// Email is given to Let's Encrypt for certificate notices.
	Email string `yaml:"email"`
	// Image overrides the caddy-docker-proxy image.
	Image string `yaml:"image"`
	// HTTPPort and HTTPSPort are the host ports the proxy publishes (default
	// 80 and 443). Change them when something else, such as a load
	// balancer, forwards to the server.
	HTTPPort  int `yaml:"http_port"`
	HTTPSPort int `yaml:"https_port"`
}

// MCPConfig configures the MCP server.
type MCPConfig struct {
	// ApproveInClient lets a person approve a needs_approval plan from inside
	// the MCP client (an elicitation form in Claude Code and other clients
	// that support it) instead of running d2d approve in a terminal. Off by
	// default. Denied plans can never be approved this way.
	ApproveInClient bool `yaml:"approve_in_client"`
}

// SnapshotRule says which volumes to snapshot before which actions.
type SnapshotRule struct {
	Volumes []string    `yaml:"volumes"`
	On      []plan.Kind `yaml:"on"`
	// Keep is how many snapshots to keep per volume; older ones are deleted
	// after a new one is taken. Unset means DefaultKeep, 0 keeps all.
	Keep *int `yaml:"keep"`
}

// DefaultKeep is the number of snapshots kept per volume by default.
const DefaultKeep = 10

// KeepCount returns the effective retention (0 = keep all).
func (r SnapshotRule) KeepCount() int {
	if r.Keep == nil {
		return DefaultKeep
	}
	return *r.Keep
}

// Policy is the parsed policy file.
type Policy struct {
	Hosts          map[string]Host `yaml:"hosts"`
	DefaultHost    string          `yaml:"default_host"`
	Auto           []plan.Kind     `yaml:"auto"`
	NeedsApproval  []plan.Kind     `yaml:"needs_approval"`
	Deny           []plan.Kind     `yaml:"deny"`
	SnapshotBefore SnapshotRule    `yaml:"snapshot_before"`
	Proxy          ProxyConfig     `yaml:"proxy"`
	MCP            MCPConfig       `yaml:"mcp"`

	// Source is the file the policy was loaded from, or "built-in default".
	Source string `yaml:"-"`
}

// Default is used when there is no policy file.
func Default() *Policy {
	return &Policy{
		Auto:          []plan.Kind{plan.CreateNetwork, plan.CreateVolume, plan.UpdateImage, plan.Restart, plan.Rollback},
		NeedsApproval: []plan.Kind{plan.AddService, plan.ChangeEnv, plan.ChangeConfig, plan.RemoveService, plan.RunCommand, plan.RestoreSnapshot, plan.SetupProxy},
		Deny:          []plan.Kind{plan.RemoveVolume},
		SnapshotBefore: SnapshotRule{
			Volumes: []string{"*"},
			On:      []plan.Kind{plan.ChangeConfig, plan.RemoveService, plan.RunCommand, plan.RestoreSnapshot},
		},
		Source: "built-in default",
	}
}

// Load reads a policy file. A missing file yields the default policy.
func Load(path string) (*Policy, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Default(), nil
	}
	if err != nil {
		return nil, err
	}
	p, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	p.Source = path
	return p, nil
}

// Parse parses and validates policy YAML.
func Parse(data []byte) (*Policy, error) {
	var p Policy
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("invalid policy: %w", err)
	}
	if err := p.validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

func (p *Policy) validate() error {
	for _, port := range []int{p.Proxy.HTTPPort, p.Proxy.HTTPSPort} {
		if port < 0 || port > 65535 {
			return fmt.Errorf("invalid policy: proxy port %d is out of range", port)
		}
	}
	known := map[plan.Kind]bool{}
	for _, k := range plan.AllKinds {
		known[k] = true
	}
	check := func(field string, kinds []plan.Kind) error {
		for _, k := range kinds {
			if !known[k] {
				return fmt.Errorf("%s: unknown action %q (known: %s)", field, k, kindList())
			}
		}
		return nil
	}
	for field, kinds := range map[string][]plan.Kind{"auto": p.Auto, "needs_approval": p.NeedsApproval, "deny": p.Deny, "snapshot_before.on": p.SnapshotBefore.On} {
		if err := check(field, kinds); err != nil {
			return err
		}
	}
	if p.SnapshotBefore.Keep != nil && *p.SnapshotBefore.Keep < 0 {
		return fmt.Errorf("snapshot_before.keep must be 0 (keep all) or more")
	}
	if p.DefaultHost != "" {
		if _, ok := p.Hosts[p.DefaultHost]; !ok {
			return fmt.Errorf("default_host %q is not defined under hosts", p.DefaultHost)
		}
	}
	for name, h := range p.Hosts {
		if h.SSH == "" {
			return fmt.Errorf("hosts.%s: ssh is required", name)
		}
	}
	return nil
}

func kindList() string {
	s := make([]string, len(plan.AllKinds))
	for i, k := range plan.AllKinds {
		s[i] = string(k)
	}
	return strings.Join(s, ", ")
}

// Decide returns the decision for one action kind. Unlisted kinds need
// approval; when a kind is listed more than once, the strictest list wins.
func (p *Policy) Decide(k plan.Kind) Decision {
	if contains(p.Deny, k) {
		return Deny
	}
	if contains(p.NeedsApproval, k) {
		return NeedsApproval
	}
	if contains(p.Auto, k) {
		return Auto
	}
	return NeedsApproval
}

// Verdict is the policy outcome for a whole plan.
type Verdict struct {
	Decision Decision         `json:"decision"`
	Actions  []ActionDecision `json:"actions"`
	Reasons  []string         `json:"reasons,omitempty"`
	Snapshot []string         `json:"snapshot,omitempty"` // docker volume names to snapshot
}

// ActionDecision is the decision for one action.
type ActionDecision struct {
	Index    int       `json:"index"`
	Kind     plan.Kind `json:"kind"`
	Decision Decision  `json:"decision"`
}

// Evaluate classifies every action of a plan and lists the volumes that must
// be snapshotted before it runs.
func (p *Policy) Evaluate(pl *plan.Plan, st plan.State) Verdict {
	v := Verdict{Decision: Auto}
	for i, a := range pl.Actions {
		d := p.Decide(a.Kind)
		v.Actions = append(v.Actions, ActionDecision{Index: i, Kind: a.Kind, Decision: d})
		if d > v.Decision {
			v.Decision = d
		}
		if d != Auto {
			v.Reasons = append(v.Reasons, fmt.Sprintf("%s: %s (%s)", d, a.Summary, a.Kind))
		}
	}
	v.Snapshot = p.snapshotVolumes(pl, st)
	return v
}

func (p *Policy) snapshotVolumes(pl *plan.Plan, st plan.State) []string {
	want := map[string]bool{}
	all := false
	for _, v := range p.SnapshotBefore.Volumes {
		if v == "*" {
			all = true
			continue
		}
		want[spec.VolumeName(pl.Project, v)] = true
	}
	existing := map[string]bool{}
	for _, v := range st.Volumes {
		existing[v] = true
	}
	set := map[string]bool{}
	for _, a := range pl.Actions {
		if !contains(p.SnapshotBefore.On, a.Kind) {
			continue
		}
		for _, vol := range a.Volumes(st) {
			if existing[vol] && (all || want[vol]) {
				set[vol] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// ResolveHost picks the deploy target: an explicit flag wins (either a host
// name from the policy or an address), then default_host, then the only
// host defined.
func (p *Policy) ResolveHost(flag string) (addr, socket string, err error) {
	if flag != "" {
		if h, ok := p.Hosts[flag]; ok {
			return h.SSH, h.Socket, nil
		}
		return flag, "", nil
	}
	if p.DefaultHost != "" {
		h := p.Hosts[p.DefaultHost]
		return h.SSH, h.Socket, nil
	}
	if len(p.Hosts) == 1 {
		for _, h := range p.Hosts {
			return h.SSH, h.Socket, nil
		}
	}
	if len(p.Hosts) > 1 {
		return "", "", fmt.Errorf("several hosts are defined; pick one with --host")
	}
	return "", "", fmt.Errorf("no host given: pass --host, set D2D_HOST, or add hosts: to %s", DefaultFile)
}

func contains(l []plan.Kind, k plan.Kind) bool {
	for _, x := range l {
		if x == k {
			return true
		}
	}
	return false
}
