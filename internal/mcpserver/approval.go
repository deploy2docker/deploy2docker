package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/deploy2docker/deploy2docker/internal/deploy"
	"github.com/deploy2docker/deploy2docker/internal/plan"
	"github.com/deploy2docker/deploy2docker/internal/policy"
)

// codeLen is how many characters of the plan ID the person types to approve,
// the same as d2d approve in a terminal.
const codeLen = 6

// canAskInClient reports whether a needs_approval plan can be approved by the
// person inside the MCP client: the policy opts in and the client supports
// form elicitation.
func canAskInClient(req *mcp.CallToolRequest, s *deploy.Session) bool {
	if !s.Policy.MCP.ApproveInClient || req == nil || req.Session == nil {
		return false
	}
	ip := req.Session.InitializeParams()
	if ip == nil || ip.Capabilities == nil || ip.Capabilities.Elicitation == nil {
		return false
	}
	// An empty elicitation capability means form support (MCP 2025-06-18).
	e := ip.Capabilities.Elicitation
	return e.Form != nil || e.URL == nil
}

// askInClient asks the person, through the client's own UI, to approve a plan
// that needs approval. It returns a result asking the client for input when
// the question has not been answered yet, nil when the call may go on to
// Apply (approved, or nothing this step can approve: Apply then reports why),
// or an error when the person did not approve.
//
// The question goes to the person, not to the model: MCP clients show
// elicitation forms to the user. The person types the first characters of the
// plan ID, as with d2d approve, so a stray click does not approve. The form is
// sent as a multi round-trip input request (SEP-2322); the SDK turns it into a
// plain elicitation for clients on older protocol versions.
func askInClient(ctx context.Context, req *mcp.CallToolRequest, s *deploy.Session, planID string) (*mcp.CallToolResult, error) {
	if !canAskInClient(req, s) {
		return nil, nil
	}
	pl, v, err := s.PendingApproval(ctx, planID)
	if err != nil || pl == nil {
		return nil, err
	}
	code := pl.ID[:codeLen]
	key := "approve-" + pl.ID
	answer, answered := req.Params.InputResponses[key]
	if !answered {
		return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{key: &mcp.ElicitParams{
			Mode:    "form",
			Message: approvalMessage(pl, v),
			RequestedSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"confirm": map[string]any{
						"type":        "string",
						"title":       "Approval code",
						"description": fmt.Sprintf("Type %s to approve this plan", code),
					},
				},
				"required": []string{"confirm"},
			},
		}}}, nil
	}
	res, ok := answer.(*mcp.ElicitResult)
	if !ok || res == nil {
		return nil, fmt.Errorf("unexpected answer to the approval form. A person can run: d2d approve %s", pl.ID)
	}
	if res.Action != "accept" {
		s.RecordApprovalDeclined(pl.ID, res.Action)
		return nil, fmt.Errorf("%w: the user did not approve plan %s (%s). Do not retry unless they ask", deploy.ErrNeedsApproval, pl.ID, res.Action)
	}
	got, _ := res.Content["confirm"].(string)
	if strings.TrimSpace(got) != code {
		s.RecordApprovalDeclined(pl.ID, "wrong code")
		return nil, fmt.Errorf("%w: the approval code for plan %s did not match", deploy.ErrNeedsApproval, pl.ID)
	}
	return nil, s.ApproveInClient(ctx, pl.ID)
}

// approvalMessage is what the person sees: the plan's actions, what needs
// approval, snapshots and uploads. Environment values are never included.
func approvalMessage(pl *plan.Plan, v *policy.Verdict) string {
	var b strings.Builder
	fmt.Fprintf(&b, "deploy2docker plan %s for %s on %s needs your approval.\n\n", pl.ID, pl.Project, pl.Host)
	red := pl.Redacted()
	for i, a := range red.Actions {
		mark := "  "
		if i < len(v.Actions) && v.Actions[i].Decision == policy.NeedsApproval {
			mark = "! "
		}
		fmt.Fprintf(&b, "%s%s\n", mark, a.Summary)
		for _, c := range a.Changes {
			fmt.Fprintf(&b, "     %s\n", c)
		}
	}
	for _, u := range red.Uploads {
		fmt.Fprintf(&b, "  upload %s from local Docker\n", u.Image)
	}
	if len(v.Snapshot) > 0 {
		fmt.Fprintf(&b, "\nSnapshots first: %s\n", strings.Join(v.Snapshot, ", "))
	}
	for _, w := range red.Warnings {
		fmt.Fprintf(&b, "Warning: %s\n", w)
	}
	b.WriteString("\n! marks the steps that need approval.")
	return b.String()
}
