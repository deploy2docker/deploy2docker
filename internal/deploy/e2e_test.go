package deploy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/deploy2docker/deploy2docker/internal/plan"
)

// TestShipFromLaptop builds an image locally, deploys it with a healthcheck,
// rebuilds it under the same tag, rolls back, and checks snapshot retention
// and that an unhealthy release is undone.
//
// D2D_E2E=1 runs it against the local daemon. D2D_E2E_REMOTE=<docker host>
// (for example tcp://localhost:2375 or unix:///var/run/docker2.sock) uses a
// second daemon as the server, which also exercises image upload.
func TestShipFromLaptop(t *testing.T) {
	if os.Getenv("D2D_E2E") == "" {
		t.Skip("set D2D_E2E=1 to run against Docker")
	}
	remote := os.Getenv("D2D_E2E_REMOTE")
	if remote == "" {
		remote = "local"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	project := fmt.Sprintf("d2dship%d", time.Now().UnixNano()%1_000_000)
	tag := project + "-app:dev"
	dir := t.TempDir()
	build := func(version string) {
		t.Helper()
		ctxDir := filepath.Join(dir, "img")
		_ = os.MkdirAll(ctxDir, 0o755)
		df := fmt.Sprintf("FROM alpine:3.20\nRUN echo %s > /version\nCMD [\"sh\", \"-c\", \"cat /version; sleep 100000\"]\n", version)
		if err := os.WriteFile(filepath.Join(ctxDir, "Dockerfile"), []byte(df), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("docker", "build", "-q", "-t", tag, ctxDir).CombinedOutput(); err != nil {
			t.Fatalf("docker build: %v\n%s", err, out)
		}
	}
	writeCompose := func(healthTest string) {
		src := fmt.Sprintf(`name: %s
services:
  app:
    image: %s
    volumes: ["data:/data"]
    healthcheck:
      test: ["CMD-SHELL", %q]
      interval: 1s
      timeout: 2s
      retries: 2
volumes:
  data: {}
`, project, tag, healthTest)
		if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pol := `auto: [create_network, create_volume, add_service, update_image, change_config, rollback, run_command]
snapshot_before:
  volumes: ["*"]
  on: [run_command]
  keep: 2
`
	if err := os.WriteFile(filepath.Join(dir, "d2d-policy.yaml"), []byte(pol), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupProject(remote, project)
		_ = exec.Command("docker", "rmi", "-f", tag).Run()
	})

	open := func() *Session {
		t.Helper()
		s, err := Open(ctx, Config{Dir: dir, Host: remote, StartupWait: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	deployNow := func(wantErr bool) *Planned {
		t.Helper()
		s := open()
		defer s.Close()
		p, err := s.Plan(ctx, plan.Options{})
		if err != nil {
			t.Fatal(err)
		}
		if p.Plan.Empty() {
			t.Fatal("expected changes")
		}
		_, err = s.Apply(ctx, p.Plan.ID)
		if wantErr != (err != nil) {
			t.Fatalf("apply error = %v, want error: %v", err, wantErr)
		}
		return p
	}
	version := func() string {
		t.Helper()
		out, err := dockerOn(remote, "exec", project+"-app", "cat", "/version").Output()
		if err != nil {
			t.Fatalf("exec: %v", err)
		}
		return strings.TrimSpace(string(out))
	}

	// 1. First deploy of a locally built image.
	build("v1")
	writeCompose("test -f /version")
	p := deployNow(false)
	if remote != "local" && (len(p.Plan.Uploads) != 1 || p.Plan.Uploads[0].Image != tag) {
		t.Fatalf("expected an upload of %s, got %+v", tag, p.Plan.Uploads)
	}
	if v := version(); v != "v1" {
		t.Fatalf("version = %s", v)
	}
	if h := inspectOn(t, remote, project+"-app", "{{.State.Health.Status}}"); h != "healthy" {
		t.Fatalf("health = %s", h)
	}

	// 2. Rebuild under the same tag: d2d notices and ships it.
	build("v2")
	p = deployNow(false)
	if p.Plan.Actions[0].Kind != plan.UpdateImage || !strings.Contains(p.Plan.Actions[0].Summary, "rebuilt") {
		t.Fatalf("plan = %+v", p.Plan.Actions)
	}
	if v := version(); v != "v2" {
		t.Fatalf("after rebuild version = %s", v)
	}

	// 3. Rollback returns the exact previous image even though the tag moved.
	s := open()
	rb, err := s.PlanRollback(ctx, []string{"app"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(ctx, rb.Plan.ID); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if v := version(); v != "v1" {
		t.Fatalf("after rollback version = %s", v)
	}

	// 4. Snapshot retention keeps the newest two per volume.
	for i := 0; i < 3; i++ {
		s := open()
		rp, err := s.PlanRun(ctx, "app", []string{"sh", "-c", fmt.Sprintf("echo %d > /data/n", i)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Apply(ctx, rp.Plan.ID); err != nil {
			t.Fatal(err)
		}
		snaps, _ := s.Snapshots(ctx)
		s.Close()
		if want := min(i+1, 2); len(snaps) != want {
			t.Fatalf("after run %d: %d snapshots, want %d", i, len(snaps), want)
		}
	}

	// 5. An unhealthy release is rolled back automatically.
	writeCompose("false")
	deployNow(true)
	if st := inspectOn(t, remote, project+"-app", "{{.State.Running}}"); st != "true" {
		t.Fatal("old container should be running again")
	}
	if v := version(); v != "v1" {
		t.Fatalf("after failed release version = %s", v)
	}
}

func dockerOn(host string, args ...string) *exec.Cmd {
	cmd := exec.Command("docker", args...)
	if host != "local" {
		cmd.Env = append(os.Environ(), "DOCKER_HOST="+host)
	}
	return cmd
}

func inspectOn(t *testing.T, host, name, format string) string {
	t.Helper()
	out, err := dockerOn(host, "inspect", "-f", format, name).Output()
	if err != nil {
		t.Fatalf("inspect %s: %v", name, err)
	}
	return strings.TrimSpace(string(out))
}

func cleanupProject(host, project string) {
	ids, _ := dockerOn(host, "ps", "-aq", "--filter", "label=d2d.project="+project).Output()
	for _, id := range strings.Fields(string(ids)) {
		_ = dockerOn(host, "rm", "-f", id).Run()
	}
	vols, _ := dockerOn(host, "volume", "ls", "-q", "--filter", "label=d2d.project="+project).Output()
	for _, v := range strings.Fields(string(vols)) {
		_ = dockerOn(host, "volume", "rm", "-f", v).Run()
	}
	nets, _ := dockerOn(host, "network", "ls", "-q", "--filter", "label=d2d.project="+project).Output()
	for _, n := range strings.Fields(string(nets)) {
		_ = dockerOn(host, "network", "rm", n).Run()
	}
}

// TestProxyZeroDowntime serves a service through the shared Caddy proxy and
// replaces it twice while requests keep flowing. Publishes the proxy on
// ports 28080 and 28443 of the local Docker host: set D2D_E2E=1 and D2D_E2E_PROXY=1.
func TestProxyZeroDowntime(t *testing.T) {
	if os.Getenv("D2D_E2E") == "" || os.Getenv("D2D_E2E_PROXY") == "" {
		t.Skip("set D2D_E2E=1 and D2D_E2E_PROXY=1 (uses ports 28080 and 28443)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	project := fmt.Sprintf("d2dzd%d", time.Now().UnixNano()%1_000_000)
	host := project + ".localhost"
	dir := t.TempDir()
	writeCompose := func(img string) {
		src := fmt.Sprintf(`name: %s
services:
  web:
    image: %s
    x-d2d:
      domain: http://%s
      port: 80
    healthcheck:
      test: ["CMD", "wget", "-q", "-O", "/dev/null", "http://localhost/"]
      interval: 1s
      retries: 3
`, project, img, host)
		if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pol := "auto: [setup_proxy, create_network, add_service, update_image]\nproxy: {http_port: 28080, https_port: 28443}\n"
	if err := os.WriteFile(filepath.Join(dir, "d2d-policy.yaml"), []byte(pol), 0o644); err != nil {
		t.Fatal(err)
	}
	hadProxy := exec.Command("docker", "inspect", "d2d-proxy").Run() == nil
	t.Cleanup(func() {
		cleanupProject("local", project)
		if !hadProxy {
			_ = exec.Command("docker", "rm", "-f", "d2d-proxy").Run()
		}
	})
	apply := func() {
		t.Helper()
		s, err := Open(ctx, Config{Dir: dir, Host: "local"})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		p, err := s.Plan(ctx, plan.Options{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Apply(ctx, p.Plan.ID); err != nil {
			t.Fatal(err)
		}
	}
	get := func() error {
		req, _ := http.NewRequestWithContext(ctx, "GET", "http://127.0.0.1:28080/", nil)
		req.Host = host
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
		if err != nil {
			return err
		}
		// read the body so the connection is reused, as a browser would;
		// otherwise every request opens a new one and the test runs out
		// of local ports
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			return fmt.Errorf("status %d", resp.StatusCode)
		}
		return nil
	}

	writeCompose("nginx:1.27-alpine")
	apply()
	deadline := time.Now().Add(30 * time.Second)
	for get() != nil {
		if time.Now().After(deadline) {
			t.Fatal("service never became reachable through the proxy")
		}
		time.Sleep(500 * time.Millisecond)
	}

	stop := make(chan struct{})
	type result struct {
		ok   int
		errs []string
	}
	done := make(chan result)
	go func() {
		var r result
		for {
			select {
			case <-stop:
				done <- r
				return
			default:
			}
			if err := get(); err != nil {
				r.errs = append(r.errs, time.Now().Format("15:04:05.000")+" "+err.Error())
			} else {
				r.ok++
			}
		}
	}()
	writeCompose("nginx:alpine")
	apply()
	writeCompose("nginx:1.27-alpine")
	apply()
	time.Sleep(2 * time.Second)
	close(stop)
	r := <-done
	t.Logf("%d requests succeeded during two releases, %d failed: %v", r.ok, len(r.errs), r.errs)
	if len(r.errs) > 0 || r.ok < 100 {
		out, _ := exec.Command("docker", "logs", "--tail", "40", "d2d-proxy").CombinedOutput()
		t.Logf("proxy log:\n%s", out)
		t.Fatalf("too many failed requests during the releases")
	}
}
