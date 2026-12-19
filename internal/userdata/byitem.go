package userdata

import (
	"context"
	"database/sql"
	"encoding/json"
)

// Lookups for only the items a request shows, so its cost does not grow with
// everything a person has ever watched.

// refsJSON encodes refs as [[library, type, id], …] for json_each.
func refsJSON(refs []Ref) string {
	a := make([][3]string, len(refs))
	for i, r := range refs {
		a[i] = [3]string{r.LibraryID, r.Type, r.ID}
	}
	b, _ := json.Marshal(a)
	return string(b)
}

const refRows = `SELECT json_extract(value, '$[0]'), json_extract(value, '$[1]'), json_extract(value, '$[2]') FROM json_each(?)`

const stateSelect = `SELECT library_id, item_type, item_id, show_id, file_id, position_secs,
	duration_secs, played, play_count, audio_language, subtitle_language, last_played_at
	FROM playback_state WHERE user_id = ? `

func (s *Store) queryStates(ctx context.Context, query string, args ...any) ([]*State, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*State
	for rows.Next() {
		st := &State{}
		var show, file, audio, sub, last sql.NullString
		if err := rows.Scan(&st.LibraryID, &st.Type, &st.ID, &show, &file, &st.PositionSecs, &st.DurationSecs,
			&st.Played, &st.PlayCount, &audio, &sub, &last); err != nil {
			return nil, err
		}
		st.ShowID, st.FileID, st.AudioLanguage, st.SubtitleLanguage, st.LastPlayedAt =
			show.String, file.String, audio.String, sub.String, last.String
		out = append(out, st)
	}
	return out, rows.Err()
}

// StatesFor returns a person's playback states for these items.
func (s *Store) StatesFor(ctx context.Context, userID string, refs []Ref) ([]*State, error) {
	return s.queryStates(ctx, stateSelect+`AND (library_id, item_type, item_id) IN (`+refRows+`)`,
		userID, refsJSON(refs))
}

// ShowStates returns a person's episode states for these shows.
func (s *Store) ShowStates(ctx context.Context, userID string, shows []Ref) ([]*State, error) {
	ids := make([]string, len(shows))
	for i, r := range shows {
		ids[i] = r.ID
	}
	b, _ := json.Marshal(ids)
	// show_id is narrowed first so the (user_id, show_id) index is used.
	return s.queryStates(ctx, stateSelect+`AND show_id IN (SELECT value FROM json_each(?)) AND item_type = 'episode'
		AND (library_id, 'show', show_id) IN (`+refRows+`)`, userID, string(b), refsJSON(shows))
}

// ListMembershipFor is ListMembership for these items only.
func (s *Store) ListMembershipFor(ctx context.Context, userID string, refs []Ref) (map[string]map[string]bool, error) {
	// The lists are named so the primary key (user, list, item) is used.
	rows, err := s.db.QueryContext(ctx, `SELECT list, library_id, item_type, item_id FROM user_items
		WHERE user_id = ? AND list IN ('favorite', 'watchlist') AND (library_id, item_type, item_id) IN (`+refRows+`)`,
		userID, refsJSON(refs))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]map[string]bool{}
	for rows.Next() {
		var list string
		var r Ref
		if err := rows.Scan(&list, &r.LibraryID, &r.Type, &r.ID); err != nil {
			return nil, err
		}
		k := r.Key()
		if out[k] == nil {
			out[k] = map[string]bool{}
		}
		out[k][list] = true
	}
	return out, rows.Err()
}

// ItemHistory lists a person's history of one item, newest first.
func (s *Store) ItemHistory(ctx context.Context, userID string, r Ref, limit int) ([]HistoryEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, library_id, item_type, item_id, COALESCE(show_id, ''),
		watched_at, watched_secs FROM watch_history
		WHERE library_id = ? AND item_type = ? AND item_id = ? AND user_id = ? ORDER BY watched_at DESC LIMIT ?`,
		r.LibraryID, r.Type, r.ID, userID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []HistoryEntry{}
	for rows.Next() {
		var h HistoryEntry
		if err := rows.Scan(&h.EntryID, &h.LibraryID, &h.Type, &h.ID, &h.ShowID, &h.WatchedAt, &h.WatchedSecs); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
