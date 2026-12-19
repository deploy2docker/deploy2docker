package mcpserver

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/deploy2docker/deploy2docker/internal/deploy"
	"github.com/deploy2docker/deploy2docker/internal/store"
)

// TestApproveInClient checks that, when the policy opts in, a person can
// approve a plan through the MCP client's elicitation form, and that a
// declined, cancelled or mistyped answer and a denied plan never apply.
func TestApproveInClient(t *testing.T) {
	if os.Getenv("D2D_E2E") == "" {
		t.Skip("set D2D_E2E=1 to run against a local Docker daemon")
	}
	// 2026-07-28 answers through multi round-trip input requests; older
	// clients get a plain elicitation/create request.
	for _, v := range []string{"", "2025-11-25"} {
		name := v
		if name == "" {
			name = "latest"
		}
		t.Run(name, func(t *testing.T) { approveInClient(t, v) })
	}
}

func approveInClient(t *testing.T, protocol string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	project := fmt.Sprintf("d2delicit%d", time.Now().UnixNano()%1_000_000)
	dir := t.TempDir()
	src := fmt.Sprintf(`name: %s
services:
  app:
    image: alpine:3.20
    command: ["sh", "-c", "sleep 100000"]
    environment:
      API_TOKEN: do-not-leak-me
    volumes: ["data:/data"]
volumes:
  data: {}
`, project)
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	policySrc := `hosts:
  test: {ssh: local}
auto: [create_network, create_volume]
needs_approval: [add_service]
deny: [remove_volume]
mcp:
  approve_in_client: true
`
	if err := os.WriteFile(filepath.Join(dir, "d2d-policy.yaml"), []byte(policySrc), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanup(project) })

	// The fake person answers each form with the next scripted reply.
	var mu sync.Mutex
	var asked []string
	var reply func(msg string) *mcp.ElicitResult
	client := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "test"}, &mcp.ClientOptions{
		ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			mu.Lock()
			defer mu.Unlock()
			asked = append(asked, req.Params.Message)
			return reply(req.Params.Message), nil
		},
	})
	srv := New(deploy.Config{Dir: dir, StartupWait: time.Second}, "test")
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := client.Connect(ctx, ct, &mcp.ClientSessionOptions{ProtocolVersion: protocol})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	call := func(tool string, args map[string]any) (string, bool) {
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
		return text, res.IsError
	}
	planID := func(text string) string {
		i := strings.Index(text, `"plan_id":"`)
		if i < 0 {
			t.Fatalf("no plan id in %s", text)
		}
		return text[i+11 : i+23]
	}

	text, _ := call("plan", nil)
	if !strings.Contains(text, "approve it in this client") {
		t.Fatalf("plan should say the user is asked in the client: %s", text)
	}
	id := planID(text)

	for _, tc := range []struct {
		name  string
		reply *mcp.ElicitResult
	}{
		{"decline", &mcp.ElicitResult{Action: "decline"}},
		{"cancel", &mcp.ElicitResult{Action: "cancel"}},
		{"wrong code", &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": "zzzzzz"}}},
	} {
		reply = func(string) *mcp.ElicitResult { return tc.reply }
		if text, isErr := call("apply", map[string]any{"plan_id": id}); !isErr || !strings.Contains(text, "needs human approval") {
			t.Fatalf("%s: apply must be refused: %s", tc.name, text)
		}
		if containerExists(project + "-app") {
			t.Fatalf("%s: container was created", tc.name)
		}
	}

	reply = func(msg string) *mcp.ElicitResult {
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": id[:6]}}
	}
	if text, isErr := call("apply", map[string]any{"plan_id": id}); isErr {
		t.Fatalf("approved apply: %s", text)
	}
	if !containerExists(project + "-app") {
		t.Fatal("container missing after approved apply")
	}
	for _, m := range asked {
		if strings.Contains(m, "do-not-leak-me") {
			t.Fatal("approval form leaked an env value")
		}
		if !strings.Contains(m, id) || !strings.Contains(m, "add") {
			t.Fatalf("approval form lacks the plan: %s", m)
		}
	}

	// A denied plan never reaches the person.
	asked = nil
	writeComposeNoVolume(t, dir, project)
	text, _ = call("plan", map[string]any{"prune_volumes": true})
	if !strings.Contains(text, `"decision":"deny"`) {
		t.Fatalf("prune plan: %s", text)
	}
	if text, isErr := call("apply", map[string]any{"plan_id": planID(text)}); !isErr || !strings.Contains(text, "denies") {
		t.Fatalf("denied plan must be refused: %s", text)
	}
	if len(asked) != 0 {
		t.Fatal("a denied plan was offered for approval")
	}

	s, err := store.Open(filepath.Join(dir, ".d2d"))
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := s.ReadAudit(0)
	declined, via := 0, false
	for _, e := range entries {
		if e.Event == "approval_declined" {
			declined++
		}
		if d, ok := e.Detail.(map[string]any); ok && e.Event == "approve" && d["via"] == "mcp-client" {
			via = true
		}
	}
	if declined != 3 || !via {
		t.Fatalf("audit: %d declined, approve via client %v", declined, via)
	}
}

func containerExists(name string) bool {
	return exec.Command("docker", "inspect", name).Run() == nil
}
