# deploy2docker

**Let AI agents deploy to your own servers without being able to wreck them.**

`d2d` is a single Go binary that deploys a `compose.yaml` to any Docker host over plain SSH. Nothing is installed on the server except Docker. It also runs as an MCP server, so Claude Code, Cursor and other agents can deploy, roll back and read logs directly.

![d2d applies an image bump on its own, refuses to drop a database volume, and rolls back in one command](docs/demo.gif)

New here? The [quickstart](docs/quickstart.md) goes from a compose file to HTTPS on a VPS, deployed by Claude Code, in about ten minutes.

What makes it different is the safety model. Every change goes through the same steps:

1. **Plan.** A diff of containers, volumes, networks and environment, saved under an ID. Environment values are never shown, only which keys changed.
2. **Policy.** `d2d-policy.yaml` decides what runs automatically (image bumps, restarts, rollbacks), what needs a person, and what is never allowed (removing volumes).
3. **Snapshot.** Before risky steps, the data volumes involved are copied on the server, with the containers using them paused for a consistent copy.
4. **Apply.** Only the exact plan that was reviewed runs, and only if the server has not changed since. A new container must stay up before the old one is removed; if it crashes, the old one is put back.
5. **Audit.** Every plan, approval, refusal, snapshot and step is appended to `.d2d/audit.jsonl`.

Agents get no way to approve. A plan that needs a person stops and tells the agent which command the person should run.

It also takes care of the parts of shipping that usually need extra tools:

