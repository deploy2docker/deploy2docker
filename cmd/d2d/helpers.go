package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/urfave/cli/v2"

	"github.com/deploy2docker/deploy2docker/internal/policy"
	"github.com/deploy2docker/deploy2docker/internal/store"
)

func openStoreOnly(c *cli.Context) (*store.Store, error) {
	return store.Open(filepath.Join(c.String("dir"), ".d2d"))
}

const examplePolicy = `# d2d-policy.yaml: what an agent may do on its own.
# Actions: create_network, create_volume, add_service, update_image,
# change_env, change_config, remove_service, remove_volume, run_command,
# restart, rollback, restore_snapshot, setup_proxy. Unlisted actions need approval.

hosts:
  prod:
    ssh: %s

auto:            # applied without a human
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

deny:            # refused; only a person at a terminal can override
  - remove_volume

snapshot_before:
  volumes: ["*"]   # or a list of compose volume names, e.g. [pgdata]
  on: [change_config, remove_service, run_command, restore_snapshot]

# mcp:
#   approve_in_client: true  # approve plans in Claude Code's own UI instead of a terminal

# proxy:            # used when a service sets x-d2d.domain
#   email: you@example.com   # Let's Encrypt expiry notices
`

func writeExamplePolicy(dir, ssh string) error {
	if ssh == "" {
		ssh = "deploy@203.0.113.10"
	}
	path := filepath.Join(dir, policy.DefaultFile)
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.WriteFile(path, []byte(fmt.Sprintf(examplePolicy, ssh)), 0o644); err != nil {
		return err
	}
	fmt.Printf("Wrote %s\n", path)
	return nil
}
