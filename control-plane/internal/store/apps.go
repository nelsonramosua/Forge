package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

var (
	ErrAppOwned         = errors.New("this app name belongs to another repository")
	ErrAppUnclaimed     = errors.New("this app has no repository yet")
	ErrAppActive        = errors.New("this app still has active deployments; stop them first")
	ErrAlreadyDelivered = errors.New("this webhook was already processed")
)

// AppOwner returns the repository that owns an app name.
func (s *Store) AppOwner(ctx context.Context, name string) (string, bool, error) {
	var repo string
	err := s.db.QueryRowContext(ctx, `SELECT repo_full_name FROM apps WHERE name=?;`, name).Scan(&repo)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return repo, err == nil, err
}

// ClaimApp binds an app name to a repository, or confirms that it already is.
func (s *Store) ClaimApp(ctx context.Context, name string, repo string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error { return claimApp(ctx, tx, name, repo) })
}

// claimApp starts with a write, so the transaction holds SQLite's write lock before it reads the owner.
func claimApp(ctx context.Context, tx *sql.Tx, name string, repo string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO apps(name, repo_full_name, created_at) VALUES(?, ?, ?) ON CONFLICT(name) DO NOTHING;`, name, repo, timestamp(time.Now())); err != nil {
		return err
	}
	var owner string
	if err := tx.QueryRowContext(ctx, `SELECT repo_full_name FROM apps WHERE name=?;`, name).Scan(&owner); err != nil {
		return err
	}
	if !strings.EqualFold(owner, repo) {
		return ErrAppOwned
	}
	return nil
}

// CreateDeploymentForRepo claims the app name, creates the deployment and stops the older ones that are not running yet, all together. A webhook passes the hash of its body: the same body creates another deployment only if the previous one failed.
func (s *Store) CreateDeploymentForRepo(ctx context.Context, repo string, delivery string, d Deployment) (Deployment, error) {
	_, err := s.transition(ctx, func(t *transition) error {
		tx := t.tx
		if err := claimApp(ctx, tx, d.AppName, repo); err != nil {
			return err
		}
		if delivery != "" {
			var status string
			err := tx.QueryRowContext(ctx, `SELECT d.status FROM webhook_deliveries w JOIN deployments d ON d.id=w.deployment_id WHERE w.body_sha256=?;`, delivery).Scan(&status)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if err == nil && status != "failed" {
				return ErrAlreadyDelivered
			}
		}
		// One that has served and is being started again goes on, in case the new version does not work.
		unfinished, err := t.deployments(`SELECT * FROM deployments d WHERE app_name=? AND status IN ('pending', 'building', 'deploying') AND NOT `+wasLive+`;`, d.AppName)
		if err != nil {
			return err
		}
		for i := range unfinished {
			if err := t.stop(&unfinished[i]); err != nil {
				return err
			}
		}
		if d, err = insertDeployment(ctx, tx, d); err != nil || delivery == "" {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO webhook_deliveries(body_sha256, deployment_id) VALUES(?, ?) ON CONFLICT(body_sha256) DO UPDATE SET deployment_id=excluded.deployment_id;`, delivery, d.ID)
		return err
	})
	if err != nil {
		return Deployment{}, err
	}
	return d, nil
}

// ReleaseApp frees an app name, deletes its secrets and forgets its data, so that the next owner gets neither.
func (s *Store) ReleaseApp(ctx context.Context, name string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `DELETE FROM apps WHERE name=?;`, name)
		if err != nil {
			return err
		}
		if deleted, err := result.RowsAffected(); err != nil {
			return err
		} else if deleted == 0 {
			return ErrAppUnclaimed
		}
		if err := appIdle(ctx, tx, name); err != nil {
			return err
		}
		// Only the files stay on the worker; the next owner gets another volume.
		if _, err := tx.ExecContext(ctx, `DELETE FROM app_data WHERE app_name=?;`, name); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM secrets WHERE app_name=?;`, name)
		return err
	})
}

func (s *Store) inTx(ctx context.Context, work func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := work(tx); err != nil {
		return err
	}
	return tx.Commit()
}
