package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

var (
	ErrDomainTaken = errors.New("this domain belongs to another app")
	ErrNoDomain    = errors.New("this app does not have this domain")
)

// AddDomain leads a domain to an app. Repeating it is harmless.
func (s *Store) AddDomain(ctx context.Context, app string, domain string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var found int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM apps WHERE name=?;`, app).Scan(&found); err != nil {
			return err
		}
		if found == 0 {
			return ErrAppUnclaimed
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO app_domains(domain, app_name, created_at) VALUES(?, ?, ?) ON CONFLICT(domain) DO NOTHING;`, domain, app, timestamp(time.Now())); err != nil {
			return err
		}
		var owner string
		if err := tx.QueryRowContext(ctx, `SELECT app_name FROM app_domains WHERE domain=?;`, domain).Scan(&owner); err != nil {
			return err
		}
		if owner != app {
			return ErrDomainTaken
		}
		return nil
	})
}

// RemoveDomain takes a domain away from an app.
func (s *Store) RemoveDomain(ctx context.Context, app string, domain string) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM app_domains WHERE domain=? AND app_name=?;`, domain, app)
	if err != nil {
		return err
	}
	if deleted, err := result.RowsAffected(); err != nil {
		return err
	} else if deleted == 0 {
		return ErrNoDomain
	}
	return nil
}

// Domains returns the additional domains of every app, in alphabetical order.
func (s *Store) Domains(ctx context.Context) (map[string][]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT app_name, domain FROM app_domains ORDER BY domain;`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	domains := make(map[string][]string)
	for rows.Next() {
		var app, domain string
		if err := rows.Scan(&app, &domain); err != nil {
			return nil, err
		}
		domains[app] = append(domains[app], domain)
	}
	return domains, rows.Err()
}

// HasRunningAppWithDomain tells whether an additional domain leads to an app that runs.
func (s *Store) HasRunningAppWithDomain(ctx context.Context, domain string) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM app_domains a JOIN deployments d ON d.app_name=a.app_name WHERE a.domain=? AND d.status='running');`, domain).Scan(&found)
	return found, err
}
