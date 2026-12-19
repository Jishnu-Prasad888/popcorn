package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// popcornDirName is the metadata directory name that must never be indexed.
const popcornDirName = ".popcorn"

// Scanner walks a library root and reconciles the filesystem against the
// persisted index. It implements staged identity detection to avoid
// computing SHA-256 content hashes unless a file's size or modification time
// indicates it may have changed.
type Scanner struct {
	store  *StateStore
	logger *slog.Logger
	buf    []byte // hashing buffer, reused across files

	// progress, when set, is filled in as the scan goes: a counting walk
	// first, then each file as it is dealt with.
	progress *ScanProgress
	// rescan says this is a routine rescan: progress takes its expected
	// totals from the index instead of walking the tree once to count.
	rescan bool
	// watch, when set, is told the ignore rules and every directory walked,
	// so it can watch them for changes.
	watch dirWatcher
}

// dirWatcher is what a scan tells the filesystem watcher.
type dirWatcher interface {
	setIgnore(*ignorer)
	add(dir string)
}

// NewScanner constructs a Scanner backed by the given per-library StateStore.
func NewScanner(store *StateStore, logger *slog.Logger) *Scanner {
	return &Scanner{store: store, logger: logger}
}

// Scan performs a full recursive scan of root and reconciles it against the
// persisted index. The context is checked for cancellation; a cancelled scan
// returns a partial result with any changes made up to that point, and marks
// nothing missing.
//
// A file is only marked missing when the scan could tell it is gone: an
// unreadable root (or one whose .popcorn vanished) fails the scan, anything
// under a directory that could not be read is left as it was, and a walk that
// finds no file at all in a library that held several is taken for an empty
// mount point.
func (sc *Scanner) Scan(ctx context.Context, libraryID, root string) (*Result, error) {
	now := time.Now().UTC()
	result := &Result{
		LibraryID: libraryID,
		StartedAt: now,
	}

	if _, err := os.ReadDir(root); err != nil {
		return nil, fmt.Errorf("read library root %s: %w", root, err)
	}
	marker := filepath.Join(root, popcornDirName)
	_, markerErr := os.Stat(marker)
	hadMarker := markerErr == nil

	// Load all currently-indexed files into a map keyed by relative path so
	// we can detect moves and missing entries in O(1) per file.
	existingByPath, err := sc.loadExisting(ctx)
	if err != nil {
		return nil, fmt.Errorf("load existing index: %w", err)
	}

	// Build a secondary hash → []*IndexedFile index for move detection.
	// Only entries that have a content hash are useful here.
	existingByHash := make(map[string][]*IndexedFile)
	for _, f := range existingByPath {
		if f.ContentHash != "" {
			existingByHash[f.ContentHash] = append(existingByHash[f.ContentHash], f)
		}
	}

	// seenIDs tracks which existing records were observed in this scan so we
	// can mark unvisited records as missing afterwards.
	seenIDs := make(map[string]struct{})

	// Paths the library's ignore rules leave out are never visited, so files
	// indexed before a rule was added are marked missing below.
	rules, err := LoadIgnoreRules(ctx, sc.store.db)
	if err != nil {
		return nil, fmt.Errorf("load ignore rules: %w", err)
	}
	ignore := newIgnorer(rules)
	if sc.watch != nil {
		sc.watch.setIgnore(ignore)
	}

	// unreadable holds the paths the walk could not look at; what the index
	// has at or under them is left alone.
	unreadable := map[string]bool{}
	visited, ignored := 0, 0

	if sc.progress != nil && sc.rescan && len(existingByPath) > 0 {
		sc.progress.seed(existingByPath)
	} else if sc.progress != nil {
		if err := sc.progress.count(ctx, root, ignore); err != nil && isContextErr(err) {
			return result, nil
		}
	}

	// Writes are batched; see WriteBatch. A cancelled scan still keeps what
	// it found, as it did when every file was committed on its own.
	batch := sc.store.NewBatch()
	flush := func() {
		for _, err := range batch.Flush(context.WithoutCancel(ctx)) {
			sc.logger.Warn("index write error", "error", err)
			result.Errors++
		}
	}

	walkErr := filepath.WalkDir(root, func(absPath string, d os.DirEntry, walkInErr error) error {
		if err := ctx.Err(); err != nil {
			return err // propagate cancellation
		}
		relPath, err := filepath.Rel(root, absPath)
		if err != nil {
			sc.logger.Warn("relative path error", "abs", absPath, "error", err)
			result.Errors++
			return nil
		}
		// Normalise to forward slashes for portability.
		relPath = filepath.ToSlash(relPath)

		if walkInErr != nil {
			if relPath == "." {
				return walkInErr
			}
			sc.logger.Warn("walk error", "path", absPath, "error", walkInErr)
			result.Errors++
			unreadable[relPath] = true
			return nil // continue walking; don't abort on inaccessible files
		}

		// Skip the metadata directory entirely.
		if d.IsDir() && d.Name() == popcornDirName {
			return filepath.SkipDir
		}

		if d.IsDir() {
			if relPath != "." && ignore.skip(relPath, true) {
				ignored++
				return filepath.SkipDir
			}
			// Watched before it is listed, so nothing added meanwhile is missed.
			if sc.watch != nil {
				sc.watch.add(absPath)
			}
			if relPath != "." && sc.progress != nil {
				sc.progress.enter(relPath)
			}
			return nil // descend into ordinary directories
		}
		if ignore.skip(relPath, false) {
			ignored++
			return nil
		}
		visited++

		if sc.progress != nil {
			// Counted however it turns out, so a folder of unreadable files
			// still reaches 100%.
			defer sc.progress.fileDone(relPath)
		}

		info, err := d.Info()
		if err != nil {
			sc.logger.Warn("stat error", "path", absPath, "error", err)
			result.Errors++
			if !errors.Is(err, fs.ErrNotExist) {
				unreadable[relPath] = true
			}
			return nil
		}

		change, err := sc.reconcileFile(batch, relPath, absPath, info, now,
			existingByPath, existingByHash, seenIDs, unreadable)
		if err != nil {
			sc.logger.Warn("reconcile error", "path", relPath, "error", err)
			result.Errors++
			if !errors.Is(err, fs.ErrNotExist) {
				unreadable[relPath] = true
			}
			return nil
		}
		result.TotalFiles++
		// Unchanged files are only counted: on a rescan they are nearly every
		// file, and nothing downstream acts on them.
		if change.Kind != ChangeUnchanged {
			result.Changes = append(result.Changes, change)
		}
		switch change.Kind {
		case ChangeNew:
			result.NewFiles++
		case ChangeModified:
			result.Modified++
		case ChangeMoved:
			result.Moved++
		case ChangeUnchanged:
			result.Unchanged++
		}
		if batch.Due() {
			flush()
		}
		return nil
	})
	flush()

	if walkErr != nil && !isContextErr(walkErr) {
		return result, fmt.Errorf("walk %s: %w", root, walkErr)
	}

	if walkErr == nil {
		if hadMarker {
			if _, err := os.Stat(marker); err != nil {
				return result, fmt.Errorf("library root %s went away during the scan: %w", root, err)
			}
		}
		var gone []*IndexedFile
		present := 0
		for _, f := range existingByPath {
			if f.Status != StatusPresent {
				continue
			}
			present++
			if _, seen := seenIDs[f.ID]; !seen && !under(unreadable, f.RelPath) {
				gone = append(gone, f)
			}
		}
		if visited == 0 && ignored == 0 && present > 1 && len(gone) > 0 {
			sc.logger.Warn("no files found in a library that had some; nothing marked missing (is the drive mounted?)",
				"library_id", libraryID, "root", root, "indexed", present)
			result.Errors++
		} else {
			if err := sc.store.markMissing(ctx, gone, now); err != nil && !isContextErr(err) {
				return result, fmt.Errorf("mark missing: %w", err)
			}
			result.Missing = len(gone)
		}
	}

	result.FinishedAt = time.Now().UTC()
	sc.logger.Info("scan complete",
		"library_id", libraryID,
		"total", result.TotalFiles,
		"new", result.NewFiles,
		"modified", result.Modified,
		"moved", result.Moved,
		"missing", result.Missing,
		"errors", result.Errors,
		"duration", result.FinishedAt.Sub(result.StartedAt),
	)
	return result, nil
}

