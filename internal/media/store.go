package media

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Jishnu-Prasad888/popcorn/internal/likeutil"
)

// FileStore is the read/write repository for files and folders in a per-library
// SQLite database. All methods operate on relative paths.
type FileStore struct {
	db        *sql.DB
	libraryID string
}

// NewFileStore wraps a per-library database pool.
func NewFileStore(db *sql.DB, libraryID string) *FileStore {
	return &FileStore{db: db, libraryID: libraryID}
}

// --- listing ---

// List returns a paginated, filtered, sorted page of files.
func (s *FileStore) List(ctx context.Context, opts ListOptions) (*Page, error) {
	opts.Defaults()

	// Build the WHERE clause.
	var conditions []string
	var args []any

	// Status filter.
	conditions = append(conditions, "status = ?")
	args = append(args, string(opts.Status))

	// Folder filter.
	if opts.FolderPath != "" && opts.FolderPath != "." {
		folderPath := filepath.ToSlash(opts.FolderPath)
		esc := likeutil.Escape(folderPath) + "/%"
		lo, hi := likeutil.PrefixRange(folderPath + "/")
		if opts.Recursive {
			conditions = append(conditions, "rel_path >= ? AND rel_path < ? AND rel_path LIKE ? "+likeutil.EscapeClause)
			args = append(args, lo, hi, esc)
		} else {
			// Direct children only.
			conditions = append(conditions, "parent_dir = ?")
			args = append(args, folderPath+"/")
		}
	} else if !opts.Recursive && (opts.FolderPath == "" || opts.FolderPath == ".") {
		// Root-level files only.
		conditions = append(conditions, "parent_dir = ''")
	}

	// Media type filter. The type is stored on the row by the indexer rather
	// than read from media_metadata, because only the photo extractor ever
	// writes to that table: filtering on it returned nothing for videos and
	// everything for photos, so the Videos page showed the photo library.
	if opts.Type != "" {
		conditions = append(conditions, "media_type = ?")
		args = append(args, string(opts.Type))
	}

	// Cursor: the rel_path of the last row of the previous page. The next
	// page starts after that row in (sort key, rel_path) order, so files that
	// share a sort key are neither skipped nor repeated, and a descending sort
	// moves down the list rather than back to its top.
	if opts.Cursor != "" {
		cmp := ">"
		if opts.Order == SortDesc {
			cmp = "<"
		}
		switch opts.Sort {
		case SortByAdded:
			// (first_seen_at, mod_time) in the sort direction, then rel_path.
			cur := func(col string) string {
				return "(SELECT " + col + " FROM indexed_files WHERE rel_path = ?)"
			}
			conditions = append(conditions, fmt.Sprintf(
				"(first_seen_at %[1]s %[2]s OR (first_seen_at = %[2]s AND "+
					"(mod_time %[1]s %[3]s OR (mod_time = %[3]s AND rel_path > ?))))",
				cmp, cur("first_seen_at"), cur("mod_time")))
			args = append(args, opts.Cursor, opts.Cursor, opts.Cursor, opts.Cursor, opts.Cursor)
		case SortBySize, SortByModTime:
			col := "size_bytes"
			if opts.Sort == SortByModTime {
				col = "mod_time"
			}
			conditions = append(conditions, fmt.Sprintf(
				"(%[1]s %[2]s (SELECT %[1]s FROM indexed_files WHERE rel_path = ?) OR "+
					"(%[1]s = (SELECT %[1]s FROM indexed_files WHERE rel_path = ?) AND rel_path > ?))",
				col, cmp))
			args = append(args, opts.Cursor, opts.Cursor, opts.Cursor)
		default: // SortByName
			conditions = append(conditions, "rel_path "+cmp+" ?")
			args = append(args, opts.Cursor)
		}
	}

	where := ""
	if len(conditions) > 0 {
		where = "WHERE " + strings.Join(conditions, " AND ")
	}

	// ORDER BY clause.
	orderCol := "rel_path"
	switch opts.Sort {
	case SortBySize:
		orderCol = "size_bytes"
	case SortByModTime:
		orderCol = "mod_time"
	case SortByAdded:
		orderCol = "first_seen_at"
	}
	dir := "ASC"
	if opts.Order == SortDesc {
		dir = "DESC"
	}

	// rel_path breaks ties; when it is already the sort key, repeating it
	// would only make SQLite add a sort the index already provides.
	order := orderCol + " " + dir
	if opts.Sort == SortByAdded {
		order += ", mod_time " + dir
	}
	if orderCol != "rel_path" {
		order += ", rel_path ASC"
	}
	query := fmt.Sprintf(`
		SELECT id, rel_path, size_bytes, mod_time, content_hash, media_type, status,
		       first_seen_at, last_seen_at
		FROM indexed_files
		%s
		ORDER BY %s
		LIMIT ?`, where, order)
	args = append(args, opts.Limit+1) // fetch one extra to detect next page

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list files: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var files []*File
	for rows.Next() {
		f, err := s.scanFile(rows)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	page := &Page{}
	if len(files) > opts.Limit {
		page.NextCursor = files[opts.Limit-1].RelPath
		files = files[:opts.Limit]
	}
	page.Files = files

	// Approximate total (without the cursor constraint).
	total, err := s.countFiles(ctx, opts)
	if err == nil {
		page.Total = total
	}
	return page, nil
}

// countCacheSize bounds the number of remembered listing totals.
const countCacheSize = 256

type countKey struct {
	db        *sql.DB
	status    FileStatus
	folder    string
	recursive bool
	mediaType MediaType
}

type countValue struct {
	revision int64
	n        int
}

var (
	countMu    sync.Mutex
	countCache = map[countKey]countValue{}
)

// countFiles returns the total for the given filter options. It is asked for
// with every page, so it is counted once and remembered until the index
// changes.
func (s *FileStore) countFiles(ctx context.Context, opts ListOptions) (int, error) {
	var revision int64
	if err := s.db.QueryRowContext(ctx, `SELECT rev FROM index_revision`).Scan(&revision); err != nil {
		return 0, err
	}
	key := countKey{s.db, opts.Status, opts.FolderPath, opts.Recursive, opts.Type}
	countMu.Lock()
	cached, ok := countCache[key]
	countMu.Unlock()
	if ok && cached.revision == revision {
		return cached.n, nil
	}

	conditions := []string{"status = ?"}
	args := []any{string(opts.Status)}
	if opts.FolderPath != "" && opts.FolderPath != "." {
		folderPath := filepath.ToSlash(opts.FolderPath)
		if opts.Recursive {
			lo, hi := likeutil.PrefixRange(folderPath + "/")
			conditions = append(conditions, "rel_path >= ? AND rel_path < ? AND rel_path LIKE ? "+likeutil.EscapeClause)
			args = append(args, lo, hi, likeutil.Escape(folderPath)+"/%")
		} else {
			conditions = append(conditions, "parent_dir = ?")
			args = append(args, folderPath+"/")
		}
	} else if !opts.Recursive {
		conditions = append(conditions, "parent_dir = ''")
	}
	// The type filter has to be applied here too, or the count promises a page
	// of photos the query will never return.
	if opts.Type != "" {
		conditions = append(conditions, "media_type = ?")
		args = append(args, string(opts.Type))
	}
	where := "WHERE " + strings.Join(conditions, " AND ")
	var n int
	err := s.db.QueryRowContext(ctx,
		fmt.Sprintf("SELECT COUNT(*) FROM indexed_files %s", where), args...).Scan(&n)
	if err != nil {
		return 0, err
	}
	countMu.Lock()
	if len(countCache) >= countCacheSize {
		clear(countCache)
	}
	countCache[key] = countValue{revision, n}
	countMu.Unlock()
	return n, nil
}

// GetByID returns a single file by its ID.
func (s *FileStore) GetByID(ctx context.Context, id string) (*File, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, rel_path, size_bytes, mod_time, content_hash, media_type, status,
		        first_seen_at, last_seen_at
		 FROM indexed_files WHERE id = ?`, id)
	f, err := s.scanFile(row)
	if err != nil {
		return nil, err
	}
	if f == nil {
		return nil, ErrNotFound
	}
	return f, nil
}

// GetByIDs returns the files with the given IDs, in no particular order;
// unknown IDs are left out.
func (s *FileStore) GetByIDs(ctx context.Context, ids []string) ([]*File, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return s.queryFiles(ctx, "WHERE id IN ("+placeholders(len(ids))+")", stringArgs(ids)...)
}

// Colors returns the placeholder colour ("#rrggbb") of each of ids that has
// one: a photo's average colour, which the grid paints while its thumbnail
// loads. Files without one (not processed yet, or no picture) are left out.
func (s *FileStore) Colors(ctx context.Context, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	// SQLite caps a statement's parameters; listings are pages of at most a
	// few hundred, but stay well under the limit regardless.
	const chunk = 500
	for start := 0; start < len(ids); start += chunk {
		part := ids[start:min(start+chunk, len(ids))]
		rows, err := s.db.QueryContext(ctx,
			`SELECT file_id, color FROM media_metadata
			  WHERE color IS NOT NULL AND color != '' AND file_id IN (`+placeholders(len(part))+`)`,
			stringArgs(part)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, color string
			if err := rows.Scan(&id, &color); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[id] = color
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func stringArgs(values []string) []any {
	args := make([]any, len(values))
	for i, v := range values {
		args[i] = v
	}
	return args
}

// GetByRelPath returns a single file by its relative path.
func (s *FileStore) GetByRelPath(ctx context.Context, relPath string) (*File, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, rel_path, size_bytes, mod_time, content_hash, media_type, status,
		        first_seen_at, last_seen_at
		 FROM indexed_files WHERE rel_path = ?`, relPath)
	f, err := s.scanFile(row)
	if err != nil {
		return nil, err
	}
	if f == nil {
		return nil, ErrNotFound
	}
	return f, nil
}

