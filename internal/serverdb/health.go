package serverdb

import (
	"context"
	"errors"
)

// Health states (docs/design/3.0/10-upkeep.md, Health).
const (
	HealthOK   = "ok"
	HealthWarn = "warn"
	HealthFail = "fail"
)

// HealthScopeServer is the scope of a check that isn't one signet's.
const HealthScopeServer = "server"

// HealthRow is one check's state. Messages never carry signet content.
type HealthRow struct {
	Scope   string `json:"scope"`
	Check   string `json:"check"`
	State   string `json:"state"`
	Since   int64  `json:"since"`
	LastOK  *int64 `json:"last_ok_at,omitempty"`
	Message string `json:"message"`
}

// SetHealth records one check's state at now (Unix nanoseconds). Since
// holds while the state holds; an ok records the last success.
func (s *Store) SetHealth(ctx context.Context, scope, check, state, message string, now int64) error {
	if state != HealthOK && state != HealthWarn && state != HealthFail {
		return errors.New("unknown health state")
	}
	var lastOK any
	if state == HealthOK {
		lastOK = now
	}
	_, err := s.DB.Writer.ExecContext(ctx, `INSERT INTO health (signet_slug, check_name, state, since, last_ok_at, message) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (signet_slug, check_name) DO UPDATE SET
		since = CASE WHEN health.state = excluded.state THEN health.since ELSE excluded.since END,
		last_ok_at = coalesce(excluded.last_ok_at, health.last_ok_at), state = excluded.state, message = excluded.message`,
		scope, check, state, now, lastOK, message)
	return err
}

// Health returns every check, by scope and name.
func (s *Store) Health(ctx context.Context) ([]HealthRow, error) {
	rows, err := s.DB.Reader.QueryContext(ctx, "SELECT signet_slug, check_name, state, since, last_ok_at, message FROM health ORDER BY signet_slug, check_name")
	if err != nil {
		return nil, err
	}
	out := []HealthRow{}
	for rows.Next() {
		var h HealthRow
		if err := rows.Scan(&h.Scope, &h.Check, &h.State, &h.Since, &h.LastOK, &h.Message); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, h)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// Overall is the worst state among rows; ok when there are none.
func Overall(rows []HealthRow) string {
	worst := HealthOK
	for _, h := range rows {
		switch {
		case h.State == HealthFail:
			return HealthFail
		case h.State == HealthWarn:
			worst = HealthWarn
		}
	}
	return worst
}
