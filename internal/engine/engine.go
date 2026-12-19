// Package engine talks to a Docker daemon, locally or over SSH, and performs
// the low-level operations that plans are made of.
package engine

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/docker/go-connections/nat"
	"golang.org/x/crypto/ssh"

	"github.com/deploy2docker/deploy2docker/internal/spec"
	"github.com/deploy2docker/deploy2docker/internal/sshconn"
)

// DefaultHelperImage runs snapshot copies on the server.
const DefaultHelperImage = "alpine:3.20"

// Engine wraps a Docker client.
type Engine struct {
	cli         *client.Client
	ssh         *ssh.Client
	Host        string
	Log         io.Writer
	HelperImage string
	// StartupWait is how long a new container must stay up before the old
	// one is removed. Containers with a healthcheck wait until healthy instead.
	StartupWait time.Duration
	// ProxyGrace is how long a new proxied container runs next to the old
	// one before the old one is stopped.
	ProxyGrace time.Duration
	// Auth returns the encoded registry credentials for an image, or "".
	Auth func(ctx context.Context, image string) (string, error)
	// preloaded holds image refs uploaded in this session, so they are not
	// pulled over again from a registry.
	preloaded map[string]bool
}

// ConnectOptions configure Connect.
type ConnectOptions struct {
	SSH    sshconn.Options
	Socket string // remote docker socket, default /var/run/docker.sock
}

// Connect opens a Docker client. host is "local", a unix:// or tcp:// Docker
// host, or an SSH address (ssh://user@host, user@host).
func Connect(host string, o ConnectOptions) (*Engine, error) {
	e := &Engine{Host: host, Log: io.Discard, HelperImage: DefaultHelperImage, StartupWait: 3 * time.Second, ProxyGrace: 3 * time.Second}
	var opts []client.Opt
	switch {
	case host == "" || host == "local":
		opts = append(opts, client.FromEnv)
	case strings.HasPrefix(host, "unix://") || strings.HasPrefix(host, "tcp://"):
		opts = append(opts, client.WithHost(host))
	default:
		t, err := sshconn.ParseTarget(host)
		if err != nil {
			return nil, err
		}
		sc, err := sshconn.Dial(t, o.SSH)
		if err != nil {
			return nil, err
		}
		e.ssh = sc
		sock := o.Socket
		if sock == "" {
			sock = "/var/run/docker.sock"
		}
		opts = append(opts,
			client.WithHost("http://docker.d2d"),
			client.WithDialContext(func(ctx context.Context, _, _ string) (net.Conn, error) {
				return sc.Dial("unix", sock)
			}),
		)
	}
	opts = append(opts, client.WithAPIVersionNegotiation())
	cli, err := client.NewClientWithOpts(opts...)
	if err != nil {
		e.Close()
		return nil, err
	}
	e.cli = cli
	return e, nil
}

// Close releases the connection.
func (e *Engine) Close() {
	if e.cli != nil {
		_ = e.cli.Close()
	}
	if e.ssh != nil {
		_ = e.ssh.Close()
	}
}

// Ping checks the daemon is reachable.
func (e *Engine) Ping(ctx context.Context) error {
	_, err := e.cli.Ping(ctx)
	if err != nil {
		return fmt.Errorf("docker on %s is not reachable: %w", e.hostLabel(), err)
	}
	return nil
}

func (e *Engine) hostLabel() string {
	if e.Host == "" {
		return "local"
	}
	return e.Host
}

func (e *Engine) logf(format string, a ...any) { fmt.Fprintf(e.Log, format+"\n", a...) }

// Observed is a running (or stopped) managed service container.
type Observed struct {
	ContainerID string
	Name        string
	State       string
	Status      string
	Spec        spec.Service
	SpecHash    string
	Previous    *spec.Service
	ImageID     string
	// Pin and PreviousPin are server-local tags of the exact image this
	// container runs and the one the container it replaced ran.
	Pin         string
	PreviousPin string
}

// Services returns managed service containers of a project keyed by service.
func (e *Engine) Services(ctx context.Context, project string) (map[string]Observed, error) {
	list, err := e.cli.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters.NewArgs(filters.Arg("label", spec.LabelProject+"="+project), filters.Arg("label", spec.LabelService)),
	})
	if err != nil {
		return nil, err
	}
	out := map[string]Observed{}
	for _, c := range list {
		svc := c.Labels[spec.LabelService]
		name := strings.TrimPrefix(firstOr(c.Names, ""), "/")
		if name != spec.ContainerName(project, svc) {
			// leftovers like "<name>-d2d-old" from an interrupted deploy
			continue
		}
		o := Observed{ContainerID: c.ID, Name: name, State: c.State, Status: c.Status, SpecHash: c.Labels[spec.LabelSpecHash], ImageID: c.ImageID, Pin: c.Labels[spec.LabelImagePin], PreviousPin: c.Labels[spec.LabelPreviousPin]}
		if raw := c.Labels[spec.LabelSpec]; raw != "" {
			if err := json.Unmarshal([]byte(raw), &o.Spec); err != nil {
				return nil, fmt.Errorf("container %s has an unreadable %s label: %w", name, spec.LabelSpec, err)
			}
		}
		if raw := c.Labels[spec.LabelPreviousSpec]; raw != "" {
			var p spec.Service
			if err := json.Unmarshal([]byte(raw), &p); err == nil {
				o.Previous = &p
			}
		}
		out[svc] = o
	}
	return out, nil
}