// UpsertFromPath inserts or updates the indexed_files row for a given
// relative path after an upload or file operation. The media package does not
// run the full scanner; it just keeps the index in sync with explicit ops.
func (s *FileStore) UpsertFromPath(ctx context.Context, relPath string, sizeBytes int64, modTime time.Time) error {
	now := rfc3339(time.Now().UTC())
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO indexed_files
			(id, rel_path, size_bytes, mod_time, content_hash, media_type, status,
			 first_seen_at, last_seen_at, indexed_at)
		VALUES (?, ?, ?, ?, NULL, ?, 'present', ?, ?, ?)
		ON CONFLICT(rel_path) DO UPDATE SET
			size_bytes   = excluded.size_bytes,
			mod_time     = excluded.mod_time,
			content_hash = NULL,
			media_type   = excluded.media_type,
			status       = 'present',
			last_seen_at = excluded.last_seen_at,
			indexed_at   = excluded.indexed_at`,
		newID(), relPath, sizeBytes, rfc3339(modTime), string(DetectMediaType(relPath)), now, now, now)
	return err
}

// DeleteRow removes an indexed_files row entirely (used for permanent deletes
// after the trash entry is also removed).
func (s *FileStore) DeleteRow(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM indexed_files WHERE id = ?`, id)
	return err
}

