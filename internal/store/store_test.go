package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/deploy2docker/deploy2docker/internal/plan"
)

func TestPlansApprovalsAudit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".d2d")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	pl := plan.NewManual("app", "h", plan.State{}, []plan.Action{{Kind: plan.Restart, Service: "web", Summary: "restart web"}})
	if err := s.SavePlan(pl); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadPlan(pl.ID[:6])
	if err != nil || got.ID != pl.ID {
		t.Fatalf("load by prefix: %v %v", got, err)
	}
	if _, err := s.LoadPlan("ab"); err == nil {
		t.Error("short ids must be rejected")
	}

	// Editing a stored plan is detected.
	p := filepath.Join(dir, "plans", pl.ID+".json")
	b, _ := os.ReadFile(p)
	for _, edit := range [][2]string{{"restart web", "remove everything"}, {`"web"`, `"db"`}} {
		_ = os.WriteFile(p, []byte(strings.Replace(string(b), edit[0], edit[1], 1)), 0o600)
		if _, err := s.LoadPlan(pl.ID); err == nil {
			t.Errorf("edit %q must be rejected", edit[0])
		}
	}
	_ = os.WriteFile(p, b, 0o600)

	if a, _ := s.Approval(pl.ID); a != nil {
		t.Error("no approval yet")
	}
	if err := s.Approve(Approval{PlanID: pl.ID, ApprovedBy: "me", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if a, err := s.Approval(pl.ID); err != nil || a == nil || a.ApprovedBy != "me" {
		t.Errorf("approval = %+v %v", a, err)
	}
	if s.Applied(pl.ID) {
		t.Error("not applied yet")
	}
	_ = s.MarkApplied(pl.ID)
	if !s.Applied(pl.ID) {
		t.Error("should be applied")
	}

	for i := 0; i < 5; i++ {
		if err := s.Audit(Entry{Event: "e", PlanID: pl.ID}); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := s.ReadAudit(3)
	if err != nil || len(entries) != 3 {
		t.Errorf("audit tail = %d %v", len(entries), err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "audit.jsonl")); fi.Mode().Perm() != 0o600 {
		t.Errorf("audit log mode = %v", fi.Mode().Perm())
	}
}
