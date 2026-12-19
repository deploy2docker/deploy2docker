# deploy2docker

**Let AI agents deploy to your own servers without being able to wreck them.**

`d2d` is a single Go binary that deploys a `compose.yaml` to any Docker host over plain SSH. Nothing is installed on the server except Docker. It also runs as an MCP server, so Claude Code, Cursor and other agents can deploy, roll back and read logs directly.

What makes it different is the safety model. Every change goes through the same steps:

1. **Plan.** A diff of containers, volumes, networks and environment, saved under an ID. Environment values are never shown, only which keys changed.
2. **Policy.** `d2d-policy.yaml` decides what runs automatically (image bumps, restarts, rollbacks), what needs a person, and what is never allowed (removing volumes).
3. **Snapshot.** Before risky steps, the data volumes involved are copied on the server, with the containers using them paused for a consistent copy.
4. **Apply.** Only the exact plan that was reviewed runs, and only if the server has not changed since. A new container must stay up before the old one is removed; if it crashes, the old one is put back.
5. **Audit.** Every plan, approval, refusal, snapshot and step is appended to `.d2d/audit.jsonl`.

Agents get no way to approve. A plan that needs a person stops and tells the agent which command the person should run.

## Install

```sh
brew install deploy2docker/deploy2docker/d2d
# or
go install github.com/deploy2docker/deploy2docker/cmd/d2d@latest
```

Requirements: SSH access to a user that can use Docker on the server (for example a member of the `docker` group), and the server's host key in your `~/.ssh/known_hosts`.

## Quick start

```sh
cd my-app                     # has compose.yaml
d2d init --ssh deploy@203.0.113.10   # writes d2d-policy.yaml
d2d plan                      # shows the plan and its policy decision
d2d deploy                    # plan, then apply (asks you to approve on a terminal if needed)
d2d status
```

Then, for an image update:

```sh
sed -i 's/blog:1.4.2/blog:1.4.3/' compose.yaml
d2d deploy                    # update_image is auto by default
d2d rollback web              # back to 1.4.2 if something is wrong
```

## Use it from an agent (MCP)

Claude Code:

```sh
claude mcp add d2d -- d2d --dir /path/to/my-app mcp
```

Any MCP client that runs stdio servers can use the same command. The server exposes six tools:

| Tool | What it does | Hint |
| --- | --- | --- |
| `status` | Services, images, state, whether each matches the compose file | read-only |
| `logs` | Recent log lines of a service | read-only |
| `plan` | Deploy plan, or a plan to `run` a one-off command, `restart`, or `restore` a snapshot | read-only |
| `apply` | Apply a plan by ID, subject to policy, approvals and drift checks | destructive |
| `rollback` | Put services back to their previous deploy; applies at once if the policy allows | destructive |
| `snapshots` | List volume snapshots | read-only |

A typical agent session: `status`, `plan`, show the plan to the user, `apply`. If `apply` answers that a human must approve, the user runs `d2d approve <id>` in their terminal and the agent calls `apply` again.

## Commands

| Command | Purpose |
| --- | --- |
| `d2d plan [--prune-volumes]` | Diff the compose file against the server and save the plan |
| `d2d apply PLAN_ID` | Apply a saved plan |
| `d2d approve PLAN_ID [--allow-denied]` | Approve a plan. Needs a person at a terminal: you type the start of the plan ID |
| `d2d deploy` | Plan, then apply; on a terminal it asks for approval when needed |
| `d2d run SERVICE -- CMD...` | Run a one-off command in a service's image, such as a migration |
| `d2d restart [SERVICE...]` | Restart services |
| `d2d rollback [SERVICE...]` | Go back to the previous deploy of services |
| `d2d restore SNAPSHOT` | Restore a volume from a snapshot (a snapshot of the current data is taken first) |
| `d2d status`, `d2d logs SERVICE`, `d2d snapshots`, `d2d audit` | Look around |
| `d2d mcp` | Serve the MCP tools on stdio |
| `d2d init --ssh user@host` | Write an example policy file |

