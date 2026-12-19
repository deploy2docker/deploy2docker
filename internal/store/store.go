// Package store keeps plans, approvals and the audit log in a local .d2d
// directory next to the compose file.
package store

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/deploy2docker/deploy2docker/internal/plan"
)

// Store is a .d2d directory.
type Store struct {
	Dir string
	mu  sync.Mutex
}

// Open creates the directory layout if needed.
func Open(dir string) (*Store, error) {
	for _, d := range []string{dir, filepath.Join(dir, "plans"), filepath.Join(dir, "approvals")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	gi := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(gi); errors.Is(err, os.ErrNotExist) {
		_ = os.WriteFile(gi, []byte("# plans can contain environment values\n*\n"), 0o600)
	}
	return &Store{Dir: dir}, nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// SavePlan stores a plan by ID.
func (s *Store) SavePlan(pl *plan.Plan) error {
	return writeJSON(filepath.Join(s.Dir, "plans", pl.ID+".json"), pl)
}

// LoadPlan loads a plan by ID or unique ID prefix and checks it was not
// edited.
func (s *Store) LoadPlan(id string) (*plan.Plan, error) {
	id = strings.TrimSpace(id)
	if len(id) < 4 {
		return nil, fmt.Errorf("plan id %q is too short", id)
	}
	matches, _ := filepath.Glob(filepath.Join(s.Dir, "plans", id+"*.json"))
	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("no plan %q; run plan first", id)
	case 1:
	default:
		return nil, fmt.Errorf("plan id %q is ambiguous", id)
	}
	b, err := os.ReadFile(matches[0])
	if err != nil {
		return nil, err
	}
	var pl plan.Plan
	if err := json.Unmarshal(b, &pl); err != nil {
		return nil, fmt.Errorf("plan %s: %w", id, err)
	}
	if err := pl.Verify(); err != nil {
		return nil, err
	}
	return &pl, nil
}

// Approval records that a human approved a plan.
type Approval struct {
	PlanID     string    `json:"plan_id"`
	ApprovedBy string    `json:"approved_by"`
	At         time.Time `json:"at"`
	AllowDeny  bool      `json:"allow_denied,omitempty"`
	// Via is how the approval was given: "terminal" or "mcp-client".
	Via string `json:"via,omitempty"`
}

// Approve stores an approval.
func (s *Store) Approve(a Approval) error {
	return writeJSON(filepath.Join(s.Dir, "approvals", a.PlanID+".json"), a)
}

// Approval returns the approval for a plan, if any.
func (s *Store) Approval(planID string) (*Approval, error) {
	b, err := os.ReadFile(filepath.Join(s.Dir, "approvals", planID+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var a Approval
	if err := json.Unmarshal(b, &a); err != nil {
		return nil, err
	}
	if a.PlanID != planID {
		return nil, fmt.Errorf("approval file for %s names plan %s", planID, a.PlanID)
	}
	return &a, nil
}

// Entry is one audit log line.
type Entry struct {
	Time    time.Time `json:"time"`
	Actor   string    `json:"actor"` // cli or mcp
	User    string    `json:"user,omitempty"`
	Host    string    `json:"host,omitempty"`
	Project string    `json:"project,omitempty"`
	PlanID  string    `json:"plan_id,omitempty"`
	Event   string    `json:"event"`
	Detail  any       `json:"detail,omitempty"`
	Error   string    `json:"error,omitempty"`
}

// Audit appends an entry to audit.jsonl. It never contains env values:
// callers pass redacted plans.
func (s *Store) Audit(e Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(s.Dir, "audit.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(b, '\n'))
	return err
}

// ReadAudit returns the last n entries (all when n <= 0).
func (s *Store) ReadAudit(n int) ([]Entry, error) {
	f, err := os.Open(filepath.Join(s.Dir, "audit.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Entry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		var e Entry
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			out = append(out, e)
		}
	}
	if n > 0 && len(out) > n {
		out = out[len(out)-n:]
	}
	return out, sc.Err()
}

// MarkApplied records that a plan ran, so it cannot run twice.
func (s *Store) MarkApplied(planID string) error {
	return writeJSON(filepath.Join(s.Dir, "plans", planID+".applied"), map[string]any{"plan_id": planID, "at": time.Now().UTC()})
}

// Applied reports whether a plan already ran.
func (s *Store) Applied(planID string) bool {
	_, err := os.Stat(filepath.Join(s.Dir, "plans", planID+".applied"))
	return err == nil
}
