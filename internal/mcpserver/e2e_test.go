package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/deploy2docker/deploy2docker/internal/deploy"
	"github.com/deploy2docker/deploy2docker/internal/store"
)

// TestAgentFlow drives the MCP tools against a real Docker daemon, the way
// an agent would. Run with D2D_E2E=1 and a local Docker daemon.
func TestAgentFlow(t *testing.T) {
	if os.Getenv("D2D_E2E") == "" {
		t.Skip("set D2D_E2E=1 to run against a local Docker daemon")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	project := fmt.Sprintf("d2de2e%d", time.Now().UnixNano()%1_000_000)
	dir := t.TempDir()
	writeCompose := func(tag string) {
		src := fmt.Sprintf(`name: %s
services:
  app:
    image: alpine:%s
    command: ["sh", "-c", "sleep 100000"]
    environment:
      API_TOKEN: do-not-leak-me
    volumes: ["data:/data"]
volumes:
  data: {}
`, project, tag)
		if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeCompose("3.20")
	policySrc := `hosts:
  test: {ssh: local}
auto: [create_network, create_volume, add_service, update_image, rollback]
needs_approval: [run_command]
deny: [remove_volume]
snapshot_before:
  volumes: ["*"]
  on: [run_command]
`
	// "local" is accepted as an address; the hosts entry only names it.
	if err := os.WriteFile(filepath.Join(dir, "d2d-policy.yaml"), []byte(policySrc), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanup(project) })

	cfg := deploy.Config{Dir: dir, StartupWait: time.Second}
	srv := New(cfg, "test")
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "test"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	call := func(tool string, args map[string]any) (map[string]any, string, bool) {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		text := ""
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text += tc.Text
			}
		}
		if strings.Contains(text, "do-not-leak-me") {
			t.Fatalf("%s leaked an env value: %s", tool, text)
		}
		var out map[string]any
		_ = json.Unmarshal([]byte(text), &out)
		return out, text, res.IsError
	}

	// Tools are listed with hints.
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 6 {
		t.Fatalf("want 6 tools, got %d", len(tools.Tools))
	}
	for _, tl := range tools.Tools {
		if tl.Name == "approve" {
			t.Fatal("agents must not get an approve tool")
		}
	}

	// 1. First deploy is allowed automatically by this policy.
	out, text, isErr := call("plan", nil)
	if isErr || out["decision"] != "auto" {
		t.Fatalf("plan: %s", text)
	}
	id := out["plan_id"].(string)
	if _, text, isErr = call("apply", map[string]any{"plan_id": id}); isErr {
		t.Fatalf("apply: %s", text)
	}
	if _, text, isErr = call("apply", map[string]any{"plan_id": id}); !isErr || !strings.Contains(text, "already applied") {
		t.Fatalf("second apply should be refused: %s", text)
	}
	out, text, _ = call("status", nil)
	if !strings.Contains(text, `"in_sync":true`) {
		t.Fatalf("status: %s", text)
	}

	// 2. Image update is auto; rollback puts it back.
	writeCompose("3.21")
	out, text, _ = call("plan", nil)
	if out["decision"] != "auto" || !strings.Contains(text, "update_image") {
		t.Fatalf("plan update: %s", text)
	}
	if _, text, isErr = call("apply", map[string]any{"plan_id": out["plan_id"]}); isErr {
		t.Fatalf("apply update: %s", text)
	}
	if _, text, isErr = call("rollback", map[string]any{"services": []string{"app"}}); isErr || !strings.Contains(text, "Rolled back") {
		t.Fatalf("rollback: %s", text)
	}
	if img := inspect(t, project+"-app", "{{.Config.Image}}"); img != "alpine:3.20" {
		t.Fatalf("after rollback image = %s", img)
	}

	// 3. A one-off command needs a human; the agent cannot apply it.
	out, text, _ = call("plan", map[string]any{"kind": "run", "service": "app", "command": []string{"sh", "-c", "echo hi > /data/x"}})
	if out["decision"] != "needs_approval" || !strings.Contains(text, "d2d approve") {
		t.Fatalf("plan run: %s", text)
	}
	runID := out["plan_id"].(string)
	if _, text, isErr = call("apply", map[string]any{"plan_id": runID}); !isErr || !strings.Contains(text, "needs human approval") {
		t.Fatalf("apply without approval must fail: %s", text)
	}

	// A person approves it (what `d2d approve` records), then the agent applies.
	s, err := store.Open(filepath.Join(dir, ".d2d"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Approve(store.Approval{PlanID: runID, ApprovedBy: "tester", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	out, text, isErr = call("apply", map[string]any{"plan_id": runID})
	if isErr || !strings.Contains(text, "snapshots") {
		t.Fatalf("approved apply should run and snapshot first: %s", text)
	}
	out, text, _ = call("snapshots", nil)
	if !strings.Contains(text, project+"_data") {
		t.Fatalf("snapshots: %s", text)
	}

	// 4. Removing a volume is denied, even with an override approval, over MCP.
	writeComposeNoVolume(t, dir, project)
	out, text, _ = call("plan", map[string]any{"prune_volumes": true})
	if out["decision"] != "deny" {
		t.Fatalf("prune plan: %s", text)
	}
	denyID := out["plan_id"].(string)
	_ = s.Approve(store.Approval{PlanID: denyID, ApprovedBy: "tester", At: time.Now(), AllowDeny: true})
	if _, text, isErr = call("apply", map[string]any{"plan_id": denyID}); !isErr || !strings.Contains(text, "denies") {
		t.Fatalf("denied plan must be refused over MCP: %s", text)
	}
	if !volumeExists(project + "_data") {
		t.Fatal("volume was removed")
	}

	// 5. The audit log recorded refusals and never the secret.
	entries, err := s.ReadAudit(0)
	if err != nil {
		t.Fatal(err)
	}
	refused := 0
	for _, e := range entries {
		if e.Event == "refused" {
			refused++
		}
		b, _ := json.Marshal(e)
		if strings.Contains(string(b), "do-not-leak-me") {
			t.Fatal("audit log leaked an env value")
		}
	}
	if refused < 3 {
		t.Errorf("want at least 3 refusals in the audit log, got %d", refused)
	}
}

func writeComposeNoVolume(t *testing.T, dir, project string) {
	src := fmt.Sprintf(`name: %s
services:
  app:
    image: alpine:3.20
    command: ["sh", "-c", "sleep 100000"]
    environment:
      API_TOKEN: do-not-leak-me
`, project)
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
}

func inspect(t *testing.T, name, format string) string {
	out, err := exec.Command("docker", "inspect", "-f", format, name).Output()
	if err != nil {
		t.Fatalf("docker inspect %s: %v", name, err)
	}
	return strings.TrimSpace(string(out))
}

func volumeExists(name string) bool {
	return exec.Command("docker", "volume", "inspect", name).Run() == nil
}

func cleanup(project string) {
	ids, _ := exec.Command("docker", "ps", "-aq", "--filter", "label=d2d.project="+project).Output()
	for _, id := range strings.Fields(string(ids)) {
		_ = exec.Command("docker", "rm", "-f", id).Run()
	}
	vols, _ := exec.Command("docker", "volume", "ls", "-q", "--filter", "label=d2d.project="+project).Output()
	for _, v := range strings.Fields(string(vols)) {
		_ = exec.Command("docker", "volume", "rm", "-f", v).Run()
	}
	nets, _ := exec.Command("docker", "network", "ls", "-q", "--filter", "label=d2d.project="+project).Output()
	for _, n := range strings.Fields(string(nets)) {
		_ = exec.Command("docker", "network", "rm", n).Run()
	}
}
