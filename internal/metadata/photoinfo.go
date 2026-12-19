package metadata

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Jishnu-Prasad888/popcorn/internal/media"
)

// photoInfoBatch is how many photos one job reads, so scans and other work are
// not kept waiting.
const photoInfoBatch = 100

// pendingPhotos selects present photos whose details were never read, or were
// read before the file last changed.
const pendingPhotos = `
	FROM indexed_files f LEFT JOIN media_metadata m ON m.file_id = f.id
	WHERE f.status = 'present' AND f.media_type = 'photo'
	  AND (m.file_id IS NULL OR m.updated_at < f.indexed_at)`

// PendingPhotoInfo reports whether any photo's details are still to be read.
func PendingPhotoInfo(ctx context.Context, db *sql.DB) (bool, error) {
	var pending bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 `+pendingPhotos+`)`).Scan(&pending)
	return pending, err
}

// ExtractPhotoInfo reads dimensions and EXIF (date taken, camera, position)
// for one batch of photos under root into media_metadata, and reports whether
// more remain. It reads headers only and makes no thumbnails. A photo that
// cannot be read gets an empty row, so it is not tried again until it changes.
func ExtractPhotoInfo(ctx context.Context, db *sql.DB, root string) (more bool, err error) {
	rows, err := db.QueryContext(ctx, `SELECT f.id, f.rel_path `+pendingPhotos+` LIMIT ?`, photoInfoBatch)
	if err != nil {
		return false, fmt.Errorf("list photos: %w", err)
	}
	type photo struct{ id, rel string }
	var photos []photo
	for rows.Next() {
		var p photo
		if err := rows.Scan(&p.id, &p.rel); err != nil {
			_ = rows.Close()
			return false, err
		}
		photos = append(photos, p)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, p := range photos {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		info := photoInfo(filepath.Join(root, filepath.FromSlash(p.rel)))
		if err := storePhotoInfo(ctx, db, p.id, info); err != nil {
			return false, fmt.Errorf("store photo details: %w", err)
		}
	}
	return len(photos) == photoInfoBatch, nil
}

// photoInfo is ExtractFromFile that never fails: a damaged file must neither
// stop the batch nor, by making the EXIF parser panic, the server.
func photoInfo(path string) (info *MediaInfo) {
	defer func() {
		if recover() != nil || info == nil {
			info = &MediaInfo{}
		}
	}()
	// Stat first: opening something that is not a regular file can block.
	if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
		return nil
	}
	info, _ = ExtractFromFile(path)
	return info
}

// storePhotoInfo writes the details, leaving any thumbnail state alone.
func storePhotoInfo(ctx context.Context, db *sql.DB, fileID string, info *MediaInfo) error {
	// Fixed width: updated_at is compared with indexed_files.indexed_at.
	const stamp = "2006-01-02T15:04:05.000000000Z07:00"
	var takenAt, lat, lon any
	if !info.TakenAt.IsZero() {
		takenAt = info.TakenAt.UTC().Format(stamp)
	}
	if info.HasGPS {
		lat, lon = info.Latitude, info.Longitude
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO media_metadata
			(file_id, media_type, width, height, taken_at, camera_make, camera_model,
			 latitude, longitude, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(file_id) DO UPDATE SET
			width = excluded.width, height = excluded.height, taken_at = excluded.taken_at,
			camera_make = excluded.camera_make, camera_model = excluded.camera_model,
			latitude = excluded.latitude, longitude = excluded.longitude,
			updated_at = excluded.updated_at`,
		fileID, string(media.MediaTypePhoto), nullInt(info.Width), nullInt(info.Height), takenAt,
		nullStr(info.CameraMake), nullStr(info.CameraModel), lat, lon,
		time.Now().UTC().Format(stamp))
	return err
}
