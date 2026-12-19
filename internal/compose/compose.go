// Package compose reads the subset of the Compose file format that
// deploy2docker supports and turns it into normalized service specs.
package compose

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/deploy2docker/deploy2docker/internal/spec"
)

// DefaultFiles are the file names looked up when no file is given.
var DefaultFiles = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}

// unsupported lists service keys that would silently change behaviour if
// ignored, so they are rejected instead.
var unsupported = map[string]string{
	"build":   "build the image locally or in CI, then reference it with image:",
	"deploy":  "swarm deploy settings are not supported",
	"secrets": "use environment variables instead",
	"configs": "mount files with volumes instead",
	"extends": "inline the service definition",
}

// ignored lists keys that are accepted but have no effect, so a warning is
// returned for them.
var ignored = map[string]bool{
	"depends_on":     true,
	"container_name": true,
	"logging":        true,
}

type rawFile struct {
	Name     string                `yaml:"name"`
	Services map[string]yaml.Node  `yaml:"services"`
	Volumes  map[string]*yaml.Node `yaml:"volumes"`
	Networks map[string]*yaml.Node `yaml:"networks"`
}

type rawService struct {
	Image       string     `yaml:"image"`
	Command     stringList `yaml:"command"`
	Entrypoint  stringList `yaml:"entrypoint"`
	Environment listOrMap  `yaml:"environment"`
	Ports       []string   `yaml:"ports"`
	Volumes     []string   `yaml:"volumes"`
	Networks    nameList   `yaml:"networks"`
	Restart     string     `yaml:"restart"`
	Labels      listOrMap  `yaml:"labels"`
	Healthcheck *rawHealth `yaml:"healthcheck"`
	Expose      nameOrList `yaml:"expose"`
	D2D         *rawD2D    `yaml:"x-d2d"`
}

// rawD2D holds deploy2docker's own settings for a service.
type rawD2D struct {
	Domain nameOrList `yaml:"domain"`
	Port   int        `yaml:"port"`
}

// nameOrList accepts a string or a list of strings.
type nameOrList []string

func (l *nameOrList) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		*l = []string{n.Value}
		return nil
	case yaml.SequenceNode:
		var s []string
		if err := n.Decode(&s); err != nil {
			return err
		}
		*l = s
		return nil
	}
	return fmt.Errorf("line %d: expected a string or a list", n.Line)
}

var domainRe = regexp.MustCompile(`^(https?://)?(\*\.)?[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*(:[0-9]+)?$`)

func applyD2D(s *spec.Service, x *rawD2D, expose []string) error {
	if x == nil || len(x.Domain) == 0 {
		if x != nil && x.Port != 0 {
			return fmt.Errorf("x-d2d.port needs x-d2d.domain")
		}
		return nil
	}
	for _, d := range x.Domain {
		d = strings.ToLower(strings.TrimSpace(d))
		if !domainRe.MatchString(d) {
			return fmt.Errorf("x-d2d.domain %q is not a valid host name", d)
		}
		s.Domains = append(s.Domains, d)
	}
	sort.Strings(s.Domains)
	switch {
	case x.Port > 0 && x.Port <= 65535:
		s.ProxyPort = strconv.Itoa(x.Port)
	case x.Port != 0:
		return fmt.Errorf("x-d2d.port %d is not a valid port", x.Port)
	case len(expose) > 0:
		port := strings.SplitN(expose[0], "/", 2)[0]
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("expose %q is not a valid port", expose[0])
		}
		s.ProxyPort = port
	case len(s.Ports) > 0:
		s.ProxyPort = s.Ports[0].Container
	default:
		return fmt.Errorf("x-d2d.port is required: the container port to send traffic to")
	}
	return nil
}

type rawHealth struct {
	Test        healthTest `yaml:"test"`
	Interval    string     `yaml:"interval"`
	Timeout     string     `yaml:"timeout"`
	StartPeriod string     `yaml:"start_period"`
	Retries     int        `yaml:"retries"`
	Disable     bool       `yaml:"disable"`
}

// healthTest accepts a string (run with the shell) or an exec-form list.
type healthTest []string

func (h *healthTest) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		*h = []string{"CMD-SHELL", n.Value}
		return nil
	case yaml.SequenceNode:
		var l []string
		if err := n.Decode(&l); err != nil {
			return err
		}
		*h = l
		return nil
	}
	return fmt.Errorf("line %d: healthcheck test must be a string or a list", n.Line)
}