// MarkDeleted sets status='deleted' on an indexed_files row.
func (s *FileStore) MarkDeleted(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE indexed_files SET status = 'deleted', last_seen_at = ?, indexed_at = ?
		 WHERE id = ?`, rfc3339(time.Now().UTC()), rfc3339(time.Now().UTC()), id)
	return err
}

// MarkPresent sets status='present' and updates the rel_path (for restore).
func (s *FileStore) MarkPresent(ctx context.Context, id, relPath string) error {
	now := rfc3339(time.Now().UTC())
	_, err := s.db.ExecContext(ctx,
		`UPDATE indexed_files
		 SET status = 'present', rel_path = ?, media_type = ?, last_seen_at = ?, indexed_at = ?
		 WHERE id = ?`, relPath, string(DetectMediaType(relPath)), now, now, id)
	return err
}

// UpdateRelPath updates the relative path of a file (rename/move operation).
//
// media_type is re-derived because a rename can change the extension: moving
// holiday.jpg to holiday.mp4 has to change which pages the file appears on.
func (s *FileStore) UpdateRelPath(ctx context.Context, id, newRelPath string) error {
	now := rfc3339(time.Now().UTC())
	_, err := s.db.ExecContext(ctx,
		`UPDATE indexed_files SET rel_path = ?, media_type = ?, last_seen_at = ?, indexed_at = ?
		 WHERE id = ?`, newRelPath, string(DetectMediaType(newRelPath)), now, now, id)
	return err
}

// --- trash ---

// AddToTrash records a trash entry for a soft-deleted file.
func (s *FileStore) AddToTrash(ctx context.Context, entry *TrashEntry) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO trash (file_id, original_path, trash_path, deleted_at, deleted_by)
		 VALUES (?, ?, ?, ?, ?)`,
		entry.FileID, entry.OriginalPath, entry.TrashPath,
		rfc3339(entry.DeletedAt), nullStr(entry.DeletedBy))
	return err
}

