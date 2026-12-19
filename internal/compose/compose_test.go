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

func TestHealthcheck(t *testing.T) {
	src := `services:
  a:
    image: x
    healthcheck:
      test: curl -f http://localhost/
      interval: 5s
      timeout: 2s
      start_period: 10s
      retries: 4
  b:
    image: x
    healthcheck:
      test: ["CMD", "pg_isready"]
  c:
    image: x
    healthcheck:
      disable: true
`
	p, err := Parse([]byte(src), "p", env(nil))
	if err != nil {
		t.Fatal(err)
	}
	a, b, c := p.Services[0].Health, p.Services[1].Health, p.Services[2].Health
	if a.Test[0] != "CMD-SHELL" || a.Test[1] != "curl -f http://localhost/" || a.Interval.String() != "5s" || a.StartPeriod.String() != "10s" || a.Retries != 4 {
		t.Errorf("a = %+v", a)
	}
	if b.Test[0] != "CMD" || b.Interval != 0 {
		t.Errorf("b = %+v", b)
	}
	if !c.Disabled() {
		t.Errorf("c = %+v", c)
	}
	for _, bad := range []string{
		"services:\n  a:\n    image: x\n    healthcheck:\n      interval: 5s\n",
		"services:\n  a:\n    image: x\n    healthcheck:\n      test: [\"curl\"]\n",
		"services:\n  a:\n    image: x\n    healthcheck:\n      test: x\n      interval: soon\n",
	} {
		if _, err := Parse([]byte(bad), "p", env(nil)); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func TestDomains(t *testing.T) {
	src := `services:
  web:
    image: x
    expose: ["8080"]
    x-d2d:
      domain: [App.Example.com, www.example.com]
  api:
    image: x
    ports: ["3000"]
    x-d2d:
      domain: api.example.com
  plain:
    image: x
`
	p, err := Parse([]byte(src), "p", env(nil))
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]spec.Service{}
	for _, s := range p.Services {
		by[s.Name] = s
	}
	if got := strings.Join(by["api"].Domains, ","); got != "api.example.com" || by["api"].ProxyPort != "3000" {
		t.Errorf("api: domains %q port %q", got, by["api"].ProxyPort)
	}
	if len(by["plain"].Domains) != 0 || by["plain"].ProxyPort != "" {
		t.Errorf("plain service got proxy settings: %+v", by["plain"])
	}
	if got := strings.Join(by["web"].Domains, ","); got != "app.example.com,www.example.com" || by["web"].ProxyPort != "8080" {
		t.Errorf("web: domains %q port %q", got, by["web"].ProxyPort)
	}
}

func TestDomainsExplicitPort(t *testing.T) {
	src := "services:\n  a:\n    image: x\n    x-d2d:\n      domain: [B.example.com, a.example.com]\n      port: 8080\n"
	p, err := Parse([]byte(src), "p", env(nil))
	if err != nil {
		t.Fatal(err)
	}
	s := p.Services[0]
	if strings.Join(s.Domains, ",") != "a.example.com,b.example.com" || s.ProxyPort != "8080" {
		t.Errorf("got domains %v port %q", s.Domains, s.ProxyPort)
	}
}

func TestDomainErrors(t *testing.T) {
	cases := map[string]string{
		"no port":     "services:\n  a:\n    image: x\n    x-d2d: {domain: a.example.com}\n",
		"bad domain":  "services:\n  a:\n    image: x\n    x-d2d: {domain: \"a b.com\", port: 80}\n",
		"bad port":    "services:\n  a:\n    image: x\n    x-d2d: {domain: a.com, port: 70000}\n",
		"port only":   "services:\n  a:\n    image: x\n    x-d2d: {port: 80}\n",
		"domain type": "services:\n  a:\n    image: x\n    x-d2d: {domain: {a: b}, port: 80}\n",
	}
	for name, src := range cases {
		if _, err := Parse([]byte(src), "p", env(nil)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}