func toHealth(r *rawHealth) (*spec.Health, error) {
	if r == nil {
		return nil, nil
	}
	if r.Disable {
		return &spec.Health{Test: []string{"NONE"}}, nil
	}
	if len(r.Test) == 0 {
		return nil, fmt.Errorf("healthcheck: test is required")
	}
	switch r.Test[0] {
	case "CMD", "CMD-SHELL", "NONE":
	default:
		return nil, fmt.Errorf("healthcheck: a test list must start with CMD, CMD-SHELL or NONE")
	}
	h := &spec.Health{Test: r.Test, Retries: r.Retries}
	for _, d := range []struct {
		in  string
		out *time.Duration
	}{{r.Interval, &h.Interval}, {r.Timeout, &h.Timeout}, {r.StartPeriod, &h.StartPeriod}} {
		if d.in == "" {
			continue
		}
		v, err := time.ParseDuration(d.in)
		if err != nil || v < 0 {
			return nil, fmt.Errorf("healthcheck: invalid duration %q", d.in)
		}
		*d.out = v
	}
	return h, nil
}

// Project is a parsed compose file.
type Project struct {
	Name     string
	Services []spec.Service // sorted by name
	Volumes  []string       // declared named volumes (compose names)
	Networks []string       // declared networks (compose names)
	Warnings []string
}

// Find returns the first default compose file that exists in dir.
func Find(dir string) (string, error) {
	for _, f := range DefaultFiles {
		p := filepath.Join(dir, f)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("no compose file found in %s (looked for %s)", dir, strings.Join(DefaultFiles, ", "))
}

// Load reads and parses a compose file. Variables like ${VAR} and
// ${VAR:-default} are expanded from the given lookup function.
func Load(path string, lookup func(string) (string, bool)) (*Project, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	abs, _ := filepath.Abs(path)
	return Parse(data, filepath.Base(filepath.Dir(abs)), lookup)
}

var projectNameRe = regexp.MustCompile(`[^a-z0-9_-]+`)

// NormalizeName turns a directory or project name into a valid project name.
func NormalizeName(n string) string {
	n = strings.ToLower(n)
	n = projectNameRe.ReplaceAllString(n, "")
	return strings.Trim(n, "-_")
}

// Parse parses compose YAML. defaultName is used when the file has no name.
func Parse(data []byte, defaultName string, lookup func(string) (string, bool)) (*Project, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	expanded, err := interpolate(string(data), lookup)
	if err != nil {
		return nil, err
	}
	var raw rawFile
	if err := yaml.Unmarshal([]byte(expanded), &raw); err != nil {
		return nil, fmt.Errorf("invalid compose file: %w", err)
	}
	p := &Project{Name: NormalizeName(raw.Name)}
	if p.Name == "" {
		p.Name = NormalizeName(defaultName)
	}
	if p.Name == "" {
		return nil, fmt.Errorf("could not work out a project name; set name: in the compose file")
	}
	if len(raw.Services) == 0 {
		return nil, fmt.Errorf("compose file has no services")
	}

	for name := range raw.Volumes {
		p.Volumes = append(p.Volumes, name)
	}
	sort.Strings(p.Volumes)
	for name := range raw.Networks {
		p.Networks = append(p.Networks, name)
	}
	sort.Strings(p.Networks)
	declaredVolumes := map[string]bool{}
	for _, v := range p.Volumes {
		declaredVolumes[v] = true
	}

	names := make([]string, 0, len(raw.Services))
	for n := range raw.Services {
		names = append(names, n)
	}
	sort.Strings(names)

	for _, name := range names {
		node := raw.Services[name]
		if err := checkKeys(name, &node, &p.Warnings); err != nil {
			return nil, err
		}
		var rs rawService
		if err := node.Decode(&rs); err != nil {
			return nil, fmt.Errorf("service %s: %w", name, err)
		}
		svc, err := toSpec(p.Name, name, rs, declaredVolumes)
		if err != nil {
			return nil, fmt.Errorf("service %s: %w", name, err)
		}
		p.Services = append(p.Services, svc)
	}
	return p, nil
}

func checkKeys(name string, node *yaml.Node, warnings *[]string) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("service %s must be a mapping", name)
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		if why, bad := unsupported[key]; bad {
			return fmt.Errorf("service %s: %q is not supported: %s", name, key, why)
		}
		if ignored[key] {
			*warnings = append(*warnings, fmt.Sprintf("service %s: %q is ignored", name, key))
		}
	}
	return nil
}