// GetTrashEntry returns the trash record for a file.
func (s *FileStore) GetTrashEntry(ctx context.Context, fileID string) (*TrashEntry, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT file_id, original_path, trash_path, deleted_at, deleted_by
		 FROM trash WHERE file_id = ?`, fileID)
	var e TrashEntry
	var deletedBy sql.NullString
	var deletedAtStr string
	err := row.Scan(&e.FileID, &e.OriginalPath, &e.TrashPath, &deletedAtStr, &deletedBy)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	e.DeletedBy = deletedBy.String
	if err := parseTime(deletedAtStr, &e.DeletedAt); err != nil {
		return nil, err
	}
	return &e, nil
}

// RemoveTrashEntry deletes the trash record (used after restore or permanent delete).
func (s *FileStore) RemoveTrashEntry(ctx context.Context, fileID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM trash WHERE file_id = ?`, fileID)
	return err
}

// ListTrash returns all files currently in trash.
func (s *FileStore) ListTrash(ctx context.Context) ([]*File, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT f.id, f.rel_path, f.size_bytes, f.mod_time, f.content_hash, f.media_type, f.status,
		        f.first_seen_at, f.last_seen_at
		 FROM indexed_files f
		 JOIN trash t ON t.file_id = f.id
		 ORDER BY t.deleted_at DESC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return s.scanFiles(rows)
}

// --- folders ---

// UpsertFolder inserts or updates a folder record.
func (s *FileStore) UpsertFolder(ctx context.Context, f *Folder) error {
	now := rfc3339(time.Now().UTC())
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO folders (id, rel_path, parent_id, name, file_count, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(rel_path) DO UPDATE SET
			parent_id  = excluded.parent_id,
			name       = excluded.name,
			file_count = excluded.file_count,
			updated_at = excluded.updated_at`,
		f.ID, f.RelPath, nullStr(f.ParentID), f.Name, f.FileCount, now, now)
	return err
}

// GetFolderByPath returns a folder by its relative path.
func (s *FileStore) GetFolderByPath(ctx context.Context, relPath string) (*Folder, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, rel_path, parent_id, name, file_count, created_at, updated_at
		 FROM folders WHERE rel_path = ?`, relPath)
	return s.scanFolder(row)
}

