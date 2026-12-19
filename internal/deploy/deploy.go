// Package deploy ties compose, policy, plans, snapshots and the audit log
// together. The CLI and the MCP server are thin layers over it.
package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/deploy2docker/deploy2docker/internal/compose"
	"github.com/deploy2docker/deploy2docker/internal/engine"
	"github.com/deploy2docker/deploy2docker/internal/plan"
	"github.com/deploy2docker/deploy2docker/internal/policy"
	"github.com/deploy2docker/deploy2docker/internal/registryauth"
	"github.com/deploy2docker/deploy2docker/internal/spec"
	"github.com/deploy2docker/deploy2docker/internal/sshconn"
	"github.com/deploy2docker/deploy2docker/internal/store"
)

// Errors callers can test for.
var (
	ErrNeedsApproval = errors.New("plan needs human approval")
	ErrDenied        = errors.New("plan contains actions the policy denies")
	ErrDrift         = errors.New("the server changed since this plan was made")
	ErrApplied       = errors.New("plan was already applied")
)

// Config locates the project and the server.
type Config struct {
	Dir         string // project directory; default "."
	ComposeFile string // default: first of compose.yaml, ...
	PolicyFile  string // default: <Dir>/d2d-policy.yaml
	Host        string // host name from the policy, or an address
	Socket      string // remote docker socket override
	SSH         sshconn.Options
	Actor       string // "cli" or "mcp"
	Log         io.Writer
	StartupWait time.Duration // 0 = engine default
	NoUpload    bool          // never upload images from the local Docker
}

// Session is an open connection to one project on one host.
type Session struct {
	Project *compose.Project
	Policy  *policy.Policy
	Store   *store.Store
	Engine  *engine.Engine
	Host    string
	actor   string
	user    string
	log     io.Writer

	noUpload   bool
	local      *engine.Local
	localTried bool
}

// Open loads the project and policy and connects to the host.
func Open(ctx context.Context, c Config) (*Session, error) {
	if c.Dir == "" {
		c.Dir = "."
	}
	if c.Log == nil {
		c.Log = io.Discard
	}
	if c.Actor == "" {
		c.Actor = "cli"
	}
	cf := c.ComposeFile
	if cf == "" {
		var err error
		if cf, err = compose.Find(c.Dir); err != nil {
			return nil, err
		}
	}
	proj, err := compose.Load(cf, os.LookupEnv)
	if err != nil {
		return nil, err
	}
	pf := c.PolicyFile
	if pf == "" {
		pf = filepath.Join(c.Dir, policy.DefaultFile)
	}
	pol, err := policy.Load(pf)
	if err != nil {
		return nil, err
	}
	addr, socket, err := pol.ResolveHost(c.Host)
	if err != nil {
		return nil, err
	}
	if c.Socket != "" {
		socket = c.Socket
	}
	st, err := store.Open(filepath.Join(c.Dir, ".d2d"))
	if err != nil {
		return nil, err
	}
	eng, err := engine.Connect(addr, engine.ConnectOptions{SSH: c.SSH, Socket: socket})
	if err != nil {
		return nil, err
	}
	eng.Log = c.Log
	eng.Auth = (&registryauth.Resolver{}).For
	if c.StartupWait != 0 {
		eng.StartupWait = c.StartupWait
	}
	if err := eng.Ping(ctx); err != nil {
		eng.Close()
		return nil, err
	}
	u := "unknown"
	if cu, err := user.Current(); err == nil {
		u = cu.Username
	}
	return &Session{Project: proj, Policy: pol, Store: st, Engine: eng, Host: addr, actor: c.Actor, user: u, log: c.Log, noUpload: c.NoUpload}, nil
}

// Close releases the connections.
func (s *Session) Close() {
	s.Engine.Close()
	s.local.Close()
}

func (s *Session) localDocker(ctx context.Context) *engine.Local {
	if s.noUpload {
		return nil
	}
	if !s.localTried {
		s.localTried = true
		// The local daemon may be the deploy target itself; uploading to it
		// would be a no-op, but connecting twice is harmless.
		s.local = engine.ConnectLocal(ctx)
		if s.local != nil {
			s.local.Auth = s.Engine.Auth
		}
	}
	return s.local
}

