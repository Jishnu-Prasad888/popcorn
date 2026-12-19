package catalog

import (
	"context"
	"database/sql"
	"errors"
)

// EpisodeProgress returns what a progress report needs about an episode: its
// show and where the credits start (nil when not marked). Players report
// every few seconds, so this is one row rather than the whole Episode.
func (s *Store) EpisodeProgress(ctx context.Context, id string) (showID string, creditsStart *float64, err error) {
	var cs sql.NullFloat64
	err = s.db.QueryRowContext(ctx, `SELECT show_id, credits_start FROM episodes WHERE id = ?`, id).Scan(&showID, &cs)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, ErrNotFound
	}
	if err != nil {
		return "", nil, err
	}
	if cs.Valid {
		creditsStart = &cs.Float64
	}
	return showID, creditsStart, nil
}