// CountPresentUnder returns how many present files live in folderPath or any
// folder beneath it. It is computed from the index on demand because the
// folders table is not maintained by the indexer.
func (s *FileStore) CountPresentUnder(ctx context.Context, folderPath string) (int, error) {
	var n int
	prefix := filepath.ToSlash(folderPath) + "/"
	lo, hi := likeutil.PrefixRange(prefix)
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM indexed_files
		 WHERE status = ? AND rel_path >= ? AND rel_path < ? AND rel_path LIKE ? `+likeutil.EscapeClause,
		string(FileStatusPresent), lo, hi, likeutil.Escape(prefix)+"%").Scan(&n)
	return n, err
}

// FolderStats is what a folder listing shows about everything under a folder:
// how many present files it holds, their total size, and when the newest of
// them was last modified (zero when it holds none).
type FolderStats struct {
	Count     int
	SizeBytes int64
	Latest    time.Time
}

// StatsUnder returns the FolderStats of folderPath and every folder beneath
// it, in one indexed range scan. It lets a folder listing be sorted the same
// ways files are: by date, by size, and by name.
func (s *FileStore) StatsUnder(ctx context.Context, folderPath string) (FolderStats, error) {
	var (
		st     FolderStats
		latest sql.NullString
	)
	prefix := filepath.ToSlash(folderPath) + "/"
	lo, hi := likeutil.PrefixRange(prefix)
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(size_bytes), 0), MAX(mod_time) FROM indexed_files
		 WHERE status = ? AND rel_path >= ? AND rel_path < ? AND rel_path LIKE ? `+likeutil.EscapeClause,
		string(FileStatusPresent), lo, hi, likeutil.Escape(prefix)+"%").Scan(&st.Count, &st.SizeBytes, &latest)
	if err != nil {
		return st, err
	}
	if latest.Valid {
		if t, perr := time.Parse(time.RFC3339Nano, latest.String); perr == nil {
			st.Latest = t
		}
	}
	return st, nil
}

// ChildStats returns the FolderStats of every folder directly inside parent
// ("" for the root), by folder name, in one pass over parent's subtree. A
// folder that holds no present files has no entry.
func (s *FileStore) ChildStats(ctx context.Context, parent string) (map[string]FolderStats, error) {
	where, args := "status = ?", []any{string(FileStatusPresent)}
	start := 1
	if parent != "" && parent != "." {
		prefix := filepath.ToSlash(parent) + "/"
		lo, hi := likeutil.PrefixRange(prefix)
		where += " AND rel_path >= ? AND rel_path < ?"
		args = append(args, lo, hi)
		start = utf8.RuneCountInString(prefix) + 1 // substr counts characters
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT substr(rest, 1, instr(rest, '/') - 1), COUNT(*), COALESCE(SUM(size_bytes), 0), MAX(mod_time)
		FROM (SELECT substr(rel_path, ?) AS rest, size_bytes, mod_time FROM indexed_files WHERE `+where+`)
		WHERE instr(rest, '/') > 0
		GROUP BY 1`, append([]any{start}, args...)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]FolderStats{}
	for rows.Next() {
		var (
			name   string
			st     FolderStats
			latest sql.NullString
		)
		if err := rows.Scan(&name, &st.Count, &st.SizeBytes, &latest); err != nil {
			return nil, err
		}
		if latest.Valid {
			if t, perr := time.Parse(time.RFC3339Nano, latest.String); perr == nil {
				st.Latest = t
			}
		}
		out[name] = st
	}
	return out, rows.Err()
}

// CountsByType returns the number of present files per media type in a single
// indexed pass, so dashboards need one query instead of one per type.
func (s *FileStore) CountsByType(ctx context.Context) (map[MediaType]int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT media_type, COUNT(*) FROM indexed_files WHERE status = ? GROUP BY media_type`,
		string(FileStatusPresent))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[MediaType]int{}
	for rows.Next() {
		var t string
		var n int
		if err := rows.Scan(&t, &n); err != nil {
			return nil, err
		}
		out[MediaType(t)] = n
	}
	return out, rows.Err()
}

// CollectionCounts holds the size of the library's catalog.
type CollectionCounts struct {
	Movies   int `json:"movies"`
	Shows    int `json:"shows"`
	Episodes int `json:"episodes"`
}

