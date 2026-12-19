// Package engine talks to a Docker daemon, locally or over SSH, and performs
// the low-level operations that plans are made of.
package engine

import (
	"bytes"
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
	// one is removed.
	StartupWait time.Duration
}

// ConnectOptions configure Connect.
type ConnectOptions struct {
	SSH    sshconn.Options
	Socket string // remote docker socket, default /var/run/docker.sock
}

// Connect opens a Docker client. host is "local", a unix:// or tcp:// Docker
// host, or an SSH address (ssh://user@host, user@host).
func Connect(host string, o ConnectOptions) (*Engine, error) {
	e := &Engine{Host: host, Log: io.Discard, HelperImage: DefaultHelperImage, StartupWait: 3 * time.Second}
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
		o := Observed{ContainerID: c.ID, Name: name, State: c.State, Status: c.Status, SpecHash: c.Labels[spec.LabelSpecHash]}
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
	rc, err := e.cli.ImagePull(ctx, ref, image.PullOptions{})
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

func (e *Engine) createContainer(ctx context.Context, project, name string, s spec.Service, previous *spec.Service, cmdOverride []string, oneOff bool) (string, error) {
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
	host := &container.HostConfig{PortBindings: bindings, Mounts: mounts}
	if !oneOff {
		host.RestartPolicy = restartPolicy(s.Restart)
	}
	endpoints := map[string]*network.EndpointSettings{}
	for _, n := range s.Networks {
		endpoints[n] = &network.EndpointSettings{Aliases: []string{s.Name}}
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
	oldName := name + "-d2d-old"
	if old != nil {
		prev := old.Spec
		previous = &prev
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
	id, err := e.createContainer(ctx, project, name, s, previous, nil, false)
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
	return nil
}

func (e *Engine) checkStaysUp(ctx context.Context, id string) error {
	if e.StartupWait <= 0 {
		return nil
	}
	select {
	case <-time.After(e.StartupWait):
	case <-ctx.Done():
		return ctx.Err()
	}
	info, err := e.cli.ContainerInspect(ctx, id)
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
	id, err := e.createContainer(ctx, project, name, s, nil, cmd, true)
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
