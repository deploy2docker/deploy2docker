// Package registryauth reads registry credentials from the local Docker
// config (~/.docker/config.json and credential helpers), so the server can
// pull private images with the deployer's login.
package registryauth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/docker/docker/api/types/registry"
)

const dockerHubKey = "https://index.docker.io/v1/"

type configFile struct {
	Auths       map[string]authEntry `json:"auths"`
	CredsStore  string               `json:"credsStore"`
	CredHelpers map[string]string    `json:"credHelpers"`
}

type authEntry struct {
	Auth          string `json:"auth"`
	Username      string `json:"username"`
	Password      string `json:"password"`
	IdentityToken string `json:"identitytoken"`
}

// Resolver looks up credentials. The zero value reads the default config.
type Resolver struct {
	// ConfigDir overrides $DOCKER_CONFIG / ~/.docker.
	ConfigDir string
	// runHelper is replaced in tests.
	runHelper func(ctx context.Context, helper, server string) ([]byte, error)
}

func (r *Resolver) configPath() string {
	dir := r.ConfigDir
	if dir == "" {
		dir = os.Getenv("DOCKER_CONFIG")
	}
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".docker")
	}
	return filepath.Join(dir, "config.json")
}

// RegistryKey returns the config.json key for an image's registry.
func RegistryKey(image string) (string, error) {
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return "", fmt.Errorf("invalid image reference %q: %w", image, err)
	}
	domain := reference.Domain(named)
	if domain == "docker.io" || domain == "index.docker.io" || domain == "registry-1.docker.io" {
		return dockerHubKey, nil
	}
	return domain, nil
}

// For returns the encoded X-Registry-Auth value for an image, or "" when
// there are no credentials for its registry.
func (r *Resolver) For(ctx context.Context, image string) (string, error) {
	key, err := RegistryKey(image)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(r.configPath())
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var cfg configFile
	if err := json.Unmarshal(data, &cfg); err != nil {
		return "", fmt.Errorf("%s: %w", r.configPath(), err)
	}
	ac, err := r.lookup(ctx, &cfg, key)
	if err != nil || ac == nil {
		return "", err
	}
	return registry.EncodeAuthConfig(*ac)
}

func (r *Resolver) lookup(ctx context.Context, cfg *configFile, key string) (*registry.AuthConfig, error) {
	helper := cfg.CredHelpers[key]
	if helper == "" {
		helper = cfg.CredsStore
	}
	if helper != "" {
		ac, err := r.fromHelper(ctx, helper, key)
		if err != nil || ac != nil {
			return ac, err
		}
	}
	e, ok := cfg.Auths[key]
	if !ok && key == dockerHubKey {
		for _, alt := range []string{"index.docker.io", "docker.io", "registry-1.docker.io"} {
			if e, ok = cfg.Auths[alt]; ok {
				break
			}
		}
	}
	if !ok {
		// entries are sometimes written with a scheme: https://ghcr.io
		for k, v := range cfg.Auths {
			if strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(k, "https://"), "http://"), "/") == key {
				e, ok = v, true
				break
			}
		}
	}
	if !ok {
		return nil, nil
	}
	ac := &registry.AuthConfig{ServerAddress: key, Username: e.Username, Password: e.Password, IdentityToken: e.IdentityToken}
	if e.Auth != "" {
		raw, err := base64.StdEncoding.DecodeString(e.Auth)
		if err != nil {
			return nil, fmt.Errorf("auth for %s is not valid base64", key)
		}
		u, p, found := strings.Cut(string(raw), ":")
		if !found {
			return nil, fmt.Errorf("auth for %s is malformed", key)
		}
		ac.Username, ac.Password = u, p
	}
	if ac.Username == "" && ac.Password == "" && ac.IdentityToken == "" {
		return nil, nil
	}
	return ac, nil
}

func (r *Resolver) fromHelper(ctx context.Context, helper, server string) (*registry.AuthConfig, error) {
	run := r.runHelper
	if run == nil {
		run = execHelper
	}
	out, err := run(ctx, helper, server)
	if err != nil {
		// "credentials not found" is not an error for us
		if strings.Contains(strings.ToLower(string(out)+err.Error()), "not found") {
			return nil, nil
		}
		return nil, fmt.Errorf("docker-credential-%s: %w", helper, err)
	}
	var resp struct {
		Username string `json:"Username"`
		Secret   string `json:"Secret"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("docker-credential-%s: %w", helper, err)
	}
	ac := &registry.AuthConfig{ServerAddress: server}
	if resp.Username == "<token>" {
		ac.IdentityToken = resp.Secret
	} else {
		ac.Username, ac.Password = resp.Username, resp.Secret
	}
	return ac, nil
}

func execHelper(ctx context.Context, helper, server string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker-credential-"+helper, "get")
	cmd.Stdin = strings.NewReader(server)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return append(out, stderr.Bytes()...), err
	}
	return out, nil
}
