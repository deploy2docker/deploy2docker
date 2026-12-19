// Command d2d deploys compose apps to Docker hosts over SSH, with plans,
// policies, snapshots and an audit log, so AI agents can deploy safely.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/urfave/cli/v2"
	"golang.org/x/term"

	"github.com/deploy2docker/deploy2docker/internal/deploy"
	"github.com/deploy2docker/deploy2docker/internal/mcpserver"
	"github.com/deploy2docker/deploy2docker/internal/plan"
	"github.com/deploy2docker/deploy2docker/internal/policy"
	"github.com/deploy2docker/deploy2docker/internal/sshconn"
)

// Set by goreleaser.
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := newApp().RunContext(ctx, os.Args); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func newApp() *cli.App {
	return &cli.App{
		Name:    "d2d",
		Usage:   "deploy compose apps to your servers over SSH, safely enough to hand to an AI agent",
		Version: version,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "dir", Aliases: []string{"C"}, Value: ".", Usage: "project directory"},
			&cli.StringFlag{Name: "file", Aliases: []string{"f"}, Usage: "compose file (default: compose.yaml in --dir)"},
			&cli.StringFlag{Name: "policy", Usage: "policy file (default: d2d-policy.yaml in --dir)"},
			&cli.StringFlag{Name: "host", Aliases: []string{"H"}, EnvVars: []string{"D2D_HOST"}, Usage: "host name from the policy, ssh://user@host[:port], or \"local\""},
			&cli.StringFlag{Name: "socket", Usage: "Docker socket path on the server (default /var/run/docker.sock)"},
			&cli.StringFlag{Name: "ssh-key", EnvVars: []string{"D2D_SSH_KEY"}, Usage: "private key (default: ssh-agent, then ~/.ssh/id_*)"},
			&cli.StringFlag{Name: "known-hosts", EnvVars: []string{"D2D_KNOWN_HOSTS"}, Usage: "known_hosts file (default ~/.ssh/known_hosts)"},
			&cli.BoolFlag{Name: "insecure-ignore-host-key", Usage: "do not verify the server's SSH host key (testing only)"},
			&cli.DurationFlag{Name: "startup-wait", Value: 3 * time.Second, Usage: "how long a new container without a healthcheck must stay up before the old one is removed"},
			&cli.BoolFlag{Name: "no-upload", EnvVars: []string{"D2D_NO_UPLOAD"}, Usage: "never upload locally built images; the server must pull every image"},
		},
		Commands: []*cli.Command{
			{
				Name:      "plan",
				Usage:     "show what would change on the server and save the plan",
				ArgsUsage: " ",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "prune-volumes", Usage: "also plan removing volumes no longer in the compose file"},
					&cli.BoolFlag{Name: "json", Usage: "print the plan as JSON"},
				},
				Action: func(c *cli.Context) error {
					return withSession(c, func(s *deploy.Session) error {
						p, err := s.Plan(c.Context, plan.Options{PruneVolumes: c.Bool("prune-volumes")})
						if err != nil {
							return err
						}
						return show(c, p)
					})
				},
			},
			{
				Name:      "apply",
				Usage:     "apply a saved plan (checked against the policy and for drift)",
				ArgsUsage: "PLAN_ID",
				Action: func(c *cli.Context) error {
					if c.NArg() != 1 {
						return errors.New("usage: d2d apply PLAN_ID")
					}
					return withSession(c, func(s *deploy.Session) error {
						return apply(c, s, c.Args().First())
					})
				},
			},
			{
				Name:      "approve",
				Usage:     "approve a plan that needs a human (interactive only)",
				ArgsUsage: "PLAN_ID",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "allow-denied", Usage: "also allow actions the policy denies"},
				},
				Action: func(c *cli.Context) error {
					if c.NArg() != 1 {
						return errors.New("usage: d2d approve PLAN_ID")
					}
					return withSession(c, func(s *deploy.Session) error {
						pl, err := s.Store.LoadPlan(c.Args().First())
						if err != nil {
							return err
						}
						st, err := s.State(c.Context)
						if err != nil {
							return err
						}
						printPlan(os.Stdout, &deploy.Planned{Plan: pl.Redacted(), Verdict: s.Policy.Evaluate(pl, st)})
						if err := confirm(pl.ID, c.Bool("allow-denied")); err != nil {
							return err
						}
						if _, err := s.Approve(pl.ID, c.Bool("allow-denied")); err != nil {
							return err
						}
						fmt.Printf("Approved %s. Apply it with: d2d apply %s\n", pl.ID, pl.ID)
						return nil
					})
				},
			},
			{
				Name:  "deploy",
				Usage: "plan, then apply if the policy allows (asks for approval on a terminal)",
				Flags: []cli.Flag{&cli.BoolFlag{Name: "prune-volumes", Usage: "also remove volumes no longer in the compose file"}},
				Action: func(c *cli.Context) error {
					return withSession(c, func(s *deploy.Session) error {
						p, err := s.Plan(c.Context, plan.Options{PruneVolumes: c.Bool("prune-volumes")})
						if err != nil {
							return err
						}
						return planThenApply(c, s, p)
					})
				},
			},
			{
				Name:      "run",
				Usage:     "run a one-off command in a service's image, e.g. a migration",
				ArgsUsage: "SERVICE -- COMMAND [ARGS...]",
				Action: func(c *cli.Context) error {
					args := c.Args().Slice()
					if len(args) < 2 {
						return errors.New("usage: d2d run SERVICE -- COMMAND [ARGS...]")
					}
					cmd := args[1:]
					if cmd[0] == "--" {
						cmd = cmd[1:]
					}
					return withSession(c, func(s *deploy.Session) error {
						p, err := s.PlanRun(c.Context, args[0], cmd)
						if err != nil {
							return err
						}
						return planThenApply(c, s, p)
					})
				},
			},
			{
				Name:      "restart",
				Usage:     "restart services (all when none are named)",
				ArgsUsage: "[SERVICE...]",
				Action: func(c *cli.Context) error {
					return withSession(c, func(s *deploy.Session) error {
						p, err := s.PlanRestart(c.Context, c.Args().Slice())
						if err != nil {
							return err
						}
						return planThenApply(c, s, p)
					})
				},
			},
			{
				Name:      "rollback",
				Usage:     "put services back to what ran before their last deploy",
				ArgsUsage: "[SERVICE...]",
				Action: func(c *cli.Context) error {
					return withSession(c, func(s *deploy.Session) error {
						p, err := s.PlanRollback(c.Context, c.Args().Slice())
						if err != nil {
							return err
						}
						return planThenApply(c, s, p)
					})
				},
			},
			{
				Name:      "restore",
				Usage:     "restore a volume from a snapshot (see: d2d snapshots)",
				ArgsUsage: "SNAPSHOT",
				Action: func(c *cli.Context) error {
					if c.NArg() != 1 {
						return errors.New("usage: d2d restore SNAPSHOT")
					}
					return withSession(c, func(s *deploy.Session) error {
						p, err := s.PlanRestore(c.Context, c.Args().First())
						if err != nil {
							return err
						}
						return planThenApply(c, s, p)
					})
				},
			},
			{
				Name:  "status",
				Usage: "show services on the server and whether they match the compose file",
				Flags: []cli.Flag{&cli.BoolFlag{Name: "json"}},
				Action: func(c *cli.Context) error {
					return withSession(c, func(s *deploy.Session) error {
						r, err := s.Status(c.Context)
						if err != nil {
							return err
						}
						if c.Bool("json") {
							return printJSON(r)
						}
						fmt.Printf("project %s on %s (policy: %s)\n\n", r.Project, r.Host, r.Policy)
						tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
						fmt.Fprintln(tw, "SERVICE\tIMAGE\tSTATE\tIN SYNC\tROLLBACK")
						for _, x := range r.Services {
							fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", x.Service, x.Image, x.Status, yesNo(x.InSync), yesNo(x.CanRollback))
						}
						for _, m := range r.Missing {
							fmt.Fprintf(tw, "%s\t-\tnot deployed\tno\tno\n", m)
						}
						_ = tw.Flush()
						fmt.Println()
						for _, x := range r.Services {
							for _, d := range x.Domains {
								fmt.Printf("%s -> %s\n", d, x.Service)
							}
						}
						if r.Proxy {
							fmt.Println("HTTPS proxy: running")
						}
						fmt.Printf("%d snapshot(s)\n", r.Snapshots)
						return nil
					})
				},
			},
			{
				Name:      "logs",
				Usage:     "show a service's recent logs",
				ArgsUsage: "SERVICE",
				Flags:     []cli.Flag{&cli.IntFlag{Name: "tail", Aliases: []string{"n"}, Value: 100}},
				Action: func(c *cli.Context) error {
					if c.NArg() != 1 {
						return errors.New("usage: d2d logs SERVICE")
					}
					return withSession(c, func(s *deploy.Session) error {
						return s.Logs(c.Context, c.Args().First(), c.Int("tail"), os.Stdout)
					})
				},
			},
			{
				Name:  "snapshots",
				Usage: "list volume snapshots",
				Flags: []cli.Flag{&cli.BoolFlag{Name: "json"}},
				Action: func(c *cli.Context) error {
					return withSession(c, func(s *deploy.Session) error {
						snaps, err := s.Snapshots(c.Context)
						if err != nil {
							return err
						}
						if c.Bool("json") {
							return printJSON(snaps)
						}
						tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
						fmt.Fprintln(tw, "SNAPSHOT\tVOLUME\tTAKEN\tPLAN")
						for _, sn := range snaps {
							fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", sn.Name, sn.Source, sn.Created.Local().Format(time.DateTime), sn.PlanID)
						}
						return tw.Flush()
					})
				},
			},
			{
				Name:  "audit",
				Usage: "show the local audit log",
				Flags: []cli.Flag{&cli.IntFlag{Name: "tail", Aliases: []string{"n"}, Value: 30}, &cli.BoolFlag{Name: "json"}},
				Action: func(c *cli.Context) error {
					st, err := openStoreOnly(c)
					if err != nil {
						return err
					}
					entries, err := st.ReadAudit(c.Int("tail"))
					if err != nil {
						return err
					}
					if c.Bool("json") {
						return printJSON(entries)
					}
					tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
					fmt.Fprintln(tw, "TIME\tACTOR\tPLAN\tEVENT\tERROR")
					for _, e := range entries {
						fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", e.Time.Local().Format(time.DateTime), e.Actor, e.PlanID, e.Event, e.Error)
					}
					return tw.Flush()
				},
			},
			{
				Name:  "mcp",
				Usage: "serve the MCP tools over stdio for AI agents",
				Action: func(c *cli.Context) error {
					cfg := config(c)
					cfg.Actor = "mcp"
					return mcpserver.Serve(c.Context, cfg, version)
				},
			},
			{
				Name:  "init",
				Usage: "write an example " + policy.DefaultFile,
				Flags: []cli.Flag{&cli.StringFlag{Name: "ssh", Usage: "ssh address of the server, e.g. deploy@203.0.113.10"}},
				Action: func(c *cli.Context) error {
					return writeExamplePolicy(c.String("dir"), c.String("ssh"))
				},
			},
		},
	}
}

