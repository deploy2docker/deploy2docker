// Package mcpserver exposes deploy2docker to AI agents over MCP (stdio).
//
// Agents can look, plan, apply and roll back. They cannot approve: a plan
// that needs a human stops with instructions for the person, and actions
// the policy denies are always refused over MCP.
package mcpserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/deploy2docker/deploy2docker/internal/deploy"
	"github.com/deploy2docker/deploy2docker/internal/plan"
	"github.com/deploy2docker/deploy2docker/internal/policy"
)

// Instructions are sent to the client when it connects.
const Instructions = `deploy2docker deploys this project's compose file to a Docker server over SSH.
Workflow: call status, then plan, show the user the plan, then apply it by plan_id.
apply refuses when the server changed since the plan (plan again), when the plan needs a human
(the plan's "next" field says how: either the user is asked to approve inside this client when you call apply,
or they run the printed "d2d approve" command themselves; never approve on their behalf),
or when the policy denies an action (do not try to work around it).
Snapshots of data volumes are taken automatically before risky steps; rollback undoes the last deploy of a service.`

func boolPtr(b bool) *bool { return &b }

// Serve runs the MCP server on stdin/stdout until the client disconnects.
func Serve(ctx context.Context, cfg deploy.Config, version string) error {
	cfg.Actor = "mcp"
	cfg.Log = io.Discard // stdout carries the protocol
	s := New(cfg, version)
	return s.Run(ctx, &mcp.StdioTransport{})
}