Global flags: `--dir/-C`, `--file/-f`, `--policy`, `--host/-H` (a host name from the policy, `ssh://user@host:port`, or `local`; also `D2D_HOST`), `--ssh-key`, `--known-hosts`, `--socket`, `--startup-wait`.

## Policy file

```yaml
# d2d-policy.yaml
hosts:
  prod: { ssh: deploy@prod.example.com }
default_host: prod

auto:            # agent may apply without a human
  - create_network
  - create_volume
  - update_image
  - restart
  - rollback
needs_approval:  # a person runs: d2d approve PLAN_ID
  - add_service
  - change_env
  - change_config
  - remove_service
  - run_command
  - restore_snapshot
deny:            # refused; over MCP even an approval cannot override
  - remove_volume

snapshot_before:
  volumes: [pgdata]        # compose volume names, or ["*"] for all
  on: [change_config, remove_service, run_command, restore_snapshot]
```

Rules:

- An action kind that is not listed needs approval. If a kind is listed twice, the strictest list wins.
- A plan's decision is its strictest action. One denied action blocks the whole plan.
- Without a policy file, the defaults above apply, with `volumes: ["*"]`.

Action kinds: `create_network`, `create_volume`, `add_service`, `update_image` (only the image changed), `change_env` (only environment changed), `change_config` (anything else), `remove_service`, `remove_volume`, `run_command`, `restart`, `rollback`, `restore_snapshot`.

## How it works

- **No server state files.** Each container carries labels with its spec, a hash of it, and the spec it replaced. That is what `plan` diffs against and what `rollback` returns to. Container names are `<project>-<service>`; volumes and networks are `<project>_<name>`, as in Compose.
- **Snapshots are volumes.** A snapshot of `blog_pgdata` is a volume named `d2d-snap-blog_pgdata-<time>`, filled by a short-lived `alpine` container with no network. Containers using the source volume are paused during the copy. Remove old snapshots with `docker volume rm` when you no longer need them.
- **Drift check.** A plan records a fingerprint of the containers, volumes and networks it saw. `apply` refuses if that changed, and a plan can run only once.
- **Safe replace.** The old container is renamed and stopped, the new one started and watched for `--startup-wait` (3s). If it exits or restarts, it is removed and the old one comes back.

## Compose support

Supported per service: `image`, `command`, `entrypoint`, `environment` (list or map), `ports` (short syntax, ranges, host IP, protocol), `volumes` (named volumes and absolute host paths), `networks`, `restart`, `labels`. `${VAR}`, `${VAR:-default}` and `${VAR:?error}` are expanded from your shell environment.

Rejected with an error, because ignoring them would change behaviour: `build` (build in CI and push), `deploy`, `secrets`, `configs`, `extends`, relative bind mounts. Ignored with a warning: `depends_on`, `healthcheck`, `container_name`, `logging`.

## Limits and threat model

- Images are pulled by the server without registry credentials. For private images, push them straight to the server with [`docker pussh`](https://github.com/psviderski/unregistry) or pre-pull them; `d2d` uses an image already on the server when the pull fails.
- Snapshots are crash-consistent copies on the same disk. They protect against an agent's mistake, not against losing the server. Keep real backups.
- The guarantees hold for an agent that reaches the server only through `d2d mcp`. An agent that also has a shell with your SSH key, or write access to `.d2d/`, can bypass any tool. `d2d approve` refuses to run without a terminal, which stops scripted approvals, but it is not a sandbox.
- `.d2d/plans` holds full plans including environment values (mode 0600, and `.d2d/` is git-ignored). Audit entries and everything shown to agents are redacted.
- One host per command, no rolling deploys across several servers yet, and a short gap while the old container stops and the new one starts.

## Development

```sh
go test ./...                                   # unit tests
D2D_E2E=1 go test ./internal/mcpserver/ -v      # end-to-end against a local Docker daemon
```

## License

MIT
