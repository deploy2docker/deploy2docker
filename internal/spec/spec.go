// Package spec holds the normalized description of a service that
// deploy2docker compares against what is running.
package spec

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Label keys written on every managed object.
const (
	LabelProject      = "d2d.project"
	LabelService      = "d2d.service"
	LabelSpec         = "d2d.spec"
	LabelSpecHash     = "d2d.spec-hash"
	LabelPreviousSpec = "d2d.previous-spec"
	LabelImagePin     = "d2d.image-pin"
	LabelPreviousPin  = "d2d.previous-image-pin"
	LabelSnapshot     = "d2d.snapshot"
	LabelSnapSource   = "d2d.snapshot.source"
	LabelSnapCreated  = "d2d.snapshot.created"
	LabelSnapPlan     = "d2d.snapshot.plan"
)

// Service is the desired (or observed) state of one service.
type Service struct {
	Name       string            `json:"name"`
	Image      string            `json:"image"`
	Command    []string          `json:"command,omitempty"`
	Entrypoint []string          `json:"entrypoint,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Ports      []Port            `json:"ports,omitempty"`
	Mounts     []Mount           `json:"mounts,omitempty"`
	Networks   []string          `json:"networks,omitempty"`
	Restart    string            `json:"restart,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	Health     *Health           `json:"health,omitempty"`
	// Domains are served by the shared Caddy proxy, forwarding to ProxyPort.
	Domains   []string `json:"domains,omitempty"`
	ProxyPort string   `json:"proxy_port,omitempty"`
}

// Proxy names shared by every project on a server.
const (
	ProxyContainer    = "d2d-proxy"
	ProxyNetwork      = "d2d-proxy"
	ProxyVolume       = "d2d-proxy-data"
	LabelProxy        = "d2d.proxy"
	DefaultProxyImage = "lucaslorentz/caddy-docker-proxy:2.13-alpine"
)

// HostPorts reports whether any port is published on the host.
func (s Service) HostPorts() bool {
	for _, p := range s.Ports {
		if p.Host != "" {
			return true
		}
	}
	return false
}

// Health is a container healthcheck. A Test of ["NONE"] disables the
// image's own healthcheck.
type Health struct {
	Test        []string      `json:"test"`
	Interval    time.Duration `json:"interval,omitempty"`
	Timeout     time.Duration `json:"timeout,omitempty"`
	StartPeriod time.Duration `json:"start_period,omitempty"`
	Retries     int           `json:"retries,omitempty"`
}

// Disabled reports whether the healthcheck turns checks off.
func (h *Health) Disabled() bool { return h != nil && len(h.Test) > 0 && h.Test[0] == "NONE" }

// Port publishes a container port on the host.
type Port struct {
	HostIP    string `json:"host_ip,omitempty"`
	Host      string `json:"host,omitempty"`
	Container string `json:"container"`
	Proto     string `json:"proto"`
}

// Mount types.
const (
	MountVolume = "volume"
	MountBind   = "bind"
)