func config(c *cli.Context) deploy.Config {
	return deploy.Config{
		Dir:         c.String("dir"),
		ComposeFile: c.String("file"),
		PolicyFile:  c.String("policy"),
		Host:        c.String("host"),
		Socket:      c.String("socket"),
		SSH: sshconn.Options{
			KeyPath:        c.String("ssh-key"),
			KnownHosts:     c.String("known-hosts"),
			InsecureNoHost: c.Bool("insecure-ignore-host-key"),
		},
		Actor:       "cli",
		Log:         os.Stderr,
		StartupWait: c.Duration("startup-wait"),
		NoUpload:    c.Bool("no-upload"),
	}
}

func withSession(c *cli.Context, fn func(*deploy.Session) error) error {
	s, err := deploy.Open(c.Context, config(c))
	if err != nil {
		return err
	}
	defer s.Close()
	return fn(s)
}

func show(c *cli.Context, p *deploy.Planned) error {
	if c.Bool("json") {
		return printJSON(&deploy.Planned{Plan: p.Plan.Redacted(), Verdict: p.Verdict})
	}
	printPlan(os.Stdout, &deploy.Planned{Plan: p.Plan.Redacted(), Verdict: p.Verdict})
	if p.Plan.Empty() {
		return nil
	}
	switch p.Verdict.Decision {
	case policy.Auto:
		fmt.Printf("\nApply with: d2d apply %s\n", p.Plan.ID)
	case policy.NeedsApproval:
		fmt.Printf("\nNeeds approval: d2d approve %s, then d2d apply %s\n", p.Plan.ID, p.Plan.ID)
	case policy.Deny:
		fmt.Printf("\nThe policy denies part of this plan. A person can override on a terminal with: d2d approve --allow-denied %s\n", p.Plan.ID)
	}
	return nil
}

