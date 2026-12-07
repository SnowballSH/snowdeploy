package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/SnowballSH/snowdeploy/internal/journal"
)

const orphanDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func orphanReceipt(t *testing.T, e journal.Entry) journal.Entry {
	t.Helper()
	j, err := journal.Open(filepath.Join(t.TempDir(), "journal.db"))
	if err != nil {
		t.Fatalf("journal.Open: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })

	e.Service, e.Action, e.Actor = "web", journal.ActionDeploy, "admin"
	e.NewDigest = orphanDigest
	if _, err := j.Begin(e); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := failOrphanedDeploys(j); err != nil {
		t.Fatalf("failOrphanedDeploys: %v", err)
	}
	got, err := j.Recent("web", 1)
	if err != nil || len(got) != 1 {
		t.Fatalf("Recent = %+v, %v", got, err)
	}
	if got[0].State != journal.StateFailed || got[0].FinishedAt.IsZero() {
		t.Fatalf("orphan was not closed out as failed: %+v", got[0])
	}
	return got[0]
}

// A run that died after its merge cannot be re-run: main already pins the
// digest, so the same deploy is refused. The receipt must point at Converge.
func TestOrphanedDeployPastItsMergePointsAtConverge(t *testing.T) {
	got := orphanReceipt(t, journal.Entry{
		State: "reconciling", PRNumber: 7, MergeSHA: "abc1234",
	})
	for _, want := range []string{"abc1234", "main already pins " + orphanDigest, "Converge will apply it"} {
		if !strings.Contains(got.Detail, want) {
			t.Errorf("detail = %q, want it to contain %q", got.Detail, want)
		}
	}
	if strings.Contains(got.Detail, "re-run") {
		t.Errorf("detail tells the operator to re-run a deploy main already pins: %q", got.Detail)
	}
}

func TestOrphanedDeployBeforeItsMergeStillSaysToReRun(t *testing.T) {
	proposed := orphanReceipt(t, journal.Entry{State: "checks", PRNumber: 7})
	if !strings.Contains(proposed.Detail, "PR #7 may still be open") ||
		!strings.Contains(proposed.Detail, "re-run") {
		t.Errorf("detail = %q, want the open pull request and a re-run", proposed.Detail)
	}

	early := orphanReceipt(t, journal.Entry{State: "detected"})
	if !strings.HasSuffix(early.Detail, "; re-run") {
		t.Errorf("detail = %q, want a plain re-run", early.Detail)
	}
}
