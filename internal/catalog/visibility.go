package catalog

import (
	"context"
	"strings"
)

// Hiding returns a view of the store that behaves as if the given files did not
// exist: listings, detail pages and counts leave them out, and an item whose
// files are all hidden is not found. It is how a per-file deny reaches the
// catalog. The receiver is not changed.
func (s *Store) Hiding(fileIDs []string) *Store {
	c := *s
	c.hidden = ""
	if len(fileIDs) > 0 {
		quoted := make([]string, len(fileIDs))
		for i, id := range fileIDs {
			quoted[i] = "'" + strings.ReplaceAll(id, "'", "''") + "'"
		}
		// A literal list, not parameters: it appears in several places of a
		// query and can be longer than SQLite's parameter limit.
		c.hidden = "(" + strings.Join(quoted, ",") + ")"
	}
	return &c
}

// shown is the condition that leaves hidden files out of a join on col.
func (s *Store) shown(col string) string {
	if s.hidden == "" {
		return ""
	}
	return " AND " + col + " NOT IN " + s.hidden
}

// visible is a condition that is false for an item all of whose files are
// hidden. ref is the SQL naming the item's id. Items without any hidden file
// are not affected.
func (s *Store) visible(itemType, ref string) string {
	if s.hidden == "" {
		return "1 = 1"
	}
	var link string
	switch itemType {
	case "movie":
		link = "movie_files x WHERE x.movie_id = " + ref
	case "episode":
		link = "episode_files x WHERE x.episode_id = " + ref
	case "season":
		link = "episodes ve JOIN episode_files x ON x.episode_id = ve.id WHERE ve.season_id = " + ref
	case "show":
		link = "episodes ve JOIN episode_files x ON x.episode_id = ve.id WHERE ve.show_id = " + ref
	default:
		return "1 = 0"
	}
	return "(NOT EXISTS (SELECT 1 FROM " + link + " AND x.file_id IN " + s.hidden + ")" +
		" OR EXISTS (SELECT 1 FROM " + link + " AND x.file_id NOT IN " + s.hidden +
		" AND EXISTS (SELECT 1 FROM indexed_files xf WHERE xf.id = x.file_id AND xf.status != 'deleted')))"
}

// Visible reports whether an item still shows with the hidden files left out.
func (s *Store) Visible(ctx context.Context, itemType, id string) (bool, error) {
	if s.hidden == "" {
		return true, nil
	}
	var ok bool
	// ?1 may appear any number of times.
	err := s.db.QueryRowContext(ctx, `SELECT `+s.visible(itemType, "?1"), id).Scan(&ok)
	return ok, err
}

// FilePath is a video file's id and its path relative to the library root.
type FilePath struct{ ID, RelPath string }

// VideoFiles lists the files belonging to an item, or to every movie and
// episode when itemType is "".
func (s *Store) VideoFiles(ctx context.Context, itemType, id string) ([]FilePath, error) {
	var ids string
	var args []any
	switch itemType {
	case "":
		ids = `SELECT file_id FROM movie_files UNION ALL SELECT file_id FROM episode_files`
	case "movie":
		ids, args = `SELECT file_id FROM movie_files WHERE movie_id = ?`, []any{id}
	case "episode":
		ids, args = `SELECT file_id FROM episode_files WHERE episode_id = ?`, []any{id}
	case "season", "show":
		col := "season_id"
		if itemType == "show" {
			col = "show_id"
		}
		ids, args = `SELECT x.file_id FROM episodes e JOIN episode_files x ON x.episode_id = e.id WHERE e.`+col+` = ?`, []any{id}
	default:
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, rel_path FROM indexed_files WHERE status != 'deleted' AND id IN (`+ids+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []FilePath
	for rows.Next() {
		var f FilePath
		if err := rows.Scan(&f.ID, &f.RelPath); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