// uploads lists images the plan uses that were built locally and are not
// on the server in the same version.
func (s *Session) uploads(ctx context.Context, pl *plan.Plan) []plan.Upload {
	l := s.localDocker(ctx)
	if l == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []plan.Upload
	for _, a := range pl.Actions {
		if a.Spec == nil || seen[a.Spec.Image] {
			continue
		}
		ref := a.Spec.Image
		seen[ref] = true
		li, ok := l.Image(ctx, ref)
		if !ok || s.Engine.RemoteImageID(ctx, ref) == li.ID || l.InRegistry(ctx, ref) {
			continue
		}
		out = append(out, plan.Upload{Image: ref, LocalID: li.ID})
	}
	return out
}

func (s *Session) logf(format string, a ...any) { fmt.Fprintf(s.log, format+"\n", a...) }

func (s *Session) audit(planID, event string, detail any, err error) {
	e := store.Entry{Actor: s.actor, User: s.user, Host: s.Host, Project: s.Project.Name, PlanID: planID, Event: event, Detail: detail}
	if err != nil {
		e.Error = err.Error()
	}
	if aerr := s.Store.Audit(e); aerr != nil {
		s.logf("warning: could not write audit log: %v", aerr)
	}
}

// State reads what is running for the project.
func (s *Session) State(ctx context.Context) (plan.State, error) {
	var st plan.State
	var err error
	if st.Services, err = s.Engine.Services(ctx, s.Project.Name); err != nil {
		return st, err
	}
	if st.Volumes, err = s.Engine.Volumes(ctx, s.Project.Name); err != nil {
		return st, err
	}
	if st.Networks, err = s.Engine.Networks(ctx, s.Project.Name); err != nil {
		return st, err
	}
	if st.Proxy, err = s.Engine.ProxyRunning(ctx); err != nil {
		return st, err
	}
	return st, nil
}

// Planned is a stored plan with its policy verdict.
type Planned struct {
	Plan    *plan.Plan     `json:"plan"`
	Verdict policy.Verdict `json:"verdict"`
}

func (s *Session) record(ctx context.Context, pl *plan.Plan, st plan.State) (*Planned, error) {
	if up := s.uploads(ctx, pl); len(up) > 0 {
		pl.SetUploads(up)
	}
	v := s.Policy.Evaluate(pl, st)
	if !pl.Empty() {
		if err := s.Store.SavePlan(pl); err != nil {
			return nil, err
		}
	}
	s.audit(pl.ID, "plan", map[string]any{"plan": pl.Redacted(), "decision": v.Decision.String()}, nil)
	return &Planned{Plan: pl, Verdict: v}, nil
}

// Plan diffs the compose file against the server.
func (s *Session) Plan(ctx context.Context, o plan.Options) (*Planned, error) {
	st, err := s.State(ctx)
	if err != nil {
		return nil, err
	}
	pl := plan.Compute(s.Project, st, s.Host, o)
	s.addRebuilt(ctx, pl, st)
	return s.record(ctx, pl, st)
}

// addRebuilt adds an update for services whose spec is unchanged but whose
// image was rebuilt locally under the same tag (for example myapp:dev).
func (s *Session) addRebuilt(ctx context.Context, pl *plan.Plan, st plan.State) {
	l := s.localDocker(ctx)
	if l == nil {
		return
	}
	touched := map[string]bool{}
	for _, a := range pl.Actions {
		touched[a.Service] = true
	}
	for _, svc := range s.Project.Services {
		o, ok := st.Services[svc.Name]
		if !ok || touched[svc.Name] || o.SpecHash != svc.Hash() || o.ImageID == "" {
			continue
		}
		li, ok := l.Image(ctx, svc.Image)
		if !ok || li.ID == o.ImageID || l.InRegistry(ctx, svc.Image) {
			continue
		}
		svc := svc
		pl.Add(plan.Action{Kind: plan.UpdateImage, Service: svc.Name, Spec: &svc,
			Summary: fmt.Sprintf("update %s: local image %s was rebuilt", svc.Name, svc.Image),
			Changes: []string{"image id: " + short(o.ImageID) + " -> " + short(li.ID)}})
	}
}

