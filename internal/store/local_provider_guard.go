package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

var ErrLocalProviderUnresolved = errors.New("previous local run is unresolved or untracked; do not resend")

// ClaimLocalProviderRun reserves a Job before any Provider operation.
func (s *Store) ClaimLocalProviderRun(ctx context.Context, jobID string, expectedRevision uint64, runID string) error {
	if runID == "" {
		return errors.New("local run identity is required")
	}
	tx, err := beginImmediateSQLiteTransaction(ctx, s.db)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var revision int64
	var payload, hash, created, updated string
	if err := tx.QueryRowContext(ctx, `SELECT revision, payload_json, integrity_sha256, created_at, updated_at
		FROM job_aggregates WHERE job_id = ?`, jobID).Scan(&revision, &payload, &hash, &created, &updated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	job, err := decodeJobAggregate(jobID, revision, payload, hash, created, updated)
	if err != nil {
		return err
	}
	if job.Revision != expectedRevision {
		return ErrRevisionConflict
	}
	var completed sql.NullInt64
	err = tx.QueryRowContext(ctx, "SELECT completed_revision FROM local_provider_guard WHERE job_id = ?", jobID).Scan(&completed)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if len(job.JobMessages) != 0 {
			return ErrLocalProviderUnresolved
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO local_provider_guard (job_id, run_id) VALUES (?, ?)", jobID, runID)
	case err != nil:
		return err
	case !completed.Valid || completed.Int64 != revision:
		return ErrLocalProviderUnresolved
	default:
		_, err = tx.ExecContext(ctx, "UPDATE local_provider_guard SET run_id = ?, completed_revision = NULL WHERE job_id = ?", runID, jobID)
	}
	if err != nil {
		return fmt.Errorf("claim local Provider run: %w", err)
	}
	return tx.Commit()
}

// CompleteLocalProviderRun only releases the matching claim after a clean run.
func (s *Store) CompleteLocalProviderRun(ctx context.Context, jobID, runID string, revision uint64) error {
	result, err := s.db.ExecContext(ctx, `UPDATE local_provider_guard
		SET completed_revision = ?
		WHERE job_id = ? AND run_id = ? AND completed_revision IS NULL
		AND EXISTS (SELECT 1 FROM job_aggregates WHERE job_id = ? AND revision = ?)`,
		revision, jobID, runID, jobID, revision)
	if err != nil {
		return fmt.Errorf("complete local Provider run: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return ErrLocalProviderUnresolved
	}
	return nil
}
