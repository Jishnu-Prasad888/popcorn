package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"syscall"
	"time"

	"github.com/Jishnu-Prasad888/popcorn/internal/auth"
	"github.com/Jishnu-Prasad888/popcorn/internal/authz"
	"github.com/Jishnu-Prasad888/popcorn/internal/diskspace"
	"github.com/Jishnu-Prasad888/popcorn/internal/jobs"
	"github.com/Jishnu-Prasad888/popcorn/internal/library"
	"github.com/Jishnu-Prasad888/popcorn/internal/librarydb"
	"github.com/Jishnu-Prasad888/popcorn/internal/media"
	"github.com/Jishnu-Prasad888/popcorn/internal/mediajobs"
	"github.com/Jishnu-Prasad888/popcorn/internal/sanitize"
)

// codeInsufficientStorage goes with a 507: the disk is too full for the write.
const codeInsufficientStorage = "INSUFFICIENT_STORAGE"

// cleanPath canonicalizes a caller-supplied library path. It must run before
// the path is turned into a permission key: the filesystem treats "a//b/c" as
// "a/b/c", so a key built from the raw text would miss a deny on "a/b".
func (s *Server) cleanPath(w http.ResponseWriter, r *http.Request, raw string) (string, bool) {
	clean, err := sanitize.RelPath(raw)
	if err != nil {
		writeError(w, s.logger, requestIDOrEmpty(r), http.StatusBadRequest,
			CodeBadRequest, "Invalid file path.")
		return "", false
	}
	return clean, true
}

// openMediaService opens the per-library DB and returns a media.Service and
// a cleanup func. Returns an HTTP error response when the library is offline
// or the DB cannot be opened.
func (s *Server) openMediaService(
	w http.ResponseWriter, r *http.Request, lib *library.Library,
) (*media.Service, func(), bool) {
	if lib.Status == library.StatusOffline {
		writeError(w, s.logger, requestIDOrEmpty(r), http.StatusConflict,
			CodeConflict, "Library is offline.")
		return nil, nil, false
	}

	popcornDir := lib.Root + "/.popcorn"
	db, release, err := librarydb.Acquire(popcornDir)
	if err != nil {
		s.logger.Error("open library db", "library_id", lib.ID, "error", err)
		writeError(w, s.logger, requestIDOrEmpty(r), http.StatusInternalServerError,
			CodeInternal, "Failed to open library database.")
		return nil, nil, false
	}
	store := media.NewFileStore(db, lib.ID)
	svc := media.NewService(store, lib.Root, media.WithMaxUploadBytes(s.maxUploadBytes))
	cleanup := release
	return svc, cleanup, true
}

// handleListFiles — GET /api/v1/libraries/{id}/files
func (s *Server) handleListFiles(w http.ResponseWriter, r *http.Request, u *auth.User) {
	lib, err := s.libraries.Get(actorCtx(r, u).Context(), r.PathValue("id"))
	if err != nil {
		s.writeLibraryError(w, r, err)
		return
	}
	svc, cleanup, ok := s.openMediaService(w, r, lib)
	if !ok {
		return
	}
	defer cleanup()

	opts := parseListOptions(r)
	folder, ok := canonicalFolder(opts.FolderPath)
	if !ok {
		writeError(w, s.logger, requestIDOrEmpty(r), http.StatusBadRequest,
			CodeBadRequest, "Invalid folder path.")
		return
	}
	opts.FolderPath = folder
	if !s.requireCap(w, r, u, folderKeyFromParent(lib.ID, opts.FolderPath), authz.CapRead) {
		return
	}
	page, err := svc.Store().List(r.Context(), opts)
	if err != nil {
		s.logger.Error("list files", "error", err)
		writeError(w, s.logger, requestIDOrEmpty(r), http.StatusInternalServerError,
			CodeInternal, "Failed to list files.")
		return
	}
	writeJSON(w, s.logger, http.StatusOK, map[string]any{
		"files":       s.withColors(r, lib, toFileResponses(page.Files)),
		"next_cursor": page.NextCursor,
		"total":       page.Total,
	})
}

