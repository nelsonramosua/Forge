package store

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// migrate applies every migration that the database does not have yet. SQLite's user_version holds the number of the last one, and it changes in the same transaction as the schema.
func (s *Store) migrate(ctx context.Context) error {
	files, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		return err
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRowContext(ctx, `PRAGMA user_version;`).Scan(&version); err != nil {
			return err
		}
		if version > len(files) {
			return fmt.Errorf("the database has schema version %d, but this control plane knows only %d; install a newer one", version, len(files))
		}
		for _, name := range files[version:] {
			script, err := migrationFiles.ReadFile(name)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, string(script)); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version=%d;`, len(files)))
		return err
	})
}