// New builds the server; exported for tests.
func New(cfg deploy.Config, version string) *mcp.Server {
	cfg.Actor = "mcp"
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	h := &handlers{cfg: cfg}
	s := mcp.NewServer(&mcp.Implementation{Name: "deploy2docker", Version: version}, &mcp.ServerOptions{Instructions: Instructions})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "status",
		Description: "Show the project's services on the server: image, state, whether each matches the compose file, and whether it can be rolled back.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, h.status)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "logs",
		Description: "Return the most recent log lines of one service.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, h.logs)
	mcp.AddTool(s, &mcp.Tool{
		Name: "plan",
		Description: "Create a plan without changing anything. kind=deploy (default) diffs the compose file against the server; " +
			"kind=run plans a one-off command in a service image (e.g. a migration); kind=restart restarts services; " +
			"kind=restore restores a volume from a snapshot. Returns the plan id, every action with its policy decision " +
			"(auto, needs_approval, deny) and the volumes that will be snapshotted. Environment values are redacted.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, h.plan)
	mcp.AddTool(s, &mcp.Tool{
		Name: "apply",
		Description: "Apply a plan by id. Refused if the server changed since planning, if any action needs a human " +
			"approval that has not been given, or if the policy denies any action. Takes the configured snapshots first. If the policy allows approval in the " +
			"client, the user is asked to approve a plan that needs it before it runs.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(false)},
	}, h.apply)
	mcp.AddTool(s, &mcp.Tool{
		Name: "rollback",
		Description: "Put services (all, if none are named) back to the image and settings they ran before their last deploy. " +
			"Plans and, if the policy allows it automatically, applies in one call.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(false)},
	}, h.rollback)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "snapshots",
		Description: "List the volume snapshots taken for this project, newest first.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, h.snapshots)
	return s
}

type handlers struct{ cfg deploy.Config }

func (h *handlers) open(ctx context.Context) (*deploy.Session, error) {
	return deploy.Open(ctx, h.cfg)
}

type empty struct{}

func (h *handlers) status(ctx context.Context, _ *mcp.CallToolRequest, _ empty) (*mcp.CallToolResult, any, error) {
	s, err := h.open(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer s.Close()
	r, err := s.Status(ctx)
	return nil, r, err
}

type logsIn struct {
	Service string `json:"service" jsonschema:"service name from the compose file"`
	Tail    int    `json:"tail,omitempty" jsonschema:"number of lines, default 100, max 1000"`
}

type logsOut struct {
	Service string `json:"service"`
	Logs    string `json:"logs"`
}

func (h *handlers) logs(ctx context.Context, _ *mcp.CallToolRequest, in logsIn) (*mcp.CallToolResult, any, error) {
	if in.Service == "" {
		return nil, nil, errors.New("service is required")
	}
	if in.Tail <= 0 {
		in.Tail = 100
	}
	if in.Tail > 1000 {
		in.Tail = 1000
	}
	s, err := h.open(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer s.Close()
	var b bytes.Buffer
	if err := s.Logs(ctx, in.Service, in.Tail, &b); err != nil {
		return nil, nil, err
	}
	return nil, logsOut{Service: in.Service, Logs: b.String()}, nil
}

type planIn struct {
	Kind         string   `json:"kind,omitempty" jsonschema:"deploy (default), run, restart or restore"`
	PruneVolumes bool     `json:"prune_volumes,omitempty" jsonschema:"deploy only: also plan removing volumes no longer in the compose file"`
	Service      string   `json:"service,omitempty" jsonschema:"run only: the service whose image and settings to use"`
	Command      []string `json:"command,omitempty" jsonschema:"run only: command and arguments"`
	Services     []string `json:"services,omitempty" jsonschema:"restart only: services to restart (all if empty)"`
	Snapshot     string   `json:"snapshot,omitempty" jsonschema:"restore only: snapshot name from the snapshots tool"`
}

type planOut struct {
	PlanID   string         `json:"plan_id,omitempty"`
	Empty    bool           `json:"empty"`
	Decision string         `json:"decision"`
	Next     string         `json:"next"`
	Plan     *plan.Plan     `json:"plan"`
	Verdict  policy.Verdict `json:"verdict"`
}

func next(p *deploy.Planned, inClient bool) string {
	if p.Plan.Empty() {
		return "Nothing to do."
	}
	switch p.Verdict.Decision {
	case policy.Auto:
		return fmt.Sprintf("Show the plan to the user, then call apply with plan_id %s.", p.Plan.ID)
	case policy.NeedsApproval:
		if inClient {
			return fmt.Sprintf("This plan needs a human. Show it to the user, then call apply with plan_id %s: the user will be asked to approve it in this client.", p.Plan.ID)
		}
		return fmt.Sprintf("This plan needs a human. Ask the user to review it and run `d2d approve %s` in their terminal, then call apply with plan_id %s.", p.Plan.ID, p.Plan.ID)
	default:
		return "The policy denies part of this plan. Do not apply it or try to work around it; explain the denied actions to the user."
	}
}

func toPlanOut(p *deploy.Planned, inClient bool) planOut {
	return planOut{PlanID: p.Plan.ID, Empty: p.Plan.Empty(), Decision: p.Verdict.Decision.String(), Next: next(p, inClient), Plan: p.Plan.Redacted(), Verdict: p.Verdict}
}

func (h *handlers) plan(ctx context.Context, req *mcp.CallToolRequest, in planIn) (*mcp.CallToolResult, any, error) {
	s, err := h.open(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer s.Close()
	var p *deploy.Planned
	switch in.Kind {
	case "", "deploy":
		p, err = s.Plan(ctx, plan.Options{PruneVolumes: in.PruneVolumes})
	case "run":
		p, err = s.PlanRun(ctx, in.Service, in.Command)
	case "restart":
		p, err = s.PlanRestart(ctx, in.Services)
	case "restore":
		p, err = s.PlanRestore(ctx, in.Snapshot)
	default:
		err = fmt.Errorf("unknown kind %q: use deploy, run, restart or restore", in.Kind)
	}
	if err != nil {
		return nil, nil, err
	}
	if p.Plan.Empty() {
		p.Plan.ID = ""
	}
	return nil, toPlanOut(p, canAskInClient(req, s)), nil
}

type applyIn struct {
	PlanID string `json:"plan_id" jsonschema:"id returned by plan"`
}

func (h *handlers) apply(ctx context.Context, req *mcp.CallToolRequest, in applyIn) (*mcp.CallToolResult, any, error) {
	if in.PlanID == "" {
		return nil, nil, errors.New("plan_id is required")
	}
	s, err := h.open(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer s.Close()
	if ask, err := askInClient(ctx, req, s, in.PlanID); err != nil || ask != nil {
		return ask, nil, err
	}
	res, err := s.Apply(ctx, in.PlanID)
	if err != nil {
		return nil, nil, err
	}
	return nil, res, nil
}

type rollbackIn struct {
	Services []string `json:"services,omitempty" jsonschema:"services to roll back (all with a previous deploy if empty)"`
}

type rollbackOut struct {
	Plan   planOut        `json:"plan"`
	Result *deploy.Result `json:"result,omitempty"`
}

func (h *handlers) rollback(ctx context.Context, req *mcp.CallToolRequest, in rollbackIn) (*mcp.CallToolResult, any, error) {
	s, err := h.open(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer s.Close()
	p, err := s.PlanRollback(ctx, in.Services)
	if err != nil {
		return nil, nil, err
	}
	inClient := canAskInClient(req, s)
	out := rollbackOut{Plan: toPlanOut(p, inClient)}
	switch {
	case p.Plan.Empty():
		return nil, out, nil
	case p.Verdict.Decision == policy.NeedsApproval && inClient:
		if ask, err := askInClient(ctx, req, s, p.Plan.ID); err != nil || ask != nil {
			return ask, nil, err
		}
	case p.Verdict.Decision != policy.Auto:
		return nil, out, nil
	}
	res, err := s.Apply(ctx, p.Plan.ID)
	if err != nil {
		return nil, nil, err
	}
	out.Result = res
	out.Plan.Next = "Rolled back."
	return nil, out, nil
}

type snapshotsOut struct {
	Snapshots any `json:"snapshots"`
}

func (h *handlers) snapshots(ctx context.Context, _ *mcp.CallToolRequest, _ empty) (*mcp.CallToolResult, any, error) {
	s, err := h.open(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer s.Close()
	snaps, err := s.Snapshots(ctx)
	if err != nil {
		return nil, nil, err
	}
	return nil, snapshotsOut{Snapshots: snaps}, nil
}