func toSpec(project, name string, rs rawService, declaredVolumes map[string]bool) (spec.Service, error) {
	if rs.Image == "" {
		return spec.Service{}, fmt.Errorf("image: is required")
	}
	s := spec.Service{
		Name:       name,
		Image:      rs.Image,
		Command:    rs.Command,
		Entrypoint: rs.Entrypoint,
		Env:        map[string]string(rs.Environment),
		Labels:     map[string]string(rs.Labels),
		Restart:    rs.Restart,
	}
	health, err := toHealth(rs.Healthcheck)
	if err != nil {
		return s, err
	}
	s.Health = health
	if s.Restart == "" {
		s.Restart = "unless-stopped"
	}
	switch s.Restart {
	case "no", "always", "unless-stopped", "on-failure":
	default:
		if !strings.HasPrefix(s.Restart, "on-failure:") {
			return s, fmt.Errorf("unknown restart policy %q", s.Restart)
		}
	}
	for _, p := range rs.Ports {
		pb, err := spec.ParsePort(p)
		if err != nil {
			return s, err
		}
		s.Ports = append(s.Ports, pb...)
	}
	for _, v := range rs.Volumes {
		m, err := spec.ParseMount(v)
		if err != nil {
			return s, err
		}
		if m.Type == spec.MountVolume {
			if !declaredVolumes[m.Source] {
				return s, fmt.Errorf("volume %q is not declared under top-level volumes:", m.Source)
			}
			m.Source = spec.VolumeName(project, m.Source)
		}
		s.Mounts = append(s.Mounts, m)
	}
	if err := applyD2D(&s, rs.D2D, rs.Expose); err != nil {
		return s, err
	}
	nets := []string(rs.Networks)
	if len(nets) == 0 {
		nets = []string{"default"}
	}
	for _, n := range nets {
		s.Networks = append(s.Networks, spec.NetworkName(project, n))
	}
	sort.Strings(s.Networks)
	return s, nil
}

// stringList accepts either a string (split on spaces) or a list of strings.
type stringList []string

func (s *stringList) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		*s = strings.Fields(n.Value)
		return nil
	case yaml.SequenceNode:
		var l []string
		if err := n.Decode(&l); err != nil {
			return err
		}
		*s = l
		return nil
	}
	return fmt.Errorf("line %d: expected a string or a list", n.Line)
}

// listOrMap accepts KEY=VALUE lists or mappings.
type listOrMap map[string]string

func (m *listOrMap) UnmarshalYAML(n *yaml.Node) error {
	out := map[string]string{}
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			out[n.Content[i].Value] = n.Content[i+1].Value
		}
	case yaml.SequenceNode:
		for _, item := range n.Content {
			k, v, _ := strings.Cut(item.Value, "=")
			out[k] = v
		}
	default:
		return fmt.Errorf("line %d: expected a list or a mapping", n.Line)
	}
	*m = out
	return nil
}

// nameList accepts a list of names or a mapping keyed by name.
type nameList []string

func (l *nameList) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.SequenceNode:
		var s []string
		if err := n.Decode(&s); err != nil {
			return err
		}
		*l = s
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			*l = append(*l, n.Content[i].Value)
		}
	default:
		return fmt.Errorf("line %d: expected a list or a mapping", n.Line)
	}
	return nil
}

var varRe = regexp.MustCompile(`\$\$|\$\{([A-Za-z_][A-Za-z0-9_]*)((:?[-?])([^}]*))?\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

// interpolate expands ${VAR}, ${VAR:-default}, ${VAR-default}, ${VAR:?err},
// ${VAR?err} and $VAR. $$ is a literal $.
func interpolate(in string, lookup func(string) (string, bool)) (string, error) {
	var firstErr error
	out := varRe.ReplaceAllStringFunc(in, func(m string) string {
		if m == "$$" {
			return "$"
		}
		sub := varRe.FindStringSubmatch(m)
		name, op, arg := sub[1], sub[3], sub[4]
		if name == "" {
			name = sub[5]
		}
		val, ok := lookup(name)
		switch op {
		case ":-":
			if !ok || val == "" {
				return arg
			}
		case "-":
			if !ok {
				return arg
			}
		case ":?", "?":
			if !ok || (op == ":?" && val == "") {
				if firstErr == nil {
					msg := arg
					if msg == "" {
						msg = "is required"
					}
					firstErr = fmt.Errorf("variable %s: %s", name, msg)
				}
				return ""
			}
		}
		return val
	})
	return out, firstErr
}
