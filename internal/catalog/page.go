package catalog

import (
	"context"
	"encoding/json"
)

// pageKeys are the sort orders Page does in SQL: what each compares before the
// title. It must order as the listing handler's sortCards does.
var pageKeys = map[string]struct{ movie, show string }{
	"":      {},
	"title": {},
	"release": {
		"CASE WHEN COALESCE(i.release_date, '') = '' AND i.year > 0 THEN CAST(i.year AS TEXT) ELSE COALESCE(i.release_date, '') END",
		"CASE WHEN COALESCE(i.first_air_date, '') = '' AND i.year > 0 THEN CAST(i.year AS TEXT) ELSE COALESCE(i.first_air_date, '') END",
	},
	"rating": {
		"CASE WHEN COALESCE(i.imdb_rating, 0) = 0 THEN COALESCE(i.rating, 0) ELSE i.imdb_rating END",
		"CASE WHEN COALESCE(i.imdb_rating, 0) = 0 THEN COALESCE(i.rating, 0) ELSE i.imdb_rating END",
	},
	"added":   {"i.added_at", "i.added_at"},
	"updated": {"i.updated_at", "i.updated_at"},
}

// Page returns the first n matches of f in the order asked for, and how many
// match in all, without reading the rest. The cards carry only the sort keys.
// ok is false when the sort or filter needs more than the item's own row; use
// Keys then.
func (s *Store) Page(ctx context.Context, itemType string, f Filter, by string, desc bool, n int) (
	cards []Card, total int, ok bool, err error,
) {
	key, known := pageKeys[by]
	if _, _, byResolution := resolutionRange(f.Resolution); !known || byResolution {
		return nil, 0, false, nil
	}
	table, files, sortKey, release := "movies", "movie_files x", key.movie, "i.release_date"
	link := "x.movie_id = i.id"
	if itemType == "show" {
		table, files, sortKey, release = "shows", "episodes e JOIN episode_files x ON x.episode_id = e.id", key.show,
			"i.first_air_date"
		link = "e.show_id = i.id"
	}
	w := f.conds(itemType, "i")
	dir := ""
	if desc {
		dir = " DESC"
	}
	order := "CASE i.sort_title WHEN '' THEN lower(i.title) ELSE i.sort_title END" + dir + ", i.id"
	if sortKey != "" {
		order = sortKey + dir + ", " + order
	}
	q := `SELECT i.id, i.title, i.sort_title, COALESCE(i.year, 0), COALESCE(` + release + `, ''),
			COALESCE(i.rating, 0), COALESCE(i.imdb_rating, 0), i.added_at, i.updated_at, COUNT(*) OVER ()
		FROM ` + table + ` i WHERE EXISTS (SELECT 1 FROM ` + files + ` JOIN indexed_files f ON f.id = x.file_id
			AND f.status != 'deleted'` + s.shown("f.id") + ` WHERE ` + link + `)` + w.sql() + `
		ORDER BY ` + order + ` LIMIT ?`
	// At least one row, so that the total is known.
	rows, err := s.db.QueryContext(ctx, q, append(w.args, max(n, 1))...)
	if err != nil {
		return nil, 0, false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		c := Card{Type: itemType, LibraryID: s.libID}
		if err := rows.Scan(&c.ID, &c.Title, &c.SortTitle, &c.Year, &c.ReleaseDate, &c.Rating, &c.IMDbRating,
			&c.AddedAt, &c.UpdatedAt, &total); err != nil {
			return nil, 0, false, err
		}
		cards = append(cards, c)
	}
	if len(cards) > n {
		cards = cards[:n]
	}
	return cards, total, true, rows.Err()
}

// traits lists what Related scores: the genres, year and ratings of every
// movie or show with a file.
func (s *Store) traits(ctx context.Context, itemType string) ([]Card, error) {
	table, files, link := "movies", "movie_files x", "x.movie_id = i.id"
	if itemType == "show" {
		table, files, link = "shows", "episodes e JOIN episode_files x ON x.episode_id = e.id", "e.show_id = i.id"
	}
	rows, err := s.db.QueryContext(ctx, `SELECT i.id, COALESCE(i.year, 0), COALESCE(i.rating, 0),
			COALESCE(i.imdb_rating, 0), i.genres FROM `+table+` i
		WHERE EXISTS (SELECT 1 FROM `+files+` JOIN indexed_files f ON f.id = x.file_id AND f.status != 'deleted'`+
		s.shown("f.id")+` WHERE `+link+`) ORDER BY i.id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Card
	for rows.Next() {
		var c Card
		var genres string
		if err := rows.Scan(&c.ID, &c.Year, &c.Rating, &c.IMDbRating, &genres); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(genres), &c.Genres)
		out = append(out, c)
	}
	return out, rows.Err()
}
