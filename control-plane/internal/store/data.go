package store

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
)

// maxVolume is the largest volume number that the launcher accepts.
const maxVolume = 100_000_000

var (
	ErrNoData        = errors.New("this app has no persistent data")
	ErrDataElsewhere = errors.New("another worker has the data of this app")
)

// AppData says where the persistent data of an app is. Used tells whether a version with it has served.
type AppData struct {
	Volume  int64
	AgentID string
	Used    bool
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func appData(ctx context.Context, db rowQuerier, app string) (AppData, bool, error) {
	var data AppData
	err := db.QueryRowContext(ctx, `SELECT volume, agent_id, used FROM app_data WHERE app_name=?;`, app).Scan(&data.Volume, &data.AgentID, &data.Used)
	if err == sql.ErrNoRows {
		return AppData{}, false, nil
	}
	return data, err == nil, err
}

// AppData returns the volume of an app, if it has one.
func (s *Store) AppData(ctx context.Context, app string) (AppData, bool, error) {
	return appData(ctx, s.db, app)
}

// placeAppData ties the data of an app to the worker of its first deployment. Every later one has to go there too, also while no version has served, because two versions may start at the same time.
func (t *transition) placeAppData(app string, agentID string) error {
	for {
		data, found, err := appData(t.ctx, t.tx, app)
		if err != nil {
			return err
		}
		if found && data.AgentID != agentID {
			return ErrDataElsewhere
		}
		if found {
			return nil
		}
		// If the number is taken, nothing is inserted and the loop tries another one.
		volume := 1 + rand.Int64N(maxVolume) // #nosec G404 -- a number that is unlikely to repeat, not a secret.
		if err := t.exec(`INSERT INTO app_data(app_name, volume, agent_id) VALUES(?, ?, ?) ON CONFLICT DO NOTHING;`, app, volume, agentID); err != nil {
			return err
		}
	}
}

// ForgetAppData makes the next deployment of an app start with an empty volume on any worker. The files stay where they are. It returns what was forgotten.
func (s *Store) ForgetAppData(ctx context.Context, app string) (AppData, error) {
	var data AppData
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var found bool
		var err error
		if data, found, err = appData(ctx, tx, app); err != nil {
			return err
		} else if !found {
			return ErrNoData
		}
		if err := appIdle(ctx, tx, app); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM app_data WHERE app_name=?;`, app)
		return err
	})
	return data, err
}

// appIdle fails while an app has deployments that run or may start.
func appIdle(ctx context.Context, tx *sql.Tx, app string) error {
	var active int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM deployments WHERE app_name=? AND (status NOT IN ('failed', 'stopped') OR agent_state='`+AgentStateStarted+`');`, app).Scan(&active); err != nil {
		return err
	}
	if active > 0 {
		return ErrAppActive
	}
	return nil
}