// reconcileFile determines what happened to one file and persists the update.
func (sc *Scanner) reconcileFile(
	batch *WriteBatch,
	relPath, absPath string,
	info os.FileInfo,
	now time.Time,
	existingByPath map[string]*IndexedFile,
	existingByHash map[string][]*IndexedFile,
	seenIDs map[string]struct{},
	unreadable map[string]bool,
) (FileChange, error) {
	existing, known := existingByPath[relPath]

	// Stage 1: unchanged — same path, size, and mtime.
	if known && existing.SizeBytes == info.Size() && existing.ModTime.Equal(info.ModTime().UTC()) {
		// A file Popcorn wrote itself (an upload, a copy) was indexed without a
		// hash. Hash it once now: without one, moving it in a file manager
		// would look like a new file, which "Recently added" would show.
		changed := existing.Status != StatusPresent
		if existing.ContentHash == "" {
			changed = true
			if sc.buf == nil {
				sc.buf = make([]byte, hashBufSize)
			}
			hash, err := hashFile(absPath, sc.buf)
			if err != nil {
				return FileChange{}, fmt.Errorf("hash %s: %w", absPath, err)
			}
			existing.ContentHash = hash
			existingByHash[hash] = append(existingByHash[hash], existing)
		}
		seenIDs[existing.ID] = struct{}{}
		// Only a row that says something new is written: rewriting every
		// unchanged file on each scan wears the disk for nothing.
		if changed {
			existing.LastSeenAt = now
			existing.Status = StatusPresent
			batch.Upsert(existing)
		}
		return FileChange{Kind: ChangeUnchanged, File: existing}, nil
	}

	// Stage 2: size or mtime changed — compute the content hash to distinguish
	// a genuine modification from a metadata-only change (e.g. touch).
	if sc.buf == nil {
		sc.buf = make([]byte, hashBufSize)
	}
	hash, err := hashFile(absPath, sc.buf)
	if err != nil {
		return FileChange{}, fmt.Errorf("hash %s: %w", absPath, err)
	}

	if known {
		// Same path but different content: modified file.
		existing.SizeBytes = info.Size()
		existing.ModTime = info.ModTime().UTC()
		existing.ContentHash = hash
		existing.Status = StatusPresent
		existing.LastSeenAt = now
		existing.IndexedAt = now
		seenIDs[existing.ID] = struct{}{}
		batch.Upsert(existing)
		return FileChange{Kind: ChangeModified, File: existing}, nil
	}

	// Stage 3 & 4: new path — check if any existing entry with the same hash
	// has not been seen in this scan yet (move detection). We accept both
	// "missing" (previously undetected move) and "present" entries that are not
	// yet in seenIDs, which handles files moved within the same scan pass.
	if candidates, ok := existingByHash[hash]; ok {
		for _, candidate := range candidates {
			_, alreadySeen := seenIDs[candidate.ID]
			if alreadySeen {
				continue // this file was already accounted for at its own path
			}
			if under(unreadable, candidate.RelPath) {
				continue // it may well still be where it was
			}
			if candidate.Status == StatusPresent || candidate.Status == StatusMissing {
				// This looks like a move: same content, old entry not yet seen.
				oldPath := candidate.RelPath
				batch.UpdatePath(candidate.ID, relPath, now)
				candidate.RelPath = relPath
				candidate.SizeBytes = info.Size()
				candidate.ModTime = info.ModTime().UTC()
				candidate.ContentHash = hash
				candidate.Status = StatusPresent
				candidate.LastSeenAt = now
				candidate.IndexedAt = now
				seenIDs[candidate.ID] = struct{}{}
				// Remove the old path from the map so MarkMissing won't re-mark it.
				delete(existingByPath, oldPath)
				existingByPath[relPath] = candidate
				return FileChange{Kind: ChangeMoved, File: candidate, OldPath: oldPath}, nil
			}
		}
	}

	// Stage 5: genuinely new file.
	f := &IndexedFile{
		ID:          newID(),
		RelPath:     relPath,
		SizeBytes:   info.Size(),
		ModTime:     info.ModTime().UTC(),
		ContentHash: hash,
		Status:      StatusPresent,
		FirstSeenAt: now,
		LastSeenAt:  now,
		IndexedAt:   now,
	}
	seenIDs[f.ID] = struct{}{}
	batch.Upsert(f)
	existingByPath[relPath] = f
	existingByHash[hash] = append(existingByHash[hash], f)
	return FileChange{Kind: ChangeNew, File: f}, nil
}