func firstOr(s []string, d string) string {
	if len(s) > 0 {
		return s[0]
	}
	return d
}

// Volumes returns the names of managed volumes of a project (snapshots excluded).
func (e *Engine) Volumes(ctx context.Context, project string) ([]string, error) {
	resp, err := e.cli.VolumeList(ctx, volume.ListOptions{Filters: filters.NewArgs(filters.Arg("label", spec.LabelProject+"="+project))})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, v := range resp.Volumes {
		if v.Labels[spec.LabelSnapshot] != "" {
			continue
		}
		out = append(out, v.Name)
	}
	sort.Strings(out)
	return out, nil
}

// VolumeExists reports whether a volume exists.
func (e *Engine) VolumeExists(ctx context.Context, name string) (bool, error) {
	_, err := e.cli.VolumeInspect(ctx, name)
	if err == nil {
		return true, nil
	}
	if client.IsErrNotFound(err) {
		return false, nil
	}
	return false, err
}

// Networks returns the names of managed networks of a project.
func (e *Engine) Networks(ctx context.Context, project string) ([]string, error) {
	list, err := e.cli.NetworkList(ctx, network.ListOptions{Filters: filters.NewArgs(filters.Arg("label", spec.LabelProject+"="+project))})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range list {
		out = append(out, n.Name)
	}
	sort.Strings(out)
	return out, nil
}

// CreateNetwork creates a bridge network if it does not exist.
func (e *Engine) CreateNetwork(ctx context.Context, project, name string) error {
	if _, err := e.cli.NetworkInspect(ctx, name, network.InspectOptions{}); err == nil {
		return nil
	}
	_, err := e.cli.NetworkCreate(ctx, name, network.CreateOptions{Driver: "bridge", Labels: map[string]string{spec.LabelProject: project}})
	return err
}

// CreateVolume creates a named volume if it does not exist.
func (e *Engine) CreateVolume(ctx context.Context, project, name string) error {
	if ok, err := e.VolumeExists(ctx, name); err != nil || ok {
		return err
	}
	_, err := e.cli.VolumeCreate(ctx, volume.CreateOptions{Name: name, Labels: map[string]string{spec.LabelProject: project}})
	return err
}

// RemoveVolume deletes a volume.
func (e *Engine) RemoveVolume(ctx context.Context, name string) error {
	return e.cli.VolumeRemove(ctx, name, false)
}

// Pull pulls an image. If the pull fails but the image is already on the
// server (for example pushed with docker pussh), it is used as is.
func (e *Engine) Pull(ctx context.Context, ref string) error {
	if e.preloaded[ref] {
		return nil
	}
	if strings.HasPrefix(ref, "sha256:") || strings.HasPrefix(ref, "d2d-keep/") {
		// a server-local image kept for rollback: it must be on the server
		if _, err := e.cli.ImageInspect(ctx, ref); err != nil {
			return fmt.Errorf("image %s is no longer on the server", ref)
		}
		return nil
	}
	opts := image.PullOptions{}
	if e.Auth != nil {
		enc, err := e.Auth(ctx, ref)
		if err != nil {
			e.logf("  warning: could not read registry credentials for %s: %v", ref, err)
		}
		opts.RegistryAuth = enc
	}
	rc, err := e.cli.ImagePull(ctx, ref, opts)
	if err == nil {
		_, err = io.Copy(io.Discard, rc)
		_ = rc.Close()
	}
	if err == nil {
		return nil
	}
	if _, ierr := e.cli.ImageInspect(ctx, ref); ierr == nil {
		e.logf("  pull of %s failed (%v); using the image already on the server", ref, err)
		return nil
	}
	return fmt.Errorf("pull %s: %w", ref, err)
}

