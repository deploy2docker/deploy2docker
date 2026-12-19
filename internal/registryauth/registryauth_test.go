package registryauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/docker/docker/api/types/registry"
)

func decode(t *testing.T, s string) registry.AuthConfig {
	t.Helper()
	b, err := base64.URLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	var ac registry.AuthConfig
	if err := json.Unmarshal(b, &ac); err != nil {
		t.Fatal(err)
	}
	return ac
}

func TestRegistryKey(t *testing.T) {
	cases := map[string]string{
		"nginx":                        dockerHubKey,
		"library/nginx:1":              dockerHubKey,
		"docker.io/me/app":             dockerHubKey,
		"ghcr.io/me/app:1.0":           "ghcr.io",
		"localhost:5000/app":           "localhost:5000",
		"registry.example.com:443/a/b": "registry.example.com:443",
	}
	for in, want := range cases {
		if got, err := RegistryKey(in); err != nil || got != want {
			t.Errorf("%s: %q %v", in, got, err)
		}
	}
}

func TestFor(t *testing.T) {
	dir := t.TempDir()
	cfg := `{
  "auths": {
    "https://index.docker.io/v1/": {"auth": "` + base64.StdEncoding.EncodeToString([]byte("hubuser:hubpass")) + `"},
    "https://registry.example.com": {"auth": "` + base64.StdEncoding.EncodeToString([]byte("ex:expass")) + `"},
    "ghcr.io": {}
  },
  "credHelpers": {"ghcr.io": "fake"}
}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Resolver{ConfigDir: dir, runHelper: func(_ context.Context, helper, server string) ([]byte, error) {
		if helper != "fake" || server != "ghcr.io" {
			return nil, errors.New("unexpected helper call")
		}
		return []byte(`{"ServerURL":"ghcr.io","Username":"gh","Secret":"tok"}`), nil
	}}
	ctx := context.Background()

	enc, err := r.For(ctx, "me/private:1")
	if err != nil || enc == "" {
		t.Fatalf("hub: %q %v", enc, err)
	}
	if ac := decode(t, enc); ac.Username != "hubuser" || ac.Password != "hubpass" {
		t.Errorf("hub creds = %+v", ac)
	}
	enc, _ = r.For(ctx, "registry.example.com/team/app")
	if ac := decode(t, enc); ac.Username != "ex" {
		t.Errorf("scheme-prefixed key not matched: %+v", ac)
	}
	enc, _ = r.For(ctx, "ghcr.io/me/app")
	if ac := decode(t, enc); ac.Username != "gh" || ac.Password != "tok" {
		t.Errorf("helper creds = %+v", ac)
	}
	if enc, err := r.For(ctx, "quay.io/x/y"); enc != "" || err != nil {
		t.Errorf("unknown registry should give no auth: %q %v", enc, err)
	}
	if enc, err := (&Resolver{ConfigDir: t.TempDir()}).For(ctx, "nginx"); enc != "" || err != nil {
		t.Errorf("missing config should give no auth: %q %v", enc, err)
	}
}