// under reports whether rel, or a folder it is in, is one of paths.
func under(paths map[string]bool, rel string) bool {
	for p := rel; len(paths) > 0 && p != "." && p != "/"; p = path.Dir(p) {
		if paths[p] {
			return true
		}
	}
	return false
}

// loadExisting fetches all present/missing files into a path-keyed map.
func (sc *Scanner) loadExisting(ctx context.Context) (map[string]*IndexedFile, error) {
	files, err := sc.store.AllPresent(ctx)
	if err != nil {
		return nil, err
	}
	m := make(map[string]*IndexedFile, len(files))
	for _, f := range files {
		m[f.RelPath] = f
	}
	return m, nil
}

// hashBufSize is the read size for hashing. Larger reads mean fewer system
// calls on big videos; the buffer is allocated once per scan.
const hashBufSize = 256 * 1024

// sampleThreshold is the size above which a file is fingerprinted from
// samples instead of read whole. Movies are tens of gigabytes; reading every
// byte on each new file or move would make a scan take hours.
const sampleThreshold = 64 << 20

// sampleSize is the length of each of the three sampled regions.
const sampleSize = 4 << 20

// hashFile computes a SHA-256 content fingerprint without loading the file
// into memory, reading through buf. Files up to sampleThreshold are hashed
// whole; larger ones hash their size and three 4 MiB samples (start, middle,
// end), which identifies a moved video reliably at a fraction of the cost.
func hashFile(path string, buf []byte) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open for hashing: %w", err)
	}
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat for hashing: %w", err)
	}
	h := sha256.New()
	size := st.Size()
	if size <= sampleThreshold {
		if _, err := io.CopyBuffer(h, f, buf); err != nil {
			return "", fmt.Errorf("hash read: %w", err)
		}
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	_, _ = fmt.Fprintf(h, "popcorn-sampled-v1:%d:", size)
	for _, off := range []int64{0, size/2 - sampleSize/2, size - sampleSize} {
		if _, err := io.CopyBuffer(h, io.NewSectionReader(f, off, sampleSize), buf); err != nil {
			return "", fmt.Errorf("hash read: %w", err)
		}
	}
	return "s1:" + hex.EncodeToString(h.Sum(nil)), nil
}

// isContextErr returns true when the error is a context cancellation or
// deadline. Used to distinguish expected scan termination from real errors.
func isContextErr(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "context canceled") ||
		strings.Contains(s, "context deadline exceeded")
}
