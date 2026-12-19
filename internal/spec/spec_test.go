package spec

import "testing"

func TestParsePort(t *testing.T) {
	cases := map[string][]Port{
		"80":                {{Container: "80", Proto: "tcp"}},
		"8080:80":           {{Host: "8080", Container: "80", Proto: "tcp"}},
		"127.0.0.1:8080:80": {{HostIP: "127.0.0.1", Host: "8080", Container: "80", Proto: "tcp"}},
		"[::1]:53:53/udp":   {{HostIP: "::1", Host: "53", Container: "53", Proto: "udp"}},
		"9000-9001:90-91":   {{Host: "9000", Container: "90", Proto: "tcp"}, {Host: "9001", Container: "91", Proto: "tcp"}},
	}
	for in, want := range cases {
		got, err := ParsePort(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if len(got) != len(want) {
			t.Errorf("%s: got %+v", in, got)
			continue
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("%s: got %+v want %+v", in, got[i], want[i])
			}
		}
	}
	for _, bad := range []string{"", "x", "0", "1:2:3:4", "80/icmp", "5-3"} {
		if _, err := ParsePort(bad); err == nil {
			t.Errorf("%q: expected error", bad)
		}
	}
}

func TestParseMount(t *testing.T) {
	m, err := ParseMount("data:/var/lib/data:ro")
	if err != nil || m.Type != MountVolume || !m.ReadOnly {
		t.Errorf("volume: %+v %v", m, err)
	}
	m, err = ParseMount("/srv:/srv")
	if err != nil || m.Type != MountBind {
		t.Errorf("bind: %+v %v", m, err)
	}
	for _, bad := range []string{"data", "./x:/x", "~/x:/x", "x:rel", "x:/x:zz"} {
		if _, err := ParseMount(bad); err == nil {
			t.Errorf("%q: expected error", bad)
		}
	}
}

func TestHashIgnoresEmptyCollections(t *testing.T) {
	a := Service{Name: "a", Image: "x"}
	b := Service{Name: "a", Image: "x", Env: map[string]string{}, Command: []string{}}
	if a.Hash() != b.Hash() {
		t.Error("empty and nil collections should hash the same")
	}
	b.Env = map[string]string{"K": "v"}
	if a.Hash() == b.Hash() {
		t.Error("env must change the hash")
	}
	if d := a.Diff(b); len(d) != 1 || d[0] != "env" {
		t.Errorf("diff = %v", d)
	}
}

func TestRedacted(t *testing.T) {
	s := Service{Env: map[string]string{"PASSWORD": "hunter2"}}
	r := s.Redacted()
	if r.Env["PASSWORD"] == "hunter2" || s.Env["PASSWORD"] != "hunter2" {
		t.Error("redaction must hash values and not modify the original")
	}
	if got := EnvChanges(map[string]string{"A": "1", "B": "2"}, map[string]string{"B": "3", "C": "4"}); len(got) != 3 || got[0] != "-A" || got[1] != "~B" || got[2] != "+C" {
		t.Errorf("EnvChanges = %v", got)
	}
}
