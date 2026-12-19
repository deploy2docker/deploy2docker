# Quickstart: your app on a VPS, deployed by Claude Code

This takes an app with a `compose.yaml` to a server with HTTPS, then hands routine deploys to an AI agent. Allow about ten minutes.

You need:

- A Linux server with Docker, and an SSH user that can use it (for example, a member of the `docker` group).
- A domain whose DNS points at the server, if you want HTTPS.
- Your app's images, either in a registry or built on your laptop. d2d uploads local images over SSH.

## 1. Install d2d

Download the binary for your OS from [Releases](https://github.com/deploy2docker/deploy2docker/releases) and put it on your `PATH`, or:

```sh
go install github.com/deploy2docker/deploy2docker/cmd/d2d@latest
```

## 2. Trust the server's SSH key

d2d checks host keys against `~/.ssh/known_hosts` and refuses unknown ones. Connect once with plain SSH to add the key:

```sh
ssh deploy@203.0.113.10 docker version
```

## 3. Describe the app

A normal compose file. Add `x-d2d.domain` to a service that should get HTTPS:

```yaml
# compose.yaml
name: shop

services:
  web:
    image: ghcr.io/you/shop:1.0.0
    expose: ["3000"]
    environment:
      DATABASE_URL: postgres://shop:${DB_PASSWORD}@db:5432/shop
    x-d2d:
      domain: shop.example.com
    healthcheck:
      test: ["CMD", "wget", "-q", "-O", "/dev/null", "http://localhost:3000/health"]

  db:
    image: postgres:17-alpine
    environment:
      POSTGRES_USER: shop
      POSTGRES_PASSWORD: ${DB_PASSWORD:?set DB_PASSWORD}
    volumes: ["pgdata:/var/lib/postgresql/data"]

volumes:
  pgdata: {}
```

## 4. Write the policy

```sh
d2d init --ssh deploy@203.0.113.10
```

This writes `d2d-policy.yaml` with safe defaults:

- **Applied automatically:** image updates, restarts, rollbacks, new networks and volumes.
- **Needs a person:** new or removed services, env and config changes, one-off commands, snapshot restores, and starting the HTTPS proxy.
- **Never allowed:** removing volumes.

Volumes are snapshotted before anything risky. Edit the file to taste. The [README](../README.md#policy-file) lists every action kind.

## 5. First deploy

```sh
export DB_PASSWORD=...
d2d deploy
```

You see the plan. Because it adds services and starts the proxy, d2d asks you to type the first characters of the plan ID to approve it. Then:

```sh
d2d status
curl https://shop.example.com/health
```

## 6. Hand it to Claude Code

```sh
claude mcp add d2d -- d2d --dir "$PWD" mcp
```

Now ask Claude Code things like "deploy 1.0.1", "why is web restarting? check the logs" or "roll back web". It calls `plan`, shows you the plan, and calls `apply`:

- Image bumps and rollbacks go straight through.
- A plan that needs a person stops, and Claude tells you to run `d2d approve <id>` in your terminal.
- Removing a volume is refused, whatever Claude or anyone else says.

To approve inside Claude Code instead of a terminal, add this to the policy:

```yaml
mcp:
  approve_in_client: true
```

Claude Code then shows you the plan in a form, and you type the code there.

## 7. When something goes wrong

```sh
d2d rollback web        # previous image and settings, pinned to the exact image that ran
d2d snapshots           # volume copies taken before risky steps
d2d restore <snapshot>  # put a volume back (needs approval)
d2d audit               # who planned, approved and applied what
```

## Next

- [Policy file reference](../README.md#policy-file)
- [Domains and HTTPS](../README.md#domains-and-https)
- [Limits and threat model](../README.md#limits-and-threat-model)