// CountCollections returns movie, show and episode totals in one round trip.
func (s *FileStore) CountCollections(ctx context.Context) (CollectionCounts, error) {
	var c CollectionCounts
	err := s.db.QueryRowContext(ctx,
		`SELECT (SELECT COUNT(*) FROM movies), (SELECT COUNT(*) FROM shows), (SELECT COUNT(*) FROM episodes)`,
	).Scan(&c.Movies, &c.Shows, &c.Episodes)
	return c, err
}

// ListFolders returns direct children of a parent folder path.
func (s *FileStore) ListFolders(ctx context.Context, parentPath string) ([]*Folder, error) {
	var rows *sql.Rows
	var err error
	if parentPath == "" || parentPath == "." {
		rows, err = s.db.QueryContext(ctx,
			`SELECT id, rel_path, parent_id, name, file_count, created_at, updated_at
			 FROM folders WHERE parent_id IS NULL ORDER BY name COLLATE NOCASE`)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT f.id, f.rel_path, f.parent_id, f.name, f.file_count, f.created_at, f.updated_at
			 FROM folders f JOIN folders p ON f.parent_id = p.id
			 WHERE p.rel_path = ?
			 ORDER BY f.name COLLATE NOCASE`, parentPath)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return s.scanFolders(rows)
}

// --- duplicates ---

// ListDuplicates returns groups of present files that share a content hash
// (identical bytes), ordered by content hash. Cursor pagination is by the last
// seen content hash so page boundaries never split a group. The per-hash
// member lookups hit the partial index on content_hash, so each page only
// touches the groups it returns.
func (s *FileStore) ListDuplicates(ctx context.Context, opts DuplicateOptions) (*DuplicatesPage, error) {
	opts.Defaults()

	page := &DuplicatesPage{}

	// Ignored groups are kept off the page; asking for them lists only those.
	ignoreClause := `AND content_hash NOT IN (SELECT content_hash FROM duplicate_ignores)`
	if opts.Ignored {
		ignoreClause = `AND content_hash IN (SELECT content_hash FROM duplicate_ignores)`
	}

	// Total number of duplicate groups (distinct hashes with >1 present file).
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM (
			SELECT content_hash FROM indexed_files
			WHERE status = 'present' AND content_hash IS NOT NULL `+ignoreClause+`
			GROUP BY content_hash
			HAVING COUNT(*) > 1
		)`).Scan(&page.Total)
	if err != nil {
		return nil, fmt.Errorf("count duplicate groups: %w", err)
	}
	if opts.Ignored {
		page.IgnoredTotal = page.Total
	} else if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM (
			SELECT content_hash FROM indexed_files
			WHERE status = 'present' AND content_hash IN (SELECT content_hash FROM duplicate_ignores)
			GROUP BY content_hash
			HAVING COUNT(*) > 1
		)`).Scan(&page.IgnoredTotal); err != nil {
		return nil, fmt.Errorf("count ignored duplicate groups: %w", err)
	}

	// Next page of duplicate hashes. Fetch one extra to detect the next page.
	hashQuery := `
		SELECT content_hash FROM indexed_files
		WHERE status = 'present' AND content_hash IS NOT NULL
		AND content_hash > ? ` + ignoreClause + `
		GROUP BY content_hash
		HAVING COUNT(*) > 1
		ORDER BY content_hash
		LIMIT ?`
	args := []any{opts.Cursor, opts.Limit + 1}
	if opts.Cursor == "" {
		// No cursor: hashes are non-null so any value sorts above empty;
		// "content_hash > ''" is a no-op for non-null rows.
		args[0] = ""
	}

	rows, err := s.db.QueryContext(ctx, hashQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("find duplicate hashes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var hashes []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		hashes = append(hashes, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(hashes) > opts.Limit {
		page.NextCursor = hashes[opts.Limit-1]
		hashes = hashes[:opts.Limit]
	}

	for _, h := range hashes {
		members, err := s.queryFiles(ctx,
			`WHERE status = 'present' AND content_hash = ? ORDER BY rel_path`, h)
		if err != nil {
			return nil, err
		}
		if len(members) < 2 {
			continue // hash group shrank since the page query; keep pages consistent
		}
		page.Groups = append(page.Groups, &DuplicateGroup{
			ContentHash: h,
			SizeBytes:   members[0].SizeBytes,
			Files:       members,
		})
	}

	return page, nil
}

// IgnoreDuplicate keeps the group of files sharing contentHash off the
// duplicates page from now on. Ignoring a group twice is not an error.
func (s *FileStore) IgnoreDuplicate(ctx context.Context, contentHash string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO duplicate_ignores (content_hash, created_at) VALUES (?, ?)`,
		contentHash, rfc3339(time.Now().UTC()))
	return err
}

