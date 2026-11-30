package store

import (
	"context"
	"testing"
)

func TestFinalizeRunMigratesLegacyRunAndPublishesSelfReference(t *testing.T) {
	s, err := Open(testRoot(t), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	run := map[string]any{"state": "complete"}
	runRef, err := s.Save(ctx, "r", localNS(), run)
	if err != nil {
		t.Fatal(err)
	}
	var loaded map[string]any
	revision, err := s.LoadRun(ctx, runRef, localNS(), &loaded)
	if err != nil {
		t.Fatal(err)
	}
	snapshotRef, nextRevision, err := s.FinalizeRun(ctx, runRef, localNS(), revision, loaded, true, func(ref string) (any, error) {
		return map[string]any{"snapshot_ref": ref, "run_ref": runRef}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if snapshotRef == "" || nextRevision == "" || nextRevision == revision {
		t.Fatalf("snapshot=%q revision=%q previous=%q", snapshotRef, nextRevision, revision)
	}
	var snapshot map[string]any
	if err := s.Load(ctx, snapshotRef, localNS(), &snapshot); err != nil || snapshot["snapshot_ref"] != snapshotRef || snapshot["run_ref"] != runRef {
		t.Fatalf("snapshot=%#v err=%v", snapshot, err)
	}
	loadedRevision, err := s.LoadRun(ctx, runRef, localNS(), &loaded)
	if err != nil || loadedRevision != nextRevision || loaded["state"] != "complete" {
		t.Fatalf("legacy run lost: %#v revision=%q err=%v", loaded, loadedRevision, err)
	}
}