// handleIgnoreDuplicate — PUT /api/v1/libraries/{id}/duplicates/ignored/{hash}
//
// Keeps a group of byte-identical files off the duplicates page: the user has
// looked at it and wants every copy kept. DELETE on the same path un-ignores it.
func (s *Server) handleIgnoreDuplicate(w http.ResponseWriter, r *http.Request, u *auth.User) {
	s.setDuplicateIgnored(w, r, u, true)
}

// handleUnignoreDuplicate — DELETE /api/v1/libraries/{id}/duplicates/ignored/{hash}
func (s *Server) handleUnignoreDuplicate(w http.ResponseWriter, r *http.Request, u *auth.User) {
	s.setDuplicateIgnored(w, r, u, false)
}

func (s *Server) setDuplicateIgnored(w http.ResponseWriter, r *http.Request, u *auth.User, ignore bool) {
	lib, err := s.libraries.Get(actorCtx(r, u).Context(), r.PathValue("id"))
	if err != nil {
		s.writeLibraryError(w, r, err)
		return
	}
	hash := r.PathValue("hash")
	if hash == "" || len(hash) > 128 {
		writeError(w, s.logger, requestIDOrEmpty(r), http.StatusBadRequest,
			CodeBadRequest, "Invalid content hash.")
		return
	}
	// The list is library-wide, so changing it is a library-level edit.
	if !s.requireCap(w, r, u, authz.LibraryKey(lib.ID), authz.CapEdit) {
		return
	}
	svc, cleanup, ok := s.openMediaService(w, r, lib)
	if !ok {
		return
	}
	defer cleanup()
	if ignore {
		err = svc.Store().IgnoreDuplicate(r.Context(), hash)
	} else {
		err = svc.Store().UnignoreDuplicate(r.Context(), hash)
	}
	if err != nil {
		s.logger.Error("update duplicate ignore", "library_id", lib.ID, "error", err)
		writeError(w, s.logger, requestIDOrEmpty(r), http.StatusInternalServerError,
			CodeInternal, "Failed to update the duplicate group.")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleFileCounts — GET /api/v1/libraries/{id}/files/counts
func (s *Server) handleFileCounts(w http.ResponseWriter, r *http.Request, u *auth.User) {
	lib, err := s.libraries.Get(actorCtx(r, u).Context(), r.PathValue("id"))
	if err != nil {
		s.writeLibraryError(w, r, err)
		return
	}
	svc, cleanup, ok := s.openMediaService(w, r, lib)
	if !ok {
		return
	}
	defer cleanup()
	if !s.requireCap(w, r, u, authz.LibraryKey(lib.ID), authz.CapRead) {
		return
	}
	counts, err := svc.Store().CountsByType(r.Context())
	if err != nil {
		s.logger.Error("count files", "error", err)
		writeError(w, s.logger, requestIDOrEmpty(r), http.StatusInternalServerError,
			CodeInternal, "Failed to count files.")
		return
	}
	coll, err := svc.Store().CountCollections(r.Context())
	if err != nil {
		s.logger.Error("count collections", "error", err)
		writeError(w, s.logger, requestIDOrEmpty(r), http.StatusInternalServerError,
			CodeInternal, "Failed to count files.")
		return
	}
	writeJSON(w, s.logger, http.StatusOK, map[string]any{
		"counts":   counts,
		"movies":   coll.Movies,
		"shows":    coll.Shows,
		"episodes": coll.Episodes,
	})
}

// handleListDuplicates — GET /api/v1/libraries/{id}/files/duplicates
func (s *Server) handleListDuplicates(w http.ResponseWriter, r *http.Request, u *auth.User) {
	lib, err := s.libraries.Get(actorCtx(r, u).Context(), r.PathValue("id"))
	if err != nil {
		s.writeLibraryError(w, r, err)
		return
	}
	svc, cleanup, ok := s.openMediaService(w, r, lib)
	if !ok {
		return
	}
	defer cleanup()

	// Duplicate detection is a library-wide read, so it requires read access
	// to the library scope rather than to any single folder.
	if !s.requireCap(w, r, u, authz.LibraryKey(lib.ID), authz.CapRead) {
		return
	}

	opts := media.DuplicateOptions{
		Cursor:  r.URL.Query().Get("cursor"),
		Ignored: r.URL.Query().Get("ignored") == "true",
	}
	if lim := r.URL.Query().Get("limit"); lim != "" {
		if n, err := strconv.Atoi(lim); err == nil {
			opts.Limit = n
		}
	}
	opts.Defaults()

	page, err := svc.Store().ListDuplicates(r.Context(), opts)
	if err != nil {
		s.logger.Error("list duplicates", "library_id", lib.ID, "error", err)
		writeError(w, s.logger, requestIDOrEmpty(r), http.StatusInternalServerError,
			CodeInternal, "Failed to list duplicate files.")
		return
	}

	groups := make([]duplicateGroupResponse, 0, len(page.Groups))
	for _, g := range page.Groups {
		groups = append(groups, duplicateGroupResponse{
			ContentHash: g.ContentHash,
			SizeBytes:   g.SizeBytes,
			Files:       toFileResponses(g.Files),
		})
	}
	writeJSON(w, s.logger, http.StatusOK, map[string]any{
		"groups":        groups,
		"next_cursor":   page.NextCursor,
		"total":         page.Total,
		"ignored_total": page.IgnoredTotal,
	})
}

// handleGetFile — GET /api/v1/libraries/{id}/files/{fileID}
func (s *Server) handleGetFile(w http.ResponseWriter, r *http.Request, u *auth.User) {
	lib, err := s.libraries.Get(actorCtx(r, u).Context(), r.PathValue("id"))
	if err != nil {
		s.writeLibraryError(w, r, err)
		return
	}
	svc, cleanup, ok := s.openMediaService(w, r, lib)
	if !ok {
		return
	}
	defer cleanup()

	f, err := svc.Store().GetByID(r.Context(), r.PathValue("fileID"))
	if err != nil {
		s.writeMediaError(w, r, err)
		return
	}
	if !s.requireCap(w, r, u, authz.FileKey(lib.ID, f.RelPath), authz.CapRead) {
		return
	}
	writeJSON(w, s.logger, http.StatusOK, map[string]any{"file": toFileResponse(f)})
}

// handleDownloadFile — GET /api/v1/libraries/{id}/files/{fileID}/download
// Streams the file with Range support for video seeking.
func (s *Server) handleDownloadFile(w http.ResponseWriter, r *http.Request, u *auth.User) {
	lib, err := s.libraries.Get(actorCtx(r, u).Context(), r.PathValue("id"))
	if err != nil {
		s.writeLibraryError(w, r, err)
		return
	}
	svc, cleanup, ok := s.openMediaService(w, r, lib)
	if !ok {
		return
	}
	defer cleanup()

	f, err := svc.Store().GetByRelPath(r.Context(), r.URL.Query().Get("path"))
	if err != nil {
		// Fall back to file ID lookup.
		f, err = svc.Store().GetByID(r.Context(), r.PathValue("fileID"))
		if err != nil {
			s.writeMediaError(w, r, err)
			return
		}
	}
	if !s.requireCap(w, r, u, authz.FileKey(lib.ID, f.RelPath), authz.CapDownload) {
		return
	}

	fh, _, err := svc.OpenFile(r.Context(), f.RelPath)
	if err != nil {
		s.writeMediaError(w, r, err)
		return
	}
	defer func() { _ = fh.Close() }()

	liftDeadlines(w)
	w.Header().Set("Content-Type", f.MIMEType)
	w.Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename=%q`, f.Name))
	w.Header().Set("Accept-Ranges", "bytes")
	http.ServeContent(w, r, f.Name, f.ModTime, fh)
}

// handleUploadFile — POST /api/v1/libraries/{id}/files/upload
//
// The body is multipart: a "path" field (the destination relative to the
// library root, which may name folders that do not exist yet) followed by a
// "file" part. The order matters: the destination is authorized before any
// file bytes are accepted, and the file then streams straight into the library
// with no intermediate copy.
func (s *Server) handleUploadFile(w http.ResponseWriter, r *http.Request, u *auth.User) {
	lib, err := s.libraries.Get(actorCtx(r, u).Context(), r.PathValue("id"))
	if err != nil {
		s.writeLibraryError(w, r, err)
		return
	}
	limit := s.maxUploadBytes
	if limit <= 0 {
		limit = media.DefaultMaxUploadBytes
	}
	// The size cap below bounds the request instead of the clock. A small
	// margin absorbs multipart part headers and form fields; media.WriteUpload
	// enforces the exact limit on the file bytes.
	liftDeadlines(w)
	r.Body = http.MaxBytesReader(w, r.Body, limit+(1<<20))

	reqID := requestIDOrEmpty(r)
	badForm := func(err error) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, s.logger, reqID, http.StatusRequestEntityTooLarge,
				CodePayloadTooLarge, "Upload exceeds the maximum allowed size.")
			return
		}
		writeError(w, s.logger, reqID, http.StatusBadRequest, CodeBadRequest, "Invalid multipart form.")
	}
	mr, err := r.MultipartReader()
	if err != nil {
		badForm(err)
		return
	}

	var (
		destPath string
		havePath bool
		created  *media.File
	)

	// commit authorizes the destination and writes src into the library.
	commit := func(src io.Reader, fileName string) bool {
		if destPath == "" {
			destPath = fileName
		}
		if destPath == "" {
			writeError(w, s.logger, reqID, http.StatusBadRequest, CodeBadRequest, "Missing upload path.")
			return false
		}
		dest, ok := s.cleanPath(w, r, destPath)
		if !ok {
			return false
		}
		if !s.requireCap(w, r, u, parentFolderKey(lib.ID, dest), authz.CapCreate) {
			return false
		}
		svc, cleanup, ok := s.openMediaService(w, r, lib)
		if !ok {
			return false
		}
		defer cleanup()
		f, err := svc.WriteUpload(r.Context(), dest, src)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				badForm(err)
			} else {
				s.writeMediaError(w, r, err)
			}
			return false
		}
		created = f
		return true
	}

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			badForm(err)
			return
		}
		switch part.FormName() {
		case "path":
			b, err := io.ReadAll(io.LimitReader(part, 4096))
			if err != nil {
				badForm(err)
				return
			}
			destPath, havePath = string(b), true
		case "file":
			if created != nil {
				writeError(w, s.logger, reqID, http.StatusBadRequest, CodeBadRequest, "Only one file per upload.")
				return
			}
			if !havePath {
				writeError(w, s.logger, reqID, http.StatusBadRequest, CodeBadRequest,
					"The 'path' field must come before the 'file' field.")
				return
			}
			if !commit(part, part.FileName()) {
				return
			}
		}
		_ = part.Close()
	}

	if created == nil {
		writeError(w, s.logger, reqID, http.StatusBadRequest, CodeBadRequest, "Missing 'file' field in form.")
		return
	}

	s.queueCatalogSync(r, lib)
	writeJSON(w, s.logger, http.StatusCreated, map[string]any{"file": toFileResponse(created)})
}

// queueCatalogSync asks the library's worker to fold newly uploaded files into
// the movie and show catalog. A sync already waiting absorbs the request, so a
// folder of a hundred files queues one sync, not a hundred.
func (s *Server) queueCatalogSync(r *http.Request, lib *library.Library) {
	if s.indexer == nil {
		return
	}
	ctx := context.WithoutCancel(r.Context())
	err := s.indexer.WithQueue(ctx, lib.ID, lib.Root, func(q *jobs.Queue) error {
		mediajobs.EnqueueSync(ctx, q, s.logger)
		return nil
	})
	if err != nil {
		s.logger.Warn("queue catalog sync after upload", "library_id", lib.ID, "error", err)
	}
}

// handleRenameFile — POST /api/v1/libraries/{id}/files/{fileID}/rename
func (s *Server) handleRenameFile(w http.ResponseWriter, r *http.Request, u *auth.User) {
	lib, err := s.libraries.Get(actorCtx(r, u).Context(), r.PathValue("id"))
	if err != nil {
		s.writeLibraryError(w, r, err)
		return
	}
	svc, cleanup, ok := s.openMediaService(w, r, lib)
	if !ok {
		return
	}
	defer cleanup()

	var body struct {
		Path    string `json:"path"`
		NewName string `json:"new_name"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeDomainError(w, s.logger, requestIDOrEmpty(r), err)
		return
	}
	if body.NewName == "" {
		writeError(w, s.logger, requestIDOrEmpty(r), http.StatusBadRequest,
			CodeBadRequest, "new_name is required.")
		return
	}
	if body.Path, ok = s.cleanPath(w, r, body.Path); !ok {
		return
	}
	if !s.requireCap(w, r, u, authz.FileKey(lib.ID, body.Path), authz.CapEdit) {
		return
	}
	updated, err := svc.Rename(r.Context(), body.Path, body.NewName)
	if err != nil {
		s.writeMediaError(w, r, err)
		return
	}
	writeJSON(w, s.logger, http.StatusOK, map[string]any{"file": toFileResponse(updated)})
}

// handleMoveFile — POST /api/v1/libraries/{id}/files/{fileID}/move
func (s *Server) handleMoveFile(w http.ResponseWriter, r *http.Request, u *auth.User) {
	lib, err := s.libraries.Get(actorCtx(r, u).Context(), r.PathValue("id"))
	if err != nil {
		s.writeLibraryError(w, r, err)
		return
	}
	svc, cleanup, ok := s.openMediaService(w, r, lib)
	if !ok {
		return
	}
	defer cleanup()

	var body struct {
		Path    string `json:"path"`
		NewPath string `json:"new_path"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeDomainError(w, s.logger, requestIDOrEmpty(r), err)
		return
	}
	if body.Path, ok = s.cleanPath(w, r, body.Path); !ok {
		return
	}
	if body.NewPath, ok = s.cleanPath(w, r, body.NewPath); !ok {
		return
	}
	if !s.requireCap(w, r, u, authz.FileKey(lib.ID, body.Path), authz.CapMove) {
		return
	}
	// Moving puts a new file in the destination folder.
	if !s.requireCap(w, r, u, parentFolderKey(lib.ID, body.NewPath), authz.CapCreate) {
		return
	}
	updated, err := svc.Move(r.Context(), body.Path, body.NewPath)
	if err != nil {
		s.writeMediaError(w, r, err)
		return
	}
	writeJSON(w, s.logger, http.StatusOK, map[string]any{"file": toFileResponse(updated)})
}

// handleCopyFile — POST /api/v1/libraries/{id}/files/{fileID}/copy
func (s *Server) handleCopyFile(w http.ResponseWriter, r *http.Request, u *auth.User) {
	lib, err := s.libraries.Get(actorCtx(r, u).Context(), r.PathValue("id"))
	if err != nil {
		s.writeLibraryError(w, r, err)
		return
	}
	svc, cleanup, ok := s.openMediaService(w, r, lib)
	if !ok {
		return
	}
	defer cleanup()

	var body struct {
		Path     string `json:"path"`
		DestPath string `json:"dest_path"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeDomainError(w, s.logger, requestIDOrEmpty(r), err)
		return
	}
	if body.Path, ok = s.cleanPath(w, r, body.Path); !ok {
		return
	}
	if body.DestPath, ok = s.cleanPath(w, r, body.DestPath); !ok {
		return
	}
	if !s.requireCap(w, r, u, authz.FileKey(lib.ID, body.Path), authz.CapRead) {
		return
	}
	if !s.requireCap(w, r, u, parentFolderKey(lib.ID, body.DestPath), authz.CapCreate) {
		return
	}
	created, err := svc.Copy(r.Context(), body.Path, body.DestPath)
	if err != nil {
		s.writeMediaError(w, r, err)
		return
	}
	writeJSON(w, s.logger, http.StatusCreated, map[string]any{"file": toFileResponse(created)})
}

// handleDeleteFile — DELETE /api/v1/libraries/{id}/files/{fileID}
func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request, u *auth.User) {
	lib, err := s.libraries.Get(actorCtx(r, u).Context(), r.PathValue("id"))
	if err != nil {
		s.writeLibraryError(w, r, err)
		return
	}
	svc, cleanup, ok := s.openMediaService(w, r, lib)
	if !ok {
		return
	}
	defer cleanup()

	var body struct {
		Path string `json:"path"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeDomainError(w, s.logger, requestIDOrEmpty(r), err)
		return
	}
	if body.Path, ok = s.cleanPath(w, r, body.Path); !ok {
		return
	}
	if !s.requireCap(w, r, u, authz.FileKey(lib.ID, body.Path), authz.CapDelete) {
		return
	}
	actorID := ""
	if u != nil {
		actorID = u.ID
	}
	if err := svc.Delete(r.Context(), body.Path, actorID); err != nil {
		s.writeMediaError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleRestoreFile — POST /api/v1/libraries/{id}/files/{fileID}/restore
func (s *Server) handleRestoreFile(w http.ResponseWriter, r *http.Request, u *auth.User) {
	lib, err := s.libraries.Get(actorCtx(r, u).Context(), r.PathValue("id"))
	if err != nil {
		s.writeLibraryError(w, r, err)
		return
	}
	svc, cleanup, ok := s.openMediaService(w, r, lib)
	if !ok {
		return
	}
	defer cleanup()

	if !s.fileKeyFor(w, r, u, lib, r.PathValue("fileID"), authz.CapEdit) {
		return
	}
	restored, err := svc.Restore(r.Context(), r.PathValue("fileID"))
	if err != nil {
		s.writeMediaError(w, r, err)
		return
	}
	writeJSON(w, s.logger, http.StatusOK, map[string]any{"file": toFileResponse(restored)})
}

// handlePermanentDeleteFile — DELETE /api/v1/libraries/{id}/files/{fileID}/permanent
func (s *Server) handlePermanentDeleteFile(w http.ResponseWriter, r *http.Request, u *auth.User) {
	lib, err := s.libraries.Get(actorCtx(r, u).Context(), r.PathValue("id"))
	if err != nil {
		s.writeLibraryError(w, r, err)
		return
	}
	svc, cleanup, ok := s.openMediaService(w, r, lib)
	if !ok {
		return
	}
	defer cleanup()

	if !s.fileKeyFor(w, r, u, lib, r.PathValue("fileID"), authz.CapDelete) {
		return
	}
	if err := svc.PermanentDelete(r.Context(), r.PathValue("fileID")); err != nil {
		s.writeMediaError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleListFolders — GET /api/v1/libraries/{id}/folders
func (s *Server) handleListFolders(w http.ResponseWriter, r *http.Request, u *auth.User) {
	lib, err := s.libraries.Get(actorCtx(r, u).Context(), r.PathValue("id"))
	if err != nil {
		s.writeLibraryError(w, r, err)
		return
	}
	svc, cleanup, ok := s.openMediaService(w, r, lib)
	if !ok {
		return
	}
	defer cleanup()

	parent := r.URL.Query().Get("parent")
	folder, ok := canonicalFolder(parent)
	if !ok {
		writeError(w, s.logger, requestIDOrEmpty(r), http.StatusBadRequest,
			CodeBadRequest, "Invalid folder path.")
		return
	}
	parent = folder
	if !s.requireCap(w, r, u, folderKeyFromParent(lib.ID, parent), authz.CapRead) {
		return
	}
	folders, err := svc.ListFolders(r.Context(), parent)
	if err != nil {
		s.logger.Error("list folders", "error", err)
		writeError(w, s.logger, requestIDOrEmpty(r), http.StatusInternalServerError,
			CodeInternal, "Failed to list folders.")
		return
	}
	out := toFolderResponses(folders)
	if s.indexer != nil {
		for i := range out {
			state, total, scanned := s.indexer.FolderScanState(lib.ID, out[i].RelPath, out[i].FileCount)
			if state != "" {
				out[i].IndexState, out[i].IndexTotal, out[i].IndexScanned = state, total, scanned
			}
		}
	}
	writeJSON(w, s.logger, http.StatusOK, map[string]any{"folders": out})
}

// handleCreateFolder — POST /api/v1/libraries/{id}/folders
func (s *Server) handleCreateFolder(w http.ResponseWriter, r *http.Request, u *auth.User) {
	lib, err := s.libraries.Get(actorCtx(r, u).Context(), r.PathValue("id"))
	if err != nil {
		s.writeLibraryError(w, r, err)
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeDomainError(w, s.logger, requestIDOrEmpty(r), err)
		return
	}
	path, ok := s.cleanPath(w, r, body.Path)
	if !ok {
		return
	}
	body.Path = path
	if !s.requireCap(w, r, u, parentFolderKey(lib.ID, body.Path), authz.CapCreate) {
		return
	}
	svc, cleanup, ok := s.openMediaService(w, r, lib)
	if !ok {
		return
	}
	defer cleanup()

	folder, err := svc.CreateFolder(body.Path)
	if err != nil {
		s.writeMediaError(w, r, err)
		return
	}
	writeJSON(w, s.logger, http.StatusCreated, map[string]any{"folder": toFolderResponse(folder)})
}

// handleListTrash — GET /api/v1/libraries/{id}/trash
func (s *Server) handleListTrash(w http.ResponseWriter, r *http.Request, u *auth.User) {
	lib, err := s.libraries.Get(actorCtx(r, u).Context(), r.PathValue("id"))
	if err != nil {
		s.writeLibraryError(w, r, err)
		return
	}
	svc, cleanup, ok := s.openMediaService(w, r, lib)
	if !ok {
		return
	}
	defer cleanup()

	if !s.requireCap(w, r, u, authz.LibraryKey(lib.ID), authz.CapRead) {
		return
	}
	files, err := svc.Store().ListTrash(r.Context())
	if err != nil {
		s.logger.Error("list trash", "error", err)
		writeError(w, s.logger, requestIDOrEmpty(r), http.StatusInternalServerError,
			CodeInternal, "Failed to list trash.")
		return
	}
	writeJSON(w, s.logger, http.StatusOK, map[string]any{"files": toFileResponses(files)})
}

// --- error mapping ---

func (s *Server) writeMediaError(w http.ResponseWriter, r *http.Request, err error) {
	reqID := requestIDOrEmpty(r)
	switch {
	case errors.Is(err, media.ErrNotFound), errors.Is(err, media.ErrFolderNotFound):
		writeError(w, s.logger, reqID, http.StatusNotFound, CodeNotFound, "File not found.")
	case errors.Is(err, media.ErrAlreadyExists):
		writeError(w, s.logger, reqID, http.StatusConflict, CodeConflict,
			"A file already exists at the destination.")
	case errors.Is(err, media.ErrInTrash):
		writeError(w, s.logger, reqID, http.StatusConflict, CodeConflict,
			"File is already in trash.")
	case errors.Is(err, media.ErrNotInTrash):
		writeError(w, s.logger, reqID, http.StatusConflict, CodeConflict,
			"File is not in trash.")
	case errors.Is(err, media.ErrPathTraversal):
		writeError(w, s.logger, reqID, http.StatusBadRequest, CodeBadRequest,
			"Invalid file path.")
	case errors.Is(err, media.ErrUploadTooLarge):
		writeError(w, s.logger, reqID, http.StatusRequestEntityTooLarge,
			CodePayloadTooLarge, "Upload exceeds the maximum allowed size.")
	case errors.Is(err, diskspace.ErrNoSpace), errors.Is(err, syscall.ENOSPC):
		s.logger.Warn("media operation refused: disk full", "error", err)
		writeError(w, s.logger, reqID, http.StatusInsufficientStorage,
			codeInsufficientStorage, "Not enough free space on the library's disk.")
	default:
		s.logger.Error("media operation", "error", err)
		writeError(w, s.logger, reqID, http.StatusInternalServerError,
			CodeInternal, "Internal server error.")
	}
}

// --- response types ---

type fileResponse struct {
	ID         string `json:"id"`
	LibraryID  string `json:"library_id"`
	RelPath    string `json:"rel_path"`
	Name       string `json:"name"`
	FolderPath string `json:"folder_path"`
	SizeBytes  int64  `json:"size_bytes"`
	ModTime    string `json:"mod_time"`
	// AddedAt is when the file joined the library: first found by a scan,
	// or uploaded. A move keeps it.
	AddedAt     string `json:"added_at,omitempty"`
	MediaType   string `json:"media_type"`
	MIMEType    string `json:"mime_type"`
	Status      string `json:"status"`
	ContentHash string `json:"content_hash,omitempty"`
	// Color is the picture's average colour ("#rrggbb"), painted in the grid
	// while the thumbnail loads. Absent until the file has been processed.
	Color string `json:"color,omitempty"`
}

// duplicateGroupResponse is one duplicate group in the duplicates listing.
type duplicateGroupResponse struct {
	ContentHash string         `json:"content_hash"`
	SizeBytes   int64          `json:"size_bytes"`
	Files       []fileResponse `json:"files"`
}

type folderResponse struct {
	ID        string `json:"id"`
	LibraryID string `json:"library_id"`
	RelPath   string `json:"rel_path"`
	Name      string `json:"name"`
	FileCount int    `json:"file_count"`
	SizeBytes int64  `json:"size_bytes"`
	// ModTime is the newest modification time under the folder (RFC 3339),
	// so folders sort by date alongside files.
	ModTime string `json:"mod_time,omitempty"`
	// IndexState is "waiting" or "scanning" while the running scan still has
	// files to record under the folder, so FileCount is not its full size.
	IndexState string `json:"index_state,omitempty"`
	// IndexTotal and IndexScanned are the scan's progress through it.
	IndexTotal   int `json:"index_total,omitempty"`
	IndexScanned int `json:"index_scanned,omitempty"`
}

func toFileResponse(f *media.File) fileResponse {
	return fileResponse{
		ID:          f.ID,
		LibraryID:   f.LibraryID,
		RelPath:     f.RelPath,
		Name:        f.Name,
		FolderPath:  f.FolderPath,
		SizeBytes:   f.SizeBytes,
		ModTime:     f.ModTime.UTC().Format(time.RFC3339),
		AddedAt:     addedAt(f.FirstSeenAt),
		MediaType:   string(f.MediaType),
		MIMEType:    f.MIMEType,
		Status:      string(f.Status),
		ContentHash: f.ContentHash,
	}
}

func addedAt(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// withColors fills in the placeholder colour of each file in out, from the
// library's database. Best effort: a listing without colours still works, its
// tiles are just grey until their thumbnails arrive.
func (s *Server) withColors(r *http.Request, lib *library.Library, out []fileResponse) []fileResponse {
	if len(out) == 0 {
		return out
	}
	db, release, err := librarydb.Acquire(lib.Root + "/.popcorn")
	if err != nil {
		return out
	}
	defer release()
	ids := make([]string, len(out))
	for i := range out {
		ids[i] = out[i].ID
	}
	colors, err := media.NewFileStore(db, lib.ID).Colors(r.Context(), ids)
	if err != nil {
		s.logger.Warn("read placeholder colours", "library_id", lib.ID, "error", err)
		return out
	}
	for i := range out {
		out[i].Color = colors[out[i].ID]
	}
	return out
}

func toFileResponses(files []*media.File) []fileResponse {
	out := make([]fileResponse, 0, len(files))
	for _, f := range files {
		out = append(out, toFileResponse(f))
	}
	return out
}

func toFolderResponse(f *media.Folder) folderResponse {
	return folderResponse{
		ID:        f.ID,
		LibraryID: f.LibraryID,
		RelPath:   f.RelPath,
		Name:      f.Name,
		FileCount: f.FileCount,
		SizeBytes: f.SizeBytes,
		ModTime:   formatOptionalTime(f.ModTime),
	}
}

func toFolderResponses(folders []*media.Folder) []folderResponse {
	out := make([]folderResponse, 0, len(folders))
	for _, f := range folders {
		out = append(out, toFolderResponse(f))
	}
	return out
}

// --- query param parsing ---

func parseListOptions(r *http.Request) media.ListOptions {
	q := r.URL.Query()
	opts := media.ListOptions{
		FolderPath: q.Get("folder"),
		Recursive:  q.Get("recursive") == "true",
		Type:       media.MediaType(q.Get("type")),
		Status:     media.FileStatus(q.Get("status")),
		Sort:       media.SortField(q.Get("sort")),
		Order:      media.SortOrder(q.Get("order")),
		Cursor:     q.Get("cursor"),
	}
	if lim := q.Get("limit"); lim != "" {
		if n, err := strconv.Atoi(lim); err == nil {
			opts.Limit = n
		}
	}
	return opts
}
