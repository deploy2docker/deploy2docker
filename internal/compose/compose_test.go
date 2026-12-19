package compose

import (
	"strings"
	"testing"

	"github.com/deploy2docker/deploy2docker/internal/spec"
)

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestParse(t *testing.T) {
	src := `
name: My App
services:
  web:
    image: nginx:${TAG:-1.27}
    command: nginx -g 'daemon off;'
    environment:
      - A=1
      - B=${SECRET}
    ports: ["8080:80", "127.0.0.1:9000-9001:9000-9001/udp"]
    volumes: ["data:/data:ro", "/srv/static:/static"]
    networks: [front]
    depends_on: [db]
  db:
    image: postgres:16
    environment:
      POSTGRES_PASSWORD: pw
volumes:
  data: {}
networks:
  front: {}
`
	p, err := Parse([]byte(src), "ignored", env(map[string]string{"SECRET": "s3"}))
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "myapp" {
		t.Errorf("name = %q", p.Name)
	}
	if len(p.Services) != 2 || p.Services[0].Name != "db" || p.Services[1].Name != "web" {
		t.Fatalf("services not sorted: %+v", p.Services)
	}
	web := p.Services[1]
	if web.Image != "nginx:1.27" {
		t.Errorf("image = %q", web.Image)
	}
	if web.Env["B"] != "s3" || web.Env["A"] != "1" {
		t.Errorf("env = %v", web.Env)
	}
	if len(web.Ports) != 3 || web.Ports[1].HostIP != "127.0.0.1" || web.Ports[2].Proto != "udp" || web.Ports[2].Host != "9001" {
		t.Errorf("ports = %+v", web.Ports)
	}
	if web.Mounts[0].Source != "myapp_data" || !web.Mounts[0].ReadOnly || web.Mounts[1].Type != spec.MountBind {
		t.Errorf("mounts = %+v", web.Mounts)
	}
	if web.Networks[0] != "myapp_front" {
		t.Errorf("networks = %v", web.Networks)
	}
	if p.Services[0].Networks[0] != "myapp_default" {
		t.Errorf("default network = %v", p.Services[0].Networks)
	}
	if web.Restart != "unless-stopped" {
		t.Errorf("restart = %q", web.Restart)
	}
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "depends_on") {
		t.Errorf("warnings = %v", p.Warnings)
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"build":            "services:\n  a:\n    build: .\n",
		"no image":         "services:\n  a:\n    command: x\n",
		"undeclared vol":   "services:\n  a:\n    image: x\n    volumes: [\"v:/v\"]\n",
		"relative bind":    "services:\n  a:\n    image: x\n    volumes: [\"./v:/v\"]\n",
		"required var":     "services:\n  a:\n    image: ${IMG:?set IMG}\n",
		"bad port":         "services:\n  a:\n    image: x\n    ports: [\"99999\"]\n",
		"no services":      "name: x\n",
		"bad restart":      "services:\n  a:\n    image: x\n    restart: sometimes\n",
		"mismatched range": "services:\n  a:\n    image: x\n    ports: [\"1-3:1-2\"]\n",
	}
	for name, src := range cases {
		if _, err := Parse([]byte(src), "p", env(nil)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestInterpolate(t *testing.T) {
	look := env(map[string]string{"SET": "x", "EMPTY": ""})
	cases := map[string]string{
		"${SET}":           "x",
		"$SET":             "x",
		"${UNSET:-d}":      "d",
		"${EMPTY:-d}":      "d",
		"${EMPTY-d}":       "",
		"${UNSET-d}":       "d",
		"$${SET}":          "${SET}",
		"a ${SET} b $$SET": "a x b $SET",
	}
	for in, want := range cases {
		got, err := interpolate(in, look)
		if err != nil || got != want {
			t.Errorf("interpolate(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := interpolate("${EMPTY:?must be set}", look); err == nil {
		t.Error("expected error for empty required variable")
	}
}