- **No registry needed.** An image you built locally is uploaded to the server over the same SSH connection. Rebuild under the same tag (`myapp:dev`) and the next plan picks it up. The local image ID is part of the plan, so an image rebuilt after review needs a new plan.
- **Private registries.** When the server pulls, it uses your own `docker login` (from `~/.docker/config.json` and credential helpers).
- **Healthchecks.** A compose `healthcheck` decides when a new release is up. If it turns unhealthy, the previous container is put back.
- **HTTPS domains with zero downtime.** Add `x-d2d: {domain: app.example.com}` to a service and d2d sets up a shared [Caddy](https://caddyserver.com) proxy with automatic Let's Encrypt certificates. Releases of a proxied service overlap: the new container takes traffic before the old one stops.
- **Exact rollbacks.** The image each release ran is pinned on the server, so rollback returns to the same bytes even if the tag has moved.

## Install

Download a binary for macOS, Linux or Windows from [Releases](https://github.com/deploy2docker/deploy2docker/releases), or:

```sh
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

### Approve inside Claude Code (opt-in)

With `mcp: {approve_in_client: true}` in the policy, a plan that needs approval is put in front of the person inside the client instead: when the agent calls `apply`, Claude Code (or any client with MCP elicitation) shows a form with the plan's steps, the snapshots it will take and the images it will upload, and asks the person to type the first 6 characters of the plan ID. Decline, cancel or a wrong code and nothing runs. The approval is recorded in the audit log as `via: mcp-client`.

- The form goes to the person, not the model. d2d still has no approve tool.
- Denied plans are never offered; only a person at a terminal can override a deny.
- It works with clients on MCP 2026-07-28 (multi round-trip input requests) and older versions (`elicitation/create`). Clients without elicitation get the `d2d approve` instructions as before.
- It is off by default because it trusts the MCP client to show the form to a person. Leave it off when the client is an unattended harness that could answer on its own.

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

Global flags: `--dir/-C`, `--file/-f`, `--policy`, `--host/-H` (a host name from the policy, `ssh://user@host:port`, `local`, or a `unix://`/`tcp://` Docker host; also `D2D_HOST`), `--ssh-key`, `--known-hosts`, `--socket`, `--startup-wait`, `--no-upload`.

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
  - setup_proxy
deny:            # refused; over MCP even an approval cannot override
  - remove_volume

snapshot_before:
  volumes: [pgdata]        # compose volume names, or ["*"] for all
  on: [change_config, remove_service, run_command, restore_snapshot]
  keep: 10                 # snapshots kept per volume (0 keeps all)

mcp:
  approve_in_client: false # true: approve needs_approval plans in Claude Code's own UI

proxy:                     # used when a service sets x-d2d.domain
  email: ops@example.com   # Let's Encrypt expiry notices (optional)
  # image: lucaslorentz/caddy-docker-proxy:2.13-alpine
  # http_port: 80          # host ports, when a load balancer forwards to other ports
  # https_port: 443
```

Rules:

- An action kind that is not listed needs approval. If a kind is listed twice, the strictest list wins.
- A plan's decision is its strictest action. One denied action blocks the whole plan.
- Without a policy file, the defaults above apply, with `volumes: ["*"]`.

Action kinds: `create_network`, `create_volume`, `add_service`, `update_image` (only the image changed, or a local image was rebuilt), `change_env` (only environment changed), `change_config` (anything else), `remove_service`, `remove_volume`, `run_command`, `restart`, `rollback`, `restore_snapshot`, `setup_proxy` (start the shared HTTPS proxy, on ports 80 and 443 unless the policy says otherwise; the ports apply when the proxy is created).

## How it works

- **No server state files.** Each container carries labels with its spec, a hash of it, and the spec it replaced. That is what `plan` diffs against and what `rollback` returns to. Container names are `<project>-<service>`; volumes and networks are `<project>_<name>`, as in Compose.
- **Snapshots are volumes.** A snapshot of `blog_pgdata` is a volume named `d2d-snap-blog_pgdata-<time>-<id>`, filled by a short-lived `alpine` container with no network. Containers using the source volume are paused during the copy. The newest `keep` snapshots per volume are kept.
- **Image upload.** At plan time, every image the plan needs is checked: if your local Docker has it, the server lacks that exact version, and no registry serves the tag, it is listed under "Upload from local Docker". Apply streams it as `docker save | gzip | docker load` over SSH. Use `--no-upload` to turn this off.
- **Pinned images.** Each container's image is also tagged `d2d-keep/<project>-<service>:<id>` on the server; the current and previous pins per service are kept.
- **Drift check.** A plan records a fingerprint of the containers, volumes and networks it saw. `apply` refuses if that changed, and a plan can run only once.
- **Safe replace.** The old container is renamed and stopped, and the new one started. With a healthcheck, d2d waits until it is healthy; without one, it watches it for `--startup-wait` (3s). If it fails, it is removed and the old one comes back.

## Domains and HTTPS

```yaml
services:
  web:
    image: ghcr.io/example/blog:1.4.2
    expose: ["3000"]
    x-d2d:
      domain: [blog.example.com, www.blog.example.com]
      port: 3000      # optional: defaults to the first `expose` or `ports` entry
```

- The first plan that needs it includes `setup_proxy`, which starts one `d2d-proxy` container ([caddy-docker-proxy](https://github.com/lucaslorentz/caddy-docker-proxy)) on ports 80 and 443, shared by every project on the server. Point the domain's DNS at the server and Caddy gets the certificate on the first request.
- Proxied services join the `d2d-proxy` network; they do not need published `ports`.
- **Zero-downtime releases.** For a proxied service with no published host ports, the new container starts as `<name>-d2d-next` next to the old one. Once it is up (healthy, if it has a healthcheck), the proxy routes to both, then the old one is stopped gracefully and the new one takes its name. If the new one fails, it is removed and the old one never stopped serving. Services with published host ports use the stop-then-start replace, because two containers cannot bind the same port.
- The proxy reads container labels through a read-only mount of the Docker socket. That is how caddy-docker-proxy works; the proxy is the only container d2d gives socket access to.

## Compose support

Supported per service: `image`, `command`, `entrypoint`, `environment` (list or map), `ports` (short syntax, ranges, host IP, protocol), `volumes` (named volumes and absolute host paths), `networks`, `restart`, `labels`, `healthcheck`, `expose`, and the `x-d2d` extension (see above). `${VAR}`, `${VAR:-default}` and `${VAR:?error}` are expanded from your shell environment.

Rejected with an error, because ignoring them would change behaviour: `build` (build in CI and push), `deploy`, `secrets`, `configs`, `extends`, relative bind mounts. Ignored with a warning: `depends_on`, `container_name`, `logging`.

## Limits and threat model

- Uploads send the whole image, not only missing layers. For very large images, [`docker pussh`](https://github.com/psviderski/unregistry) or a registry is faster.
- Snapshots are crash-consistent copies on the same disk. They protect against an agent's mistake, not against losing the server. Keep real backups.
- The guarantees hold for an agent that reaches the server only through `d2d mcp`. An agent that also has a shell with your SSH key, or write access to `.d2d/`, can bypass any tool. `d2d approve` refuses to run without a terminal, which stops scripted approvals, but it is not a sandbox. With `approve_in_client`, the MCP client is trusted to show the approval form to a person.
- `.d2d/plans` holds full plans including environment values (mode 0600, and `.d2d/` is git-ignored). Audit entries and everything shown to agents are redacted.
- One host per command, no rolling deploys across several servers yet, and a short gap while the old container stops and the new one starts for services that publish host ports (proxied services overlap instead).

## Development

```sh
go test ./...                                   # unit tests
D2D_E2E=1 go test ./internal/... -run 'TestAgentFlow|TestApproveInClient|TestShipFromLaptop' -v   # end-to-end against local Docker
# add D2D_E2E_REMOTE=tcp://localhost:2375 (a second daemon) to also test image upload
D2D_E2E=1 D2D_E2E_PROXY=1 go test ./internal/deploy -run TestProxyZeroDowntime -v  # uses ports 28080 and 28443
```

## License

MIT
