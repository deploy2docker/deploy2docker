package sshconn

import "testing"

func TestParseTarget(t *testing.T) {
	cases := map[string]Target{
		"ssh://deploy@example.com:2222": {User: "deploy", Host: "example.com", Port: 2222},
		"deploy@example.com":            {User: "deploy", Host: "example.com", Port: 22},
		"root@10.0.0.1:22":              {User: "root", Host: "10.0.0.1", Port: 22},
		"ssh://u@[::1]:2200":            {User: "u", Host: "::1", Port: 2200},
	}
	for in, want := range cases {
		got, err := ParseTarget(in)
		if err != nil || got != want {
			t.Errorf("%s: got %+v %v", in, got, err)
		}
	}
	for _, bad := range []string{"ssh://u:pw@h", "ssh://u@h:99999", "ssh://u@h/path", "ssh://"} {
		if _, err := ParseTarget(bad); err == nil {
			t.Errorf("%q: expected error", bad)
		}
	}
}
