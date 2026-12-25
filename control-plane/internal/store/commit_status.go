package store

import (
	"context"
	"database/sql"
	"time"
)

// CommitStatus is a deployment state that GitHub does not know yet.
type CommitStatus struct {
	Deployment Deployment
	// State is "pending", "success", "failure" or, for a deployment that was stopped before it served, "error".
	State string
}

// DueCommitStatuses compares what GitHub was told with the deployments that changed since the cutoff. Success is final: what happens to an app later says nothing about its commit.
func (s *Store) DueCommitStatuses(ctx context.Context, now time.Time, cutoff time.Time) ([]CommitStatus, error) {
	deployments, err := s.openCommitStatuses(ctx, now, cutoff)
	if err != nil {
		return nil, err
	}
	var due []CommitStatus
	for _, d := range deployments {
		var told string
		if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(state), '') FROM commit_status WHERE deployment_id=?;`, d.ID).Scan(&told); err != nil {
			return nil, err
		}
		state := map[string]string{"pending": "pending", "building": "pending", "deploying": "pending", "running": "success", "failed": "failure"}[d.Status]
		if state == "" && told == "pending" {
			state = "error"
		}
		if state != "" && state != told {
			due = append(due, CommitStatus{Deployment: d, State: state})
		}
	}
	return due, nil
}

func (s *Store) openCommitStatuses(ctx context.Context, now time.Time, cutoff time.Time) ([]Deployment, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT * FROM deployments d
WHERE updated_at>? AND NOT EXISTS (SELECT 1 FROM commit_status c WHERE c.deployment_id=d.id AND (c.state='success' OR c.next_at>?))
ORDER BY id;`, timestamp(cutoff), timestamp(now))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanDeployments(rows)
}

// CommitStatusSent records that GitHub accepted a state.
func (s *Store) CommitStatusSent(ctx context.Context, deploymentID int64, state string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO commit_status(deployment_id, state) VALUES(?, ?) ON CONFLICT(deployment_id) DO UPDATE SET state=excluded.state, attempts=0, next_at='';`, deploymentID, state)
	return err
}

// PostponeCommitStatus waits before the next attempt, longer each time.
func (s *Store) PostponeCommitStatus(ctx context.Context, deploymentID int64) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var attempts int
		if err := tx.QueryRowContext(ctx, `INSERT INTO commit_status(deployment_id, attempts) VALUES(?, 1) ON CONFLICT(deployment_id) DO UPDATE SET attempts=attempts+1 RETURNING attempts;`, deploymentID).Scan(&attempts); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE commit_status SET next_at=? WHERE deployment_id=?;`, timestamp(time.Now().Add(retryDelay(attempts))), deploymentID)
		return err
	})
}
