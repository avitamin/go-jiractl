package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/avitamin/go-jiractl/internal/domain"
)

// FinalizeRun publishes an immutable snapshot only if the caller still owns the
// expected run revision. The revision claim, run retention and manifest row are
// committed together, so two callers cannot finalize the same revision.
func (s *Store) FinalizeRun(
	ctx context.Context,
	runRef string,
	ns domain.Namespace,
	expectedRevision string,
	runValue any,
	finish bool,
	build func(string) (any, error),
) (snapshotRef, nextRevision string, err error) {
	if !receiptPattern.MatchString(runRef) || expectedRevision == "" || build == nil {
		return "", "", invalidReference()
	}
	if err := validateWriteNamespace(ns); err != nil {
		return "", "", err
	}
	runData, err := json.Marshal(runValue)
	if err != nil {
		return "", "", storageError("record is not valid JSON")
	}
	snapshotRef, err = newRef("s")
	if err != nil {
		return "", "", storageError("cannot create reference")
	}
	value, err := build(snapshotRef)
	if err != nil {
		return "", "", err
	}
	snapshotData, err := json.Marshal(value)
	if err != nil {
		return "", "", storageError("record is not valid JSON")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", "", openError("update_manifest", err)
	}
	defer tx.Rollback()

	nextRevision, err = s.replaceRun(ctx, tx, runRef, ns, expectedRevision, runData, finish)
	if err != nil {
		return "", "", err
	}
	_, physicalMayChange, err := s.putRefTx(ctx, tx, "s", snapshotRef, ns, snapshotData, domain.Meta{}, time.Now().Add(s.retention).Unix())
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		tx.Rollback()
		if physicalMayChange {
			if reconcileErr := s.reconcilePhysicalUsage(context.WithoutCancel(ctx)); reconcileErr != nil {
				return "", "", reconcileErr
			}
		}
		return "", "", openError("update_manifest", err)
	}
	return snapshotRef, nextRevision, nil
}