func printPlan(w io.Writer, p *deploy.Planned) {
	pl := p.Plan
	if pl.Empty() {
		fmt.Fprintf(w, "No changes: %s on %s matches the compose file.\n", pl.Project, pl.Host)
		for _, warn := range pl.Warnings {
			fmt.Fprintf(w, "warning: %s\n", warn)
		}
		return
	}
	fmt.Fprintf(w, "Plan %s for %s on %s\n\n", pl.ID, pl.Project, pl.Host)
	for i, a := range pl.Actions {
		d := policy.Auto
		if i < len(p.Verdict.Actions) {
			d = p.Verdict.Actions[i].Decision
		}
		fmt.Fprintf(w, "  %-18s %-17s %s\n", "["+d.String()+"]", a.Kind, a.Summary)
		for _, ch := range a.Changes {
			fmt.Fprintf(w, "  %-18s %-17s   %s\n", "", "", ch)
		}
	}
	for _, up := range pl.Uploads {
		fmt.Fprintf(w, "\nUpload from local Docker: %s (%s)", up.Image, shortID(up.LocalID))
	}
	if len(pl.Uploads) > 0 {
		fmt.Fprintln(w)
	}
	if len(p.Verdict.Snapshot) > 0 {
		fmt.Fprintf(w, "\nSnapshot before apply: %s\n", strings.Join(p.Verdict.Snapshot, ", "))
	}
	for _, warn := range pl.Warnings {
		fmt.Fprintf(w, "warning: %s\n", warn)
	}
	fmt.Fprintf(w, "\nPolicy decision: %s\n", p.Verdict.Decision)
}