// Mount attaches a volume or host path.
type Mount struct {
	Type     string `json:"type"`
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// Hash returns a stable hash of the spec.
func (s Service) Hash() string {
	b, _ := json.Marshal(s.normalized())
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (s Service) normalized() Service {
	if len(s.Env) == 0 {
		s.Env = nil
	}
	if len(s.Labels) == 0 {
		s.Labels = nil
	}
	if len(s.Command) == 0 {
		s.Command = nil
	}
	if len(s.Entrypoint) == 0 {
		s.Entrypoint = nil
	}
	if len(s.Domains) == 0 {
		s.Domains = nil
	}
	return s
}

// Equal reports whether two specs describe the same container.
func (s Service) Equal(o Service) bool { return s.Hash() == o.Hash() }

// Diff names the fields that differ between two specs.
func (s Service) Diff(o Service) []string {
	a, b := s.normalized(), o.normalized()
	var out []string
	if a.Image != b.Image {
		out = append(out, "image")
	}
	if !reflect.DeepEqual(a.Command, b.Command) {
		out = append(out, "command")
	}
	if !reflect.DeepEqual(a.Entrypoint, b.Entrypoint) {
		out = append(out, "entrypoint")
	}
	if !reflect.DeepEqual(a.Env, b.Env) {
		out = append(out, "env")
	}
	if !reflect.DeepEqual(a.Ports, b.Ports) {
		out = append(out, "ports")
	}
	if !reflect.DeepEqual(a.Mounts, b.Mounts) {
		out = append(out, "mounts")
	}
	if !reflect.DeepEqual(a.Networks, b.Networks) {
		out = append(out, "networks")
	}
	if a.Restart != b.Restart {
		out = append(out, "restart")
	}
	if !reflect.DeepEqual(a.Labels, b.Labels) {
		out = append(out, "labels")
	}
	if !reflect.DeepEqual(a.Health, b.Health) {
		out = append(out, "healthcheck")
	}
	if !reflect.DeepEqual(a.Domains, b.Domains) || a.ProxyPort != b.ProxyPort {
		out = append(out, "domains")
	}
	return out
}

// EnvChanges describes env keys added, removed or changed between two specs,
// without revealing values.
func EnvChanges(from, to map[string]string) []string {
	keys := map[string]bool{}
	for k := range from {
		keys[k] = true
	}
	for k := range to {
		keys[k] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	var out []string
	for _, k := range sorted {
		a, inA := from[k]
		b, inB := to[k]
		switch {
		case !inA:
			out = append(out, "+"+k)
		case !inB:
			out = append(out, "-"+k)
		case a != b:
			out = append(out, "~"+k)
		}
	}
	return out
}

// Redacted returns a copy with env values replaced by a short hash, so plans
// and audit entries never contain secrets.
func (s Service) Redacted() Service {
	c := s
	if len(s.Env) > 0 {
		c.Env = make(map[string]string, len(s.Env))
		for k, v := range s.Env {
			sum := sha256.Sum256([]byte(v))
			c.Env[k] = "sha256:" + hex.EncodeToString(sum[:4])
		}
	}
	return c
}

// VolumeName is the Docker name of a project volume.
func VolumeName(project, volume string) string { return project + "_" + volume }

// NetworkName is the Docker name of a project network.
func NetworkName(project, network string) string { return project + "_" + network }

// PinRepo is the server-local repository that keeps the exact images a
// service runs and ran, so rollback works even after a tag was reused.
func PinRepo(project, service string) string {
	return "d2d-keep/" + project + "-" + service
}

// PinRef is the pin tag for one image ID.
func PinRef(project, service, imageID string) string {
	id := strings.TrimPrefix(imageID, "sha256:")
	if len(id) > 12 {
		id = id[:12]
	}
	return PinRepo(project, service) + ":" + id
}

// ContainerName is the Docker name of a service container.
func ContainerName(project, service string) string { return project + "-" + service }

// UpstreamAlias is the DNS name on the proxy network shared by every
// running release of a proxied service.
func UpstreamAlias(project, service string) string {
	return "d2d-upstream-" + project + "-" + service
}

// ParsePort parses compose short port syntax:
// "80", "8080:80", "127.0.0.1:8080:80", "8080:80/udp", "8000-8001:8000-8001".
func ParsePort(s string) ([]Port, error) {
	proto := "tcp"
	body := s
	if i := strings.LastIndex(s, "/"); i >= 0 {
		proto = s[i+1:]
		body = s[:i]
	}
	if proto != "tcp" && proto != "udp" && proto != "sctp" {
		return nil, fmt.Errorf("port %q: unknown protocol %q", s, proto)
	}
	var hostIP, host, ctr string
	// IPv6 host IPs are written in brackets: [::1]:8080:80
	if strings.HasPrefix(body, "[") {
		end := strings.Index(body, "]")
		if end < 0 {
			return nil, fmt.Errorf("port %q: unterminated IPv6 address", s)
		}
		hostIP = body[1:end]
		body = strings.TrimPrefix(body[end+1:], ":")
	}
	parts := strings.Split(body, ":")
	switch len(parts) {
	case 1:
		ctr = parts[0]
	case 2:
		host, ctr = parts[0], parts[1]
	case 3:
		if hostIP != "" {
			return nil, fmt.Errorf("port %q: invalid format", s)
		}
		hostIP, host, ctr = parts[0], parts[1], parts[2]
	default:
		return nil, fmt.Errorf("port %q: invalid format", s)
	}
	cLo, cHi, err := portRange(ctr)
	if err != nil {
		return nil, fmt.Errorf("port %q: %w", s, err)
	}
	if host == "" {
		var out []Port
		for p := cLo; p <= cHi; p++ {
			out = append(out, Port{HostIP: hostIP, Container: strconv.Itoa(p), Proto: proto})
		}
		return out, nil
	}
	hLo, hHi, err := portRange(host)
	if err != nil {
		return nil, fmt.Errorf("port %q: %w", s, err)
	}
	if hHi-hLo != cHi-cLo {
		return nil, fmt.Errorf("port %q: host and container ranges differ in size", s)
	}
	var out []Port
	for i := 0; i <= cHi-cLo; i++ {
		out = append(out, Port{HostIP: hostIP, Host: strconv.Itoa(hLo + i), Container: strconv.Itoa(cLo + i), Proto: proto})
	}
	return out, nil
}

func portRange(s string) (int, int, error) {
	lo, hi, isRange := strings.Cut(s, "-")
	a, err := strconv.Atoi(lo)
	if err != nil || a < 1 || a > 65535 {
		return 0, 0, fmt.Errorf("invalid port %q", s)
	}
	if !isRange {
		return a, a, nil
	}
	b, err := strconv.Atoi(hi)
	if err != nil || b < a || b > 65535 {
		return 0, 0, fmt.Errorf("invalid port range %q", s)
	}
	return a, b, nil
}

// ParseMount parses compose short volume syntax: "name:/path[:ro]",
// "./dir:/path", "/abs:/path:ro". Anonymous volumes are not supported.
func ParseMount(s string) (Mount, error) {
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return Mount{}, fmt.Errorf("volume %q: use source:target[:ro]", s)
	}
	m := Mount{Source: parts[0], Target: parts[1]}
	if len(parts) == 3 {
		switch parts[2] {
		case "ro":
			m.ReadOnly = true
		case "rw":
		default:
			return Mount{}, fmt.Errorf("volume %q: unsupported mode %q", s, parts[2])
		}
	}
	if !strings.HasPrefix(m.Target, "/") {
		return Mount{}, fmt.Errorf("volume %q: target must be an absolute path", s)
	}
	switch {
	case strings.HasPrefix(m.Source, "/"):
		m.Type = MountBind
	case strings.HasPrefix(m.Source, ".") || strings.HasPrefix(m.Source, "~"):
		return Mount{}, fmt.Errorf("volume %q: relative bind mounts refer to your machine, not the server; use an absolute server path or a named volume", s)
	default:
		m.Type = MountVolume
	}
	return m, nil
}