func (e *Engine) createContainer(ctx context.Context, project, name string, s spec.Service, previous *spec.Service, pin, previousPin string, cmdOverride []string, oneOff bool) (string, error) {
	specJSON, _ := json.Marshal(s)
	labels := map[string]string{}
	for k, v := range s.Labels {
		labels[k] = v
	}
	labels[spec.LabelProject] = project
	if !oneOff {
		labels[spec.LabelService] = s.Name
		labels[spec.LabelSpec] = string(specJSON)
		labels[spec.LabelSpecHash] = s.Hash()
		if previous != nil {
			prevJSON, _ := json.Marshal(previous)
			labels[spec.LabelPreviousSpec] = string(prevJSON)
		}
		if pin != "" {
			labels[spec.LabelImagePin] = pin
		}
		if previousPin != "" {
			labels[spec.LabelPreviousPin] = previousPin
		}
	}
	if len(s.Domains) > 0 && !oneOff {
		labels["caddy"] = strings.Join(s.Domains, ", ")
		// The upstream is a DNS alias that every release of the service
		// shares on the proxy network. The proxy config is therefore the
		// same before, during and after a release, so Caddy never reloads
		// for one; each new connection resolves the alias, and Go's dialer
		// moves on to the next address when one refuses.
		labels["caddy.reverse_proxy"] = spec.UpstreamAlias(project, s.Name) + ":" + s.ProxyPort
		// keep retrying while a release is being swapped
		labels["caddy.reverse_proxy.lb_try_duration"] = "5s"
	}
	env := make([]string, 0, len(s.Env))
	for k, v := range s.Env {
		env = append(env, k+"="+v)
	}
	sort.Strings(env)

	exposed := nat.PortSet{}
	bindings := nat.PortMap{}
	if !oneOff {
		for _, p := range s.Ports {
			port := nat.Port(p.Container + "/" + p.Proto)
			exposed[port] = struct{}{}
			bindings[port] = append(bindings[port], nat.PortBinding{HostIP: p.HostIP, HostPort: p.Host})
		}
	}
	var mounts []mount.Mount
	for _, m := range s.Mounts {
		t := mount.TypeVolume
		if m.Type == spec.MountBind {
			t = mount.TypeBind
		}
		mounts = append(mounts, mount.Mount{Type: t, Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	cfg := &container.Config{
		Image:        s.Image,
		Env:          env,
		Labels:       labels,
		ExposedPorts: exposed,
	}
	if len(cmdOverride) > 0 {
		cfg.Cmd = cmdOverride
	} else if len(s.Command) > 0 {
		cfg.Cmd = s.Command
	}
	if len(s.Entrypoint) > 0 {
		cfg.Entrypoint = s.Entrypoint
	}
	if s.Health != nil && !oneOff {
		cfg.Healthcheck = &container.HealthConfig{Test: s.Health.Test, Interval: s.Health.Interval, Timeout: s.Health.Timeout, StartPeriod: s.Health.StartPeriod, Retries: s.Health.Retries}
	}
	host := &container.HostConfig{PortBindings: bindings, Mounts: mounts}
	if !oneOff {
		host.RestartPolicy = restartPolicy(s.Restart)
	}
	endpoints := map[string]*network.EndpointSettings{}
	for _, n := range s.Networks {
		endpoints[n] = &network.EndpointSettings{Aliases: []string{s.Name}}
	}
	if len(s.Domains) > 0 && !oneOff {
		endpoints[spec.ProxyNetwork] = &network.EndpointSettings{Aliases: []string{spec.UpstreamAlias(project, s.Name)}}
	}
	resp, err := e.cli.ContainerCreate(ctx, cfg, host, &network.NetworkingConfig{EndpointsConfig: endpoints}, nil, name)
	if err != nil {
		return "", err
	}
	return resp.ID, nil
}

func restartPolicy(r string) container.RestartPolicy {
	name, count, _ := strings.Cut(r, ":")
	rp := container.RestartPolicy{Name: container.RestartPolicyMode(name)}
	if n, err := strconv.Atoi(count); err == nil {
		rp.MaximumRetryCount = n
	}
	return rp
}

// Deploy creates or replaces a service container. When replacing, the old
// container is kept (renamed and stopped) until the new one has stayed up
// for StartupWait; if the new one fails, the old one is put back.
func (e *Engine) Deploy(ctx context.Context, project string, s spec.Service, old *Observed) error {
	if err := e.Pull(ctx, s.Image); err != nil {
		return err
	}
	name := spec.ContainerName(project, s.Name)
	var previous *spec.Service
	previousPin := ""
	pin := e.pin(ctx, project, s.Name, s.Image)
	if old != nil && len(s.Domains) > 0 && !s.HostPorts() && !old.Spec.HostPorts() {
		return e.deployOverlap(ctx, project, s, old, pin)
	}
	oldName := name + "-d2d-old"
	if old != nil {
		prev := old.Spec
		previous = &prev
		previousPin = old.Pin
		// clear leftovers from an interrupted deploy
		_ = e.cli.ContainerRemove(ctx, oldName, container.RemoveOptions{Force: true})
		if err := e.cli.ContainerRename(ctx, old.ContainerID, oldName); err != nil {
			return fmt.Errorf("rename old container: %w", err)
		}
		timeout := 30
		if err := e.cli.ContainerStop(ctx, old.ContainerID, container.StopOptions{Timeout: &timeout}); err != nil {
			_ = e.cli.ContainerRename(ctx, old.ContainerID, name)
			return fmt.Errorf("stop old container: %w", err)
		}
	}
	restore := func(cause error) error {
		if old == nil {
			return cause
		}
		e.logf("  new %s failed, restoring the previous container", s.Name)
		_ = e.cli.ContainerRemove(ctx, name, container.RemoveOptions{Force: true})
		if err := e.cli.ContainerRename(ctx, old.ContainerID, name); err != nil {
			return fmt.Errorf("%w (and restoring the old container failed: %v)", cause, err)
		}
		if err := e.cli.ContainerStart(ctx, old.ContainerID, container.StartOptions{}); err != nil {
			return fmt.Errorf("%w (and restarting the old container failed: %v)", cause, err)
		}
		return cause
	}
	id, err := e.createContainer(ctx, project, name, s, previous, pin, previousPin, nil, false)
	if err != nil {
		return restore(fmt.Errorf("create %s: %w", name, err))
	}
	if err := e.cli.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
		return restore(fmt.Errorf("start %s: %w", name, err))
	}
	if err := e.checkStaysUp(ctx, id); err != nil {
		return restore(fmt.Errorf("%s did not stay up: %w", name, err))
	}
	if old != nil {
		if err := e.cli.ContainerRemove(ctx, old.ContainerID, container.RemoveOptions{}); err != nil {
			e.logf("  warning: could not remove old container %s: %v", oldName, err)
		}
	}
	e.prunePins(ctx, project, s.Name, pin, previousPin)
	return nil
}

// pin tags the image a service is about to run under a server-local name,
// so it survives the original tag being moved. Returns "" on failure.
func (e *Engine) pin(ctx context.Context, project, service, ref string) string {
	info, err := e.cli.ImageInspect(ctx, ref)
	if err != nil {
		return ""
	}
	p := spec.PinRef(project, service, info.ID)
	if p == ref {
		return p
	}
	if err := e.cli.ImageTag(ctx, info.ID, p); err != nil {
		e.logf("  warning: could not pin %s for rollback: %v", ref, err)
		return ""
	}
	return p
}

// prunePins removes pin tags of a service other than the ones in use.
func (e *Engine) prunePins(ctx context.Context, project, service string, keep ...string) {
	repo := spec.PinRepo(project, service)
	list, err := e.cli.ImageList(ctx, image.ListOptions{Filters: filters.NewArgs(filters.Arg("reference", repo+":*"))})
	if err != nil {
		return
	}
	k := map[string]bool{}
	for _, x := range keep {
		k[x] = true
	}
	for _, img := range list {
		for _, tag := range img.RepoTags {
			if strings.HasPrefix(tag, repo+":") && !k[tag] {
				_, _ = e.cli.ImageRemove(ctx, tag, image.RemoveOptions{})
			}
		}
	}
}

func (e *Engine) checkStaysUp(ctx context.Context, id string) error {
	info, err := e.cli.ContainerInspect(ctx, id)
	if err != nil {
		return err
	}
	if info.Config != nil && info.Config.Healthcheck != nil && len(info.Config.Healthcheck.Test) > 0 && info.Config.Healthcheck.Test[0] != "NONE" {
		return e.waitHealthy(ctx, id, info.Config.Healthcheck)
	}
	if e.StartupWait <= 0 {
		return nil
	}
	select {
	case <-time.After(e.StartupWait):
	case <-ctx.Done():
		return ctx.Err()
	}
	info, err = e.cli.ContainerInspect(ctx, id)
	if err != nil {
		return err
	}
	if info.State == nil {
		return nil
	}
	if info.State.Restarting || (!info.State.Running && info.State.ExitCode != 0) {
		return fmt.Errorf("exited with code %d; last logs:\n%s", info.State.ExitCode, e.tail(ctx, id, 20))
	}
	return nil
}

// HealthDeadline is how long waitHealthy waits for a container with the
// given healthcheck, using Docker's defaults for unset values, capped at
// ten minutes.
func HealthDeadline(h *container.HealthConfig) time.Duration {
	interval, timeout, retries := h.Interval, h.Timeout, h.Retries
	if interval == 0 {
		interval = 30 * time.Second
	}
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	if retries == 0 {
		retries = 3
	}
	d := h.StartPeriod + time.Duration(retries+1)*(interval+timeout) + 10*time.Second
	if d > 10*time.Minute {
		d = 10 * time.Minute
	}
	return d
}

func (e *Engine) waitHealthy(ctx context.Context, id string, h *container.HealthConfig) error {
	deadline := time.Now().Add(HealthDeadline(h))
	for {
		info, err := e.cli.ContainerInspect(ctx, id)
		if err != nil {
			return err
		}
		st := info.State
		if st != nil {
			if !st.Running || st.Restarting {
				return fmt.Errorf("exited with code %d before becoming healthy; last logs:\n%s", st.ExitCode, e.tail(ctx, id, 20))
			}
			if st.Health != nil {
				switch st.Health.Status {
				case container.Healthy:
					return nil
				case container.Unhealthy:
					msg := ""
					if n := len(st.Health.Log); n > 0 {
						msg = strings.TrimSpace(st.Health.Log[n-1].Output)
					}
					return fmt.Errorf("healthcheck failed: %s", msg)
				}
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("not healthy after %s", HealthDeadline(h))
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (e *Engine) tail(ctx context.Context, id string, n int) string {
	var b bytes.Buffer
	_ = e.logs(ctx, id, n, &b)
	return strings.TrimSpace(b.String())
}

// Remove stops and removes a service container.
func (e *Engine) Remove(ctx context.Context, o Observed) error {
	timeout := 30
	_ = e.cli.ContainerStop(ctx, o.ContainerID, container.StopOptions{Timeout: &timeout})
	return e.cli.ContainerRemove(ctx, o.ContainerID, container.RemoveOptions{})
}

// RunOnce runs a one-off container from a service spec with a different
// command and returns its exit code and output.
func (e *Engine) RunOnce(ctx context.Context, project string, s spec.Service, cmd []string) (int, string, error) {
	if err := e.Pull(ctx, s.Image); err != nil {
		return -1, "", err
	}
	name := fmt.Sprintf("%s-%s-run-%d", project, s.Name, time.Now().Unix())
	id, err := e.createContainer(ctx, project, name, s, nil, "", "", cmd, true)
	if err != nil {
		return -1, "", err
	}
	defer func() {
		_ = e.cli.ContainerRemove(context.WithoutCancel(ctx), id, container.RemoveOptions{Force: true})
	}()
	code, err := e.startAndWait(ctx, id)
	out := e.tail(ctx, id, 200)
	return code, out, err
}

func (e *Engine) startAndWait(ctx context.Context, id string) (int, error) {
	waitC, errC := e.cli.ContainerWait(ctx, id, container.WaitConditionNextExit)
	if err := e.cli.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
		return -1, err
	}
	select {
	case r := <-waitC:
		if r.Error != nil {
			return int(r.StatusCode), errors.New(r.Error.Message)
		}
		return int(r.StatusCode), nil
	case err := <-errC:
		return -1, err
	}
}

// Logs writes the last n lines of a service's logs.
func (e *Engine) Logs(ctx context.Context, project, service string, n int, w io.Writer) error {
	return e.logs(ctx, spec.ContainerName(project, service), n, w)
}

func (e *Engine) logs(ctx context.Context, id string, n int, w io.Writer) error {
	rc, err := e.cli.ContainerLogs(ctx, id, container.LogsOptions{ShowStdout: true, ShowStderr: true, Tail: strconv.Itoa(n), Timestamps: true})
	if err != nil {
		return err
	}
	defer rc.Close()
	info, err := e.cli.ContainerInspect(ctx, id)
	if err == nil && info.Config != nil && info.Config.Tty {
		_, err = io.Copy(w, rc)
		return err
	}
	_, err = stdcopy.StdCopy(w, w, rc)
	return err
}

// ContainersUsingVolume returns IDs of running containers that mount a volume.
func (e *Engine) ContainersUsingVolume(ctx context.Context, vol string) ([]string, error) {
	list, err := e.cli.ContainerList(ctx, container.ListOptions{Filters: filters.NewArgs(filters.Arg("volume", vol), filters.Arg("status", "running"))})
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, c := range list {
		ids = append(ids, c.ID)
	}
	return ids, nil
}

// Snapshot is a point-in-time copy of a volume, stored as another volume.
type Snapshot struct {
	Name    string    `json:"name"`
	Source  string    `json:"source"`
	Created time.Time `json:"created"`
	PlanID  string    `json:"plan_id,omitempty"`
}

// TakeSnapshot copies a volume into a new snapshot volume. Running
// containers that use the volume are paused during the copy so the snapshot
// is consistent at one point in time.
func (e *Engine) TakeSnapshot(ctx context.Context, project, vol, planID string) (Snapshot, error) {
	now := time.Now().UTC()
	suffix := make([]byte, 2)
	_, _ = rand.Read(suffix)
	snap := Snapshot{Name: fmt.Sprintf("d2d-snap-%s-%s-%x", vol, now.Format("20060102T150405Z"), suffix), Source: vol, Created: now, PlanID: planID}
	if ok, err := e.VolumeExists(ctx, snap.Name); err != nil || ok {
		return snap, fmt.Errorf("snapshot volume %s already exists or cannot be checked: %v", snap.Name, err)
	}
	if _, err := e.cli.VolumeCreate(ctx, volume.CreateOptions{Name: snap.Name, Labels: map[string]string{
		spec.LabelProject:     project,
		spec.LabelSnapshot:    "true",
		spec.LabelSnapSource:  vol,
		spec.LabelSnapCreated: now.Format(time.RFC3339),
		spec.LabelSnapPlan:    planID,
	}}); err != nil {
		return snap, fmt.Errorf("create snapshot volume: %w", err)
	}
	users, err := e.ContainersUsingVolume(ctx, vol)
	if err != nil {
		return snap, err
	}
	var paused []string
	for _, id := range users {
		if err := e.cli.ContainerPause(ctx, id); err == nil {
			paused = append(paused, id)
		}
	}
	defer func() {
		for _, id := range paused {
			_ = e.cli.ContainerUnpause(context.WithoutCancel(ctx), id)
		}
	}()
	if err := e.copyVolume(ctx, vol, snap.Name, false); err != nil {
		_ = e.cli.VolumeRemove(context.WithoutCancel(ctx), snap.Name, true)
		return snap, fmt.Errorf("snapshot %s: %w", vol, err)
	}
	return snap, nil
}

// RestoreSnapshot replaces a volume's contents with a snapshot. Containers
// using the volume must be stopped by the caller.
func (e *Engine) RestoreSnapshot(ctx context.Context, snap Snapshot) error {
	return e.copyVolume(ctx, snap.Name, snap.Source, true)
}

func (e *Engine) copyVolume(ctx context.Context, from, to string, wipe bool) error {
	if err := e.Pull(ctx, e.HelperImage); err != nil {
		return err
	}
	script := "cp -a /from/. /to/"
	if wipe {
		script = "find /to -mindepth 1 -delete && " + script
	}
	resp, err := e.cli.ContainerCreate(ctx, &container.Config{
		Image:  e.HelperImage,
		Cmd:    []string{"sh", "-c", script},
		Labels: map[string]string{"d2d.helper": "true"},
	}, &container.HostConfig{
		Mounts: []mount.Mount{
			{Type: mount.TypeVolume, Source: from, Target: "/from", ReadOnly: true},
			{Type: mount.TypeVolume, Source: to, Target: "/to"},
		},
		NetworkMode: "none",
	}, nil, nil, "")
	if err != nil {
		return err
	}
	defer func() {
		_ = e.cli.ContainerRemove(context.WithoutCancel(ctx), resp.ID, container.RemoveOptions{Force: true})
	}()
	code, err := e.startAndWait(ctx, resp.ID)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("copy exited with code %d: %s", code, e.tail(ctx, resp.ID, 20))
	}
	return nil
}

// Snapshots lists snapshots of a project, newest first.
func (e *Engine) Snapshots(ctx context.Context, project string) ([]Snapshot, error) {
	resp, err := e.cli.VolumeList(ctx, volume.ListOptions{Filters: filters.NewArgs(
		filters.Arg("label", spec.LabelProject+"="+project),
		filters.Arg("label", spec.LabelSnapshot+"=true"),
	)})
	if err != nil {
		return nil, err
	}
	var out []Snapshot
	for _, v := range resp.Volumes {
		t, _ := time.Parse(time.RFC3339, v.Labels[spec.LabelSnapCreated])
		out = append(out, Snapshot{Name: v.Name, Source: v.Labels[spec.LabelSnapSource], Created: t, PlanID: v.Labels[spec.LabelSnapPlan]})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Created.Equal(out[j].Created) {
			return out[i].Name > out[j].Name
		}
		return out[i].Created.After(out[j].Created)
	})
	return out, nil
}

// StopServicesUsing stops managed containers that mount the volume and
// returns them so they can be started again.
func (e *Engine) StopServicesUsing(ctx context.Context, vol string) ([]string, error) {
	ids, err := e.ContainersUsingVolume(ctx, vol)
	if err != nil {
		return nil, err
	}
	timeout := 30
	for _, id := range ids {
		if err := e.cli.ContainerStop(ctx, id, container.StopOptions{Timeout: &timeout}); err != nil {
			return ids, err
		}
	}
	return ids, nil
}

// StartContainers starts containers by ID.
func (e *Engine) StartContainers(ctx context.Context, ids []string) error {
	var errs []error
	for _, id := range ids {
		if err := e.cli.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Restart restarts a service container.
func (e *Engine) Restart(ctx context.Context, project, service string) error {
	timeout := 30
	return e.cli.ContainerRestart(ctx, spec.ContainerName(project, service), container.StopOptions{Timeout: &timeout})
}

// PruneSnapshots deletes the oldest snapshots of a volume beyond keep.
func (e *Engine) PruneSnapshots(ctx context.Context, project, vol string, keep int) ([]string, error) {
	if keep <= 0 {
		return nil, nil
	}
	all, err := e.Snapshots(ctx, project)
	if err != nil {
		return nil, err
	}
	var removed []string
	n := 0
	for _, sn := range all { // newest first
		if sn.Source != vol {
			continue
		}
		n++
		if n <= keep {
			continue
		}
		if err := e.cli.VolumeRemove(ctx, sn.Name, false); err != nil {
			return removed, fmt.Errorf("remove old snapshot %s: %w", sn.Name, err)
		}
		removed = append(removed, sn.Name)
	}
	return removed, nil
}

// LocalImage describes an image in the deployer's own Docker.
type LocalImage struct {
	ID string
}

// Local is the deployer's own Docker daemon, used to upload images.
type Local struct {
	cli *client.Client
	// Auth returns encoded registry credentials for an image, or "".
	Auth func(ctx context.Context, image string) (string, error)
}

// ConnectLocal connects to the local Docker daemon, or returns nil when
// there is none.
func ConnectLocal(ctx context.Context) *Local {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil
	}
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := cli.Ping(pctx); err != nil {
		_ = cli.Close()
		return nil
	}
	return &Local{cli: cli}
}

// Close releases the local client.
func (l *Local) Close() {
	if l != nil {
		_ = l.cli.Close()
	}
}

// Image inspects a local image; ok is false when it does not exist.
func (l *Local) Image(ctx context.Context, ref string) (LocalImage, bool) {
	if l == nil {
		return LocalImage{}, false
	}
	info, err := l.cli.ImageInspect(ctx, ref)
	if err != nil {
		return LocalImage{}, false
	}
	return LocalImage{ID: info.ID}, true
}

// InRegistry reports whether the image's registry serves this reference,
// in which case the server should pull it rather than get an upload.
func (l *Local) InRegistry(ctx context.Context, ref string) bool {
	if l == nil {
		return false
	}
	enc := ""
	if l.Auth != nil {
		enc, _ = l.Auth(ctx, ref)
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err := l.cli.DistributionInspect(cctx, ref, enc)
	return err == nil
}

// RemoteImageID returns the server's ID for an image, or "" if absent.
func (e *Engine) RemoteImageID(ctx context.Context, ref string) string {
	info, err := e.cli.ImageInspect(ctx, ref)
	if err != nil {
		return ""
	}
	return info.ID
}

// Upload streams an image from the local Docker to the server (docker save
// | gzip | docker load) and marks it so it is not pulled again.
func (e *Engine) Upload(ctx context.Context, l *Local, ref string) (int64, error) {
	rc, err := l.cli.ImageSave(ctx, []string{ref})
	if err != nil {
		return 0, fmt.Errorf("save %s locally: %w", ref, err)
	}
	defer rc.Close()
	pr, pw := io.Pipe()
	counter := &countingWriter{}
	go func() {
		gz, _ := gzip.NewWriterLevel(io.MultiWriter(pw, counter), gzip.BestSpeed)
		_, err := io.Copy(gz, rc)
		if cerr := gz.Close(); err == nil {
			err = cerr
		}
		pw.CloseWithError(err)
	}()
	resp, err := e.cli.ImageLoad(ctx, pr, client.ImageLoadWithQuiet(true))
	if err != nil {
		_ = pr.CloseWithError(err)
		return counter.n, fmt.Errorf("load %s on the server: %w", ref, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if bytes.Contains(body, []byte(`"error"`)) {
		return counter.n, fmt.Errorf("load %s on the server: %s", ref, strings.TrimSpace(string(body)))
	}
	if e.preloaded == nil {
		e.preloaded = map[string]bool{}
	}
	e.preloaded[ref] = true
	return counter.n, nil
}

type countingWriter struct{ n int64 }

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

// MarkPreloaded records that ref is already correct on the server.
func (e *Engine) MarkPreloaded(ref string) {
	if e.preloaded == nil {
		e.preloaded = map[string]bool{}
	}
	e.preloaded[ref] = true
}

// deployOverlap replaces a proxied service without downtime: the new
// container starts next to the old one and joins the proxy's upstreams;
// the old one is stopped only after the new one is up (healthy).
func (e *Engine) deployOverlap(ctx context.Context, project string, s spec.Service, old *Observed, pin string) error {
	name := spec.ContainerName(project, s.Name)
	next := name + "-d2d-next"
	_ = e.cli.ContainerRemove(ctx, next, container.RemoveOptions{Force: true})
	prev := old.Spec
	id, err := e.createContainer(ctx, project, next, s, &prev, pin, old.Pin, nil, false)
	if err != nil {
		return fmt.Errorf("create %s: %w", next, err)
	}
	fail := func(err error) error {
		_ = e.cli.ContainerRemove(context.WithoutCancel(ctx), id, container.RemoveOptions{Force: true})
		e.logf("  new %s failed; the current release keeps serving", s.Name)
		return err
	}
	if err := e.cli.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
		return fail(fmt.Errorf("start %s: %w", next, err))
	}
	if err := e.checkStaysUp(ctx, id); err != nil {
		return fail(fmt.Errorf("%s did not stay up: %w", next, err))
	}
	// give the proxy time to add the new upstream
	if err := sleepCtx(ctx, e.ProxyGrace); err != nil {
		return fail(err)
	}
	// Stop the old one gracefully: it finishes in-flight requests, and new
	// connections to it are refused, which the proxy retries on the new
	// upstream (lb_try_duration). Detaching it from the network instead
	// would cut in-flight requests.
	timeout := 30
	if err := e.cli.ContainerStop(ctx, old.ContainerID, container.StopOptions{Timeout: &timeout}); err != nil {
		return fail(fmt.Errorf("stop old container: %w", err))
	}
	if err := e.cli.ContainerRemove(ctx, old.ContainerID, container.RemoveOptions{}); err != nil {
		e.logf("  warning: could not remove old container: %v", err)
	}
	if err := e.cli.ContainerRename(ctx, id, name); err != nil {
		return fmt.Errorf("rename %s to %s: %w", next, name, err)
	}
	e.prunePins(ctx, project, s.Name, pin, old.Pin)
	return nil
}

// ProxyRunning reports whether the shared proxy container is running.
func (e *Engine) ProxyRunning(ctx context.Context) (bool, error) {
	info, err := e.cli.ContainerInspect(ctx, spec.ProxyContainer)
	if client.IsErrNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.State != nil && info.State.Running, nil
}

// ProxyOptions configures the shared proxy.
type ProxyOptions struct {
	Image, Email        string
	HTTPPort, HTTPSPort int // host ports; 0 means 80 and 443
}

// SetupProxy creates (or starts) the shared Caddy proxy: caddy-docker-proxy
// on ports 80 and 443, watching containers on the d2d-proxy network.
func (e *Engine) SetupProxy(ctx context.Context, o ProxyOptions) error {
	img, email := o.Image, o.Email
	if img == "" {
		img = spec.DefaultProxyImage
	}
	httpPort, httpsPort := "80", "443"
	if o.HTTPPort > 0 {
		httpPort = strconv.Itoa(o.HTTPPort)
	}
	if o.HTTPSPort > 0 {
		httpsPort = strconv.Itoa(o.HTTPSPort)
	}
	if _, err := e.cli.NetworkInspect(ctx, spec.ProxyNetwork, network.InspectOptions{}); err != nil {
		if _, err := e.cli.NetworkCreate(ctx, spec.ProxyNetwork, network.CreateOptions{Driver: "bridge", Labels: map[string]string{spec.LabelProxy: "true"}}); err != nil {
			return fmt.Errorf("create proxy network: %w", err)
		}
	}
	if info, err := e.cli.ContainerInspect(ctx, spec.ProxyContainer); err == nil {
		if info.State != nil && info.State.Running {
			return nil
		}
		return e.cli.ContainerStart(ctx, spec.ProxyContainer, container.StartOptions{})
	}
	if err := e.Pull(ctx, img); err != nil {
		return err
	}
	if ok, err := e.VolumeExists(ctx, spec.ProxyVolume); err == nil && !ok {
		if _, err := e.cli.VolumeCreate(ctx, volume.CreateOptions{Name: spec.ProxyVolume, Labels: map[string]string{spec.LabelProxy: "true"}}); err != nil {
			return err
		}
	}
	labels := map[string]string{spec.LabelProxy: "true"}
	if email != "" {
		labels["caddy.email"] = email
	}
	ports := nat.PortMap{
		"80/tcp":  {{HostPort: httpPort}},
		"443/tcp": {{HostPort: httpsPort}},
		"443/udp": {{HostPort: httpsPort}},
	}
	resp, err := e.cli.ContainerCreate(ctx, &container.Config{
		Image:        img,
		Env:          []string{"CADDY_INGRESS_NETWORKS=" + spec.ProxyNetwork},
		Labels:       labels,
		ExposedPorts: nat.PortSet{"80/tcp": {}, "443/tcp": {}, "443/udp": {}},
	}, &container.HostConfig{
		PortBindings:  ports,
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
		Mounts: []mount.Mount{
			{Type: mount.TypeBind, Source: "/var/run/docker.sock", Target: "/var/run/docker.sock", ReadOnly: true},
			{Type: mount.TypeVolume, Source: spec.ProxyVolume, Target: "/data"},
		},
	}, &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{spec.ProxyNetwork: {}}}, nil, spec.ProxyContainer)
	if err != nil {
		return fmt.Errorf("create proxy: %w", err)
	}
	if err := e.cli.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		return fmt.Errorf("start proxy (are ports %s and %s free?): %w", httpPort, httpsPort, err)
	}
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