func isTTY() bool { return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) }

// confirm asks a person to type the start of the plan ID. It refuses when
// stdin is not a terminal so that scripts and agents cannot approve.
func confirm(planID string, allowDenied bool) error {
	if !isTTY() {
		return errors.New("approval needs a person at a terminal; it cannot be scripted")
	}
	want := planID[:6]
	what := "approve this plan"
	if allowDenied {
		what = "approve this plan INCLUDING actions the policy denies"
	}
	fmt.Printf("\nTo %s, type %q: ", what, want)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if strings.TrimSpace(line) != want {
		return errors.New("not approved")
	}
	return nil
}

func planThenApply(c *cli.Context, s *deploy.Session, p *deploy.Planned) error {
	printPlan(os.Stdout, &deploy.Planned{Plan: p.Plan.Redacted(), Verdict: p.Verdict})
	if p.Plan.Empty() {
		return nil
	}
	switch p.Verdict.Decision {
	case policy.NeedsApproval:
		if !isTTY() {
			return fmt.Errorf("%w: a person must run d2d approve %s", deploy.ErrNeedsApproval, p.Plan.ID)
		}
		if err := confirm(p.Plan.ID, false); err != nil {
			return err
		}
		if _, err := s.Approve(p.Plan.ID, false); err != nil {
			return err
		}
	case policy.Deny:
		return fmt.Errorf("%w. A person can override on a terminal with: d2d approve --allow-denied %s, then d2d apply %s", deploy.ErrDenied, p.Plan.ID, p.Plan.ID)
	}
	fmt.Println()
	return apply(c, s, p.Plan.ID)
}

func apply(c *cli.Context, s *deploy.Session, id string) error {
	res, err := s.Apply(c.Context, id)
	if res != nil {
		for _, sn := range res.Snapshots {
			fmt.Printf("snapshot %s of %s\n", sn.Name, sn.Source)
		}
		for _, out := range res.Output {
			fmt.Println(out)
		}
	}
	if res != nil && len(res.Pruned) > 0 {
		fmt.Printf("removed %d old snapshot(s): %s\n", len(res.Pruned), strings.Join(res.Pruned, ", "))
	}
	if err != nil {
		return err
	}
	fmt.Printf("Applied %s (%d step(s)).\n", res.PlanID, len(res.Done))
	return nil
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