func short(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func (s *Session) service(name string) (spec.Service, error) {
	for _, svc := range s.Project.Services {
		if svc.Name == name {
			return svc, nil
		}
	}
	return spec.Service{}, fmt.Errorf("no service %q in the compose file", name)
}

// PlanRun plans a one-off command in a service's image (for example a
// database migration).
func (s *Session) PlanRun(ctx context.Context, service string, cmd []string) (*Planned, error) {
	if len(cmd) == 0 {
		return nil, errors.New("no command given")
	}
	svc, err := s.service(service)
	if err != nil {
		return nil, err
	}
	st, err := s.State(ctx)
	if err != nil {
		return nil, err
	}
	a := plan.Action{Kind: plan.RunCommand, Service: service, Spec: &svc, Command: cmd,
		Summary: fmt.Sprintf("run %q in a one-off %s container", strings.Join(cmd, " "), service)}
	return s.record(ctx, plan.NewManual(s.Project.Name, s.Host, st, []plan.Action{a}), st)
}

// PlanRestart plans restarting services (all when none are given).
func (s *Session) PlanRestart(ctx context.Context, services []string) (*Planned, error) {
	st, err := s.State(ctx)
	if err != nil {
		return nil, err
	}
	names, err := pick(st, services)
	if err != nil {
		return nil, err
	}
	var acts []plan.Action
	for _, n := range names {
		acts = append(acts, plan.Action{Kind: plan.Restart, Service: n, Summary: "restart " + n})
	}
	return s.record(ctx, plan.NewManual(s.Project.Name, s.Host, st, acts), st)
}

// PlanRollback plans putting services back to the spec they ran before
// their last deploy (all services that have one when none are given).
func (s *Session) PlanRollback(ctx context.Context, services []string) (*Planned, error) {
	st, err := s.State(ctx)
	if err != nil {
		return nil, err
	}
	names, err := pick(st, services)
	if err != nil {
		return nil, err
	}
	var acts []plan.Action
	for _, n := range names {
		o := st.Services[n]
		if o.Previous == nil {
			if len(services) > 0 {
				return nil, fmt.Errorf("%s has no previous deploy to roll back to", n)
			}
			continue
		}
		prev := *o.Previous
		// Same tag as now (a rebuilt or re-pushed image): pin the exact
		// image the old container ran, or the rollback would change nothing.
		if o.PreviousPin != "" && (prev.Image == o.Spec.Image || strings.HasPrefix(prev.Image, "d2d-keep/")) {
			prev.Image = o.PreviousPin
		}
		a := plan.Action{Kind: plan.Rollback, Service: n, Spec: &prev,
			Summary: fmt.Sprintf("roll back %s to %s", n, prev.Image)}
		for _, f := range o.Spec.Diff(prev) {
			if f == "image" {
				a.Changes = append(a.Changes, "image: "+o.Spec.Image+" -> "+prev.Image)
			} else if f == "env" {
				a.Changes = append(a.Changes, "env: "+strings.Join(spec.EnvChanges(o.Spec.Env, prev.Env), " "))
			} else {
				a.Changes = append(a.Changes, f+" changed")
			}
		}
		acts = append(acts, a)
	}
	if len(acts) == 0 {
		return nil, errors.New("nothing to roll back: no service has a previous deploy")
	}
	return s.record(ctx, plan.NewManual(s.Project.Name, s.Host, st, acts), st)
}

// PlanRestore plans restoring a volume from a snapshot.
func (s *Session) PlanRestore(ctx context.Context, snapshot string) (*Planned, error) {
	snaps, err := s.Engine.Snapshots(ctx, s.Project.Name)
	if err != nil {
		return nil, err
	}
	for _, sn := range snaps {
		if sn.Name == snapshot {
			st, err := s.State(ctx)
			if err != nil {
				return nil, err
			}
			a := plan.Action{Kind: plan.RestoreSnapshot, Target: sn.Name, Volume: sn.Source,
				Summary: fmt.Sprintf("restore volume %s from snapshot %s (taken %s); current contents are replaced", sn.Source, sn.Name, sn.Created.Format(time.RFC3339))}
			return s.record(ctx, plan.NewManual(s.Project.Name, s.Host, st, []plan.Action{a}), st)
		}
	}
	return nil, fmt.Errorf("no snapshot %q for project %s", snapshot, s.Project.Name)
}

func pick(st plan.State, services []string) ([]string, error) {
	if len(services) == 0 {
		var all []string
		for n := range st.Services {
			all = append(all, n)
		}
		sort.Strings(all)
		return all, nil
	}
	for _, n := range services {
		if _, ok := st.Services[n]; !ok {
			return nil, fmt.Errorf("service %q is not running on the server", n)
		}
	}
	return services, nil
}

// Approve records a human approval. The CLI only calls this after an
// interactive confirmation; the MCP server never does.
func (s *Session) Approve(planID string, allowDenied bool) (*plan.Plan, error) {
	return s.approve(planID, allowDenied, "terminal")
}

func (s *Session) approve(planID string, allowDenied bool, via string) (*plan.Plan, error) {
	pl, err := s.Store.LoadPlan(planID)
	if err != nil {
		return nil, err
	}
	a := store.Approval{PlanID: pl.ID, ApprovedBy: s.user, At: time.Now().UTC(), AllowDeny: allowDenied, Via: via}
	if err := s.Store.Approve(a); err != nil {
		return nil, err
	}
	s.audit(pl.ID, "approve", map[string]any{"allow_denied": allowDenied, "via": via}, nil)
	return pl, nil
}

// PendingApproval returns the plan and its verdict when the plan could be
// applied now except that it needs a person's approval: it is for this
// project and host, not applied yet, the server has not drifted, the policy
// says needs_approval (never deny), and no approval exists. Otherwise it
// returns nil, and Apply reports the real reason.
func (s *Session) PendingApproval(ctx context.Context, planID string) (*plan.Plan, *policy.Verdict, error) {
	pl, err := s.Store.LoadPlan(planID)
	if err != nil {
		return nil, nil, err
	}
	if pl.Project != s.Project.Name || pl.Host != s.Host || s.Store.Applied(pl.ID) {
		return nil, nil, nil
	}
	st, err := s.State(ctx)
	if err != nil {
		return nil, nil, err
	}
	if st.Hash() != pl.StateHash {
		return nil, nil, nil
	}
	v := s.Policy.Evaluate(pl, st)
	if v.Decision != policy.NeedsApproval {
		return nil, nil, nil
	}
	if appr, err := s.Store.Approval(pl.ID); err != nil || appr != nil {
		return nil, nil, err
	}
	return pl, &v, nil
}

// ApproveInClient records an approval a person gave in the MCP client. It
// re-checks that the plan still only needs approval, so it can never
// approve a denied plan.
func (s *Session) ApproveInClient(ctx context.Context, planID string) error {
	if !s.Policy.MCP.ApproveInClient {
		return errors.New("approval in the MCP client is turned off in the policy (mcp.approve_in_client)")
	}
	pl, _, err := s.PendingApproval(ctx, planID)
	if err != nil {
		return err
	}
	if pl == nil {
		return fmt.Errorf("plan %s does not need an approval that can be given here", planID)
	}
	_, err = s.approve(pl.ID, false, "mcp-client")
	return err
}

// RecordApprovalDeclined writes an audit entry for an approval request the
// person declined or answered wrongly.
func (s *Session) RecordApprovalDeclined(planID, why string) {
	s.audit(planID, "approval_declined", map[string]any{"via": "mcp-client", "reason": why}, nil)
}

// Result describes an apply.
type Result struct {
	PlanID    string            `json:"plan_id"`
	Done      []string          `json:"done"`
	Snapshots []engine.Snapshot `json:"snapshots,omitempty"`
	Pruned    []string          `json:"pruned_snapshots,omitempty"`
	Uploaded  []string          `json:"uploaded,omitempty"`
	Output    []string          `json:"output,omitempty"`
}

// Apply runs a stored plan after checking drift, policy and approvals.
func (s *Session) Apply(ctx context.Context, planID string) (*Result, error) {
	pl, err := s.Store.LoadPlan(planID)
	if err != nil {
		return nil, err
	}
	res := &Result{PlanID: pl.ID}
	fail := func(event string, err error) (*Result, error) {
		s.audit(pl.ID, event, nil, err)
		return res, err
	}
	if pl.Project != s.Project.Name || pl.Host != s.Host {
		return fail("refused", fmt.Errorf("plan %s is for %s on %s, not %s on %s", pl.ID, pl.Project, pl.Host, s.Project.Name, s.Host))
	}
	if s.Store.Applied(pl.ID) {
		return fail("refused", ErrApplied)
	}
	st, err := s.State(ctx)
	if err != nil {
		return fail("error", err)
	}
	if st.Hash() != pl.StateHash {
		return fail("refused", fmt.Errorf("%w; run plan again", ErrDrift))
	}
	v := s.Policy.Evaluate(pl, st)
	appr, err := s.Store.Approval(pl.ID)
	if err != nil {
		return fail("error", err)
	}
	switch v.Decision {
	case policy.Deny:
		if appr == nil || !appr.AllowDeny || s.actor != "cli" {
			return fail("refused", fmt.Errorf("%w: %s", ErrDenied, strings.Join(v.Reasons, "; ")))
		}
	case policy.NeedsApproval:
		if appr == nil {
			return fail("refused", fmt.Errorf("%w: %s. A person must run: d2d approve %s", ErrNeedsApproval, strings.Join(v.Reasons, "; "), pl.ID))
		}
	}
	s.audit(pl.ID, "apply_start", map[string]any{"decision": v.Decision.String(), "approved_by": approver(appr)}, nil)

	for _, up := range pl.Uploads {
		l := s.localDocker(ctx)
		li, ok := l.Image(ctx, up.Image)
		if !ok || li.ID != up.LocalID {
			return fail("refused", fmt.Errorf("local image %s changed since the plan was made; run plan again", up.Image))
		}
		if s.Engine.RemoteImageID(ctx, up.Image) == up.LocalID {
			s.Engine.MarkPreloaded(up.Image)
			continue
		}
		s.logf("upload %s from local Docker", up.Image)
		n, err := s.Engine.Upload(ctx, l, up.Image)
		s.audit(pl.ID, "upload", map[string]any{"image": up.Image, "local_id": up.LocalID, "bytes": n}, err)
		if err != nil {
			return res, fmt.Errorf("upload failed, nothing was changed: %w", err)
		}
		res.Uploaded = append(res.Uploaded, up.Image)
	}

	for _, vol := range v.Snapshot {
		s.logf("snapshot %s", vol)
		snap, err := s.Engine.TakeSnapshot(ctx, s.Project.Name, vol, pl.ID)
		if err != nil {
			return fail("error", fmt.Errorf("snapshot before apply failed, nothing was changed: %w", err))
		}
		res.Snapshots = append(res.Snapshots, snap)
		s.audit(pl.ID, "snapshot", snap, nil)
		pruned, err := s.Engine.PruneSnapshots(ctx, s.Project.Name, vol, s.Policy.SnapshotBefore.KeepCount())
		if err != nil {
			s.logf("warning: %v", err)
		}
		if len(pruned) > 0 {
			res.Pruned = append(res.Pruned, pruned...)
			s.audit(pl.ID, "snapshot_pruned", pruned, nil)
		}
	}

	// Mark before running so an interrupted apply is never replayed blindly.
	if err := s.Store.MarkApplied(pl.ID); err != nil {
		return fail("error", err)
	}
	for i, a := range pl.Actions {
		s.logf("[%d/%d] %s", i+1, len(pl.Actions), a.Summary)
		out, err := s.run(ctx, a, st)
		if out != "" {
			res.Output = append(res.Output, out)
		}
		red := a
		if red.Spec != nil {
			r := red.Spec.Redacted()
			red.Spec = &r
		}
		s.audit(pl.ID, "action", red, err)
		if err != nil {
			msg := fmt.Errorf("step %d (%s) failed: %w", i+1, a.Summary, err)
			if len(res.Snapshots) > 0 {
				msg = fmt.Errorf("%w. Snapshots taken before this apply: %s", msg, snapNames(res.Snapshots))
			}
			s.audit(pl.ID, "apply_failed", nil, msg)
			return res, msg
		}
		res.Done = append(res.Done, a.Summary)
	}
	s.audit(pl.ID, "apply_done", map[string]any{"steps": len(res.Done)}, nil)
	return res, nil
}

func approver(a *store.Approval) string {
	if a == nil {
		return ""
	}
	if a.Via != "" {
		return a.ApprovedBy + " via " + a.Via
	}
	return a.ApprovedBy
}

func snapNames(sn []engine.Snapshot) string {
	n := make([]string, len(sn))
	for i, x := range sn {
		n[i] = x.Name
	}
	return strings.Join(n, ", ")
}

func (s *Session) run(ctx context.Context, a plan.Action, st plan.State) (string, error) {
	p := s.Project.Name
	switch a.Kind {
	case plan.SetupProxy:
		return "", s.Engine.SetupProxy(ctx, engine.ProxyOptions{Image: s.Policy.Proxy.Image, Email: s.Policy.Proxy.Email, HTTPPort: s.Policy.Proxy.HTTPPort, HTTPSPort: s.Policy.Proxy.HTTPSPort})
	case plan.CreateNetwork:
		return "", s.Engine.CreateNetwork(ctx, p, a.Target)
	case plan.CreateVolume:
		return "", s.Engine.CreateVolume(ctx, p, a.Target)
	case plan.AddService, plan.UpdateImage, plan.ChangeEnv, plan.ChangeConfig, plan.Rollback:
		var old *engine.Observed
		if o, ok := st.Services[a.Service]; ok {
			old = &o
		}
		return "", s.Engine.Deploy(ctx, p, *a.Spec, old)
	case plan.RemoveService:
		o, ok := st.Services[a.Service]
		if !ok {
			return "", nil
		}
		return "", s.Engine.Remove(ctx, o)
	case plan.RemoveVolume:
		return "", s.Engine.RemoveVolume(ctx, a.Target)
	case plan.Restart:
		return "", s.Engine.Restart(ctx, p, a.Service)
	case plan.RunCommand:
		code, out, err := s.Engine.RunOnce(ctx, p, *a.Spec, a.Command)
		if err != nil {
			return out, err
		}
		if code != 0 {
			return out, fmt.Errorf("command exited with code %d", code)
		}
		return out, nil
	case plan.RestoreSnapshot:
		stopped, err := s.Engine.StopServicesUsing(ctx, a.Volume)
		if err != nil {
			return "", err
		}
		rerr := s.Engine.RestoreSnapshot(ctx, engine.Snapshot{Name: a.Target, Source: a.Volume})
		serr := s.Engine.StartContainers(ctx, stopped)
		return "", errors.Join(rerr, serr)
	}
	return "", fmt.Errorf("unknown action %q", a.Kind)
}

// ServiceStatus is one row of Status.
type ServiceStatus struct {
	Service     string   `json:"service"`
	Domains     []string `json:"domains,omitempty"`
	Image       string   `json:"image"`
	State       string   `json:"state"`
	Status      string   `json:"status"`
	InSync      bool     `json:"in_sync"`
	CanRollback bool     `json:"can_rollback"`
}

// StatusReport summarizes the project on the server.
type StatusReport struct {
	Project   string          `json:"project"`
	Host      string          `json:"host"`
	Policy    string          `json:"policy"`
	Services  []ServiceStatus `json:"services"`
	Missing   []string        `json:"missing,omitempty"` // in compose, not on server
	Proxy     bool            `json:"proxy"`
	Snapshots int             `json:"snapshots"`
}

// Status reports what is running and whether it matches the compose file.
func (s *Session) Status(ctx context.Context) (*StatusReport, error) {
	st, err := s.State(ctx)
	if err != nil {
		return nil, err
	}
	r := &StatusReport{Project: s.Project.Name, Host: s.Host, Policy: s.Policy.Source}
	desired := map[string]spec.Service{}
	for _, svc := range s.Project.Services {
		desired[svc.Name] = svc
		if _, ok := st.Services[svc.Name]; !ok {
			r.Missing = append(r.Missing, svc.Name)
		}
	}
	var names []string
	for n := range st.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		o := st.Services[n]
		d, inCompose := desired[n]
		r.Services = append(r.Services, ServiceStatus{
			Service: n, Domains: o.Spec.Domains, Image: o.Spec.Image, State: o.State, Status: o.Status,
			InSync: inCompose && d.Hash() == o.SpecHash, CanRollback: o.Previous != nil,
		})
	}
	snaps, err := s.Engine.Snapshots(ctx, s.Project.Name)
	if err != nil {
		return nil, err
	}
	r.Snapshots = len(snaps)
	r.Proxy = st.Proxy
	return r, nil
}

// Logs returns the last n lines of a service's logs.
func (s *Session) Logs(ctx context.Context, service string, n int, w io.Writer) error {
	if n <= 0 {
		n = 100
	}
	return s.Engine.Logs(ctx, s.Project.Name, service, n, w)
}

// Snapshots lists the project's snapshots.
func (s *Session) Snapshots(ctx context.Context) ([]engine.Snapshot, error) {
	return s.Engine.Snapshots(ctx, s.Project.Name)
}