// UnignoreDuplicate puts an ignored group back on the duplicates page.
func (s *FileStore) UnignoreDuplicate(ctx context.Context, contentHash string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM duplicate_ignores WHERE content_hash = ?`, contentHash)
	return err
}

// queryFiles runs a file-select query whose WHERE clause is appended to the
// canonical column list, returning scanned files.
func (s *FileStore) queryFiles(ctx context.Context, whereTail string, args ...any) ([]*File, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, rel_path, size_bytes, mod_time, content_hash, media_type, status,
		        first_seen_at, last_seen_at
		 FROM indexed_files `+whereTail, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return s.scanFiles(rows)
}

// --- row scanners ---

type rowScanner interface {
	Scan(dest ...any) error
}

func (s *FileStore) scanFile(row rowScanner) (*File, error) {
	var (
		f         File
		modStr    string
		firstStr  string
		lastStr   string
		hash      sql.NullString
		mediaType string
		status    string
	)
	err := row.Scan(&f.ID, &f.RelPath, &f.SizeBytes, &modStr, &hash, &mediaType, &status, &firstStr, &lastStr)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scan file: %w", err)
	}
	f.LibraryID = s.libraryID
	f.ContentHash = hash.String
	f.Status = FileStatus(status)
	f.Name = filepath.Base(f.RelPath)
	f.FolderPath = filepath.ToSlash(filepath.Dir(f.RelPath))
	if f.FolderPath == "." {
		f.FolderPath = ""
	}
	f.MediaType = MediaType(mediaType)
	f.MIMEType = DetectMIME(f.RelPath)
	if err := parseTime(modStr, &f.ModTime); err != nil {
		return nil, err
	}
	if err := parseTime(firstStr, &f.FirstSeenAt); err != nil {
		return nil, err
	}
	if err := parseTime(lastStr, &f.LastSeenAt); err != nil {
		return nil, err
	}
	return &f, nil
}

func (s *FileStore) scanFiles(rows *sql.Rows) ([]*File, error) {
	var out []*File
	for rows.Next() {
		f, err := s.scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *FileStore) scanFolder(row rowScanner) (*Folder, error) {
	var (
		f          Folder
		parentID   sql.NullString
		createdStr string
		updatedStr string
	)
	err := row.Scan(&f.ID, &f.RelPath, &parentID, &f.Name, &f.FileCount, &createdStr, &updatedStr)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scan folder: %w", err)
	}
	f.LibraryID = s.libraryID
	f.ParentID = parentID.String
	if err := parseTime(createdStr, &f.CreatedAt); err != nil {
		return nil, err
	}
	if err := parseTime(updatedStr, &f.UpdatedAt); err != nil {
		return nil, err
	}
	return &f, nil
}

func (s *FileStore) scanFolders(rows *sql.Rows) ([]*Folder, error) {
	var out []*Folder
	for rows.Next() {
		f, err := s.scanFolder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// --- helpers ---

// timeFormat is RFC 3339 with a fixed number of decimals, so that the stored
// strings sort in time order.
const timeFormat = "2006-01-02T15:04:05.000000000Z07:00"

func rfc3339(t time.Time) string { return t.UTC().Format(timeFormat) }

func parseTime(s string, out *time.Time) error {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return fmt.Errorf("parse time %q: %w", s, err)
	}
	*out = t
	return nil
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
