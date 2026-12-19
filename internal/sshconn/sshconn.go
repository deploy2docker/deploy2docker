// Package sshconn opens SSH connections with host key verification.
package sshconn

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Target is a parsed ssh://user@host:port address.
type Target struct {
	User string
	Host string
	Port int
}

func (t Target) String() string {
	return fmt.Sprintf("ssh://%s@%s", t.User, net.JoinHostPort(t.Host, strconv.Itoa(t.Port)))
}

// Addr is host:port.
func (t Target) Addr() string { return net.JoinHostPort(t.Host, strconv.Itoa(t.Port)) }

// ParseTarget accepts "ssh://user@host:port", "user@host:port", "user@host"
// or "host".
func ParseTarget(s string) (Target, error) {
	if !strings.HasPrefix(s, "ssh://") {
		s = "ssh://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return Target{}, fmt.Errorf("invalid ssh address %q: %w", s, err)
	}
	if u.Path != "" && u.Path != "/" {
		return Target{}, fmt.Errorf("invalid ssh address %q: unexpected path %q", s, u.Path)
	}
	if _, hasPw := u.User.Password(); hasPw {
		return Target{}, fmt.Errorf("passwords in addresses are not supported; use an SSH key or agent")
	}
	t := Target{Host: u.Hostname(), Port: 22, User: u.User.Username()}
	if t.Host == "" {
		return Target{}, fmt.Errorf("invalid ssh address %q: missing host", s)
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return Target{}, fmt.Errorf("invalid ssh port %q", p)
		}
		t.Port = n
	}
	if t.User == "" {
		if cu, err := user.Current(); err == nil {
			t.User = cu.Username
		} else {
			t.User = "root"
		}
	}
	return t, nil
}

// Options controls authentication and host key checking.
type Options struct {
	KeyPath        string // explicit private key; otherwise agent + default keys
	KnownHosts     string // defaults to ~/.ssh/known_hosts
	InsecureNoHost bool   // skip host key checking (tests only)
	Timeout        time.Duration
}

// Dial connects to the target.
func Dial(t Target, o Options) (*ssh.Client, error) {
	auths, closer, err := authMethods(o.KeyPath)
	if err != nil {
		return nil, err
	}
	defer closer()
	if len(auths) == 0 {
		return nil, errors.New("no SSH credentials found: start ssh-agent, or pass --ssh-key")
	}
	hk, err := hostKeyCallback(o)
	if err != nil {
		return nil, err
	}
	timeout := o.Timeout
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	cfg := &ssh.ClientConfig{
		User:              t.User,
		Auth:              auths,
		HostKeyCallback:   hk,
		HostKeyAlgorithms: knownAlgorithms(hk, t),
		Timeout:           timeout,
	}
	c, err := ssh.Dial("tcp", t.Addr(), cfg)
	if err != nil {
		var kerr *knownhosts.KeyError
		if errors.As(err, &kerr) {
			if len(kerr.Want) == 0 {
				return nil, fmt.Errorf("host %s is not in %s; verify its fingerprint and add it (for example: ssh -p %d %s@%s once)", t.Addr(), knownHostsPath(o), t.Port, t.User, t.Host)
			}
			return nil, fmt.Errorf("HOST KEY MISMATCH for %s: the server's key does not match %s. Refusing to connect", t.Addr(), knownHostsPath(o))
		}
		return nil, fmt.Errorf("ssh %s: %w", t, err)
	}
	return c, nil
}

// knownAlgorithms asks the known_hosts callback which key types it holds
// for this host, so the server is asked for a key we can verify. Without
// this, a server that offers an ECDSA key first fails against a known
// ED25519 entry.
func knownAlgorithms(hk ssh.HostKeyCallback, t Target) []string {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil
	}
	probe, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil
	}
	addr, err := net.ResolveTCPAddr("tcp", t.Addr())
	if err != nil {
		return nil
	}
	var kerr *knownhosts.KeyError
	if !errors.As(hk(t.Addr(), addr, probe.PublicKey()), &kerr) || len(kerr.Want) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var algos []string
	add := func(a ...string) {
		for _, x := range a {
			if !seen[x] {
				seen[x] = true
				algos = append(algos, x)
			}
		}
	}
	for _, k := range kerr.Want {
		switch typ := k.Key.Type(); typ {
		case ssh.KeyAlgoRSA:
			add(ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA)
		default:
			add(typ)
		}
	}
	return algos
}

func knownHostsPath(o Options) string {
	if o.KnownHosts != "" {
		return o.KnownHosts
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".ssh", "known_hosts")
}

func hostKeyCallback(o Options) (ssh.HostKeyCallback, error) {
	if o.InsecureNoHost {
		return ssh.InsecureIgnoreHostKey(), nil //nolint:gosec // explicit opt-in for tests
	}
	p := knownHostsPath(o)
	cb, err := knownhosts.New(p)
	if err != nil {
		return nil, fmt.Errorf("reading known hosts %s: %w", p, err)
	}
	return cb, nil
}

func authMethods(keyPath string) ([]ssh.AuthMethod, func(), error) {
	var methods []ssh.AuthMethod
	closer := func() {}
	if keyPath != "" {
		signer, err := loadKey(keyPath)
		if err != nil {
			return nil, closer, err
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, closer, nil
	}
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		if conn, err := net.Dial("unix", sock); err == nil {
			closer = func() { _ = conn.Close() }
			methods = append(methods, ssh.PublicKeysCallback(agent.NewClient(conn).Signers))
		}
	}
	home, _ := os.UserHomeDir()
	var signers []ssh.Signer
	for _, name := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
		if s, err := loadKey(filepath.Join(home, ".ssh", name)); err == nil {
			signers = append(signers, s)
		}
	}
	if len(signers) > 0 {
		methods = append(methods, ssh.PublicKeys(signers...))
	}
	return methods, closer, nil
}

func loadKey(path string) (ssh.Signer, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s, err := ssh.ParsePrivateKey(b)
	if err != nil {
		var pp *ssh.PassphraseMissingError
		if errors.As(err, &pp) {
			return nil, fmt.Errorf("key %s is passphrase protected; load it into ssh-agent instead", path)
		}
		return nil, fmt.Errorf("key %s: %w", path, err)
	}
	return s, nil
}
