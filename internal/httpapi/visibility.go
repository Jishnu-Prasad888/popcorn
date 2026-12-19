package httpapi

import (
	"context"
	"net/http"
	"strings"

	"github.com/Jishnu-Prasad888/popcorn/internal/auth"
	"github.com/Jishnu-Prasad888/popcorn/internal/authz"
	"github.com/Jishnu-Prasad888/popcorn/internal/catalog"
)

// Listings, detail pages and artwork must not show what the caller is denied to
// read. Reading a library is checked first; what is left are the denies on
// folders and files inside it.

// readDenies returns the keys under a library on which the user is denied
// reading.
func (s *Server) readDenies(ctx context.Context, u *auth.User, libID string) ([]string, error) {
	if s.authz == nil || u.Role == auth.RoleAdmin {
		return nil, nil
	}
	grants, err := s.authz.ListGrants(ctx, authz.LibraryKey(libID))
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, g := range grants {
		if g.UserID == u.ID && g.Effect == authz.EffectDeny && g.Capabilities[authz.CapRead] {
			keys = append(keys, g.ResourceKey)
		}
	}
	return keys, nil
}

// deniedFiles returns the ids of the video files of an item (of every item when
// itemType is "") that the user may not read. Without a deny in the library it
// costs one query of the grants.
func (s *Server) deniedFiles(
	ctx context.Context, u *auth.User, libID string, st *catalog.Store, itemType, id string,
) ([]string, error) {
	denies, err := s.readDenies(ctx, u, libID)
	if err != nil || len(denies) == 0 {
		return nil, err
	}
	files, err := st.VideoFiles(ctx, itemType, id)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range files {
		key := authz.FileKey(libID, f.RelPath)
		for _, d := range denies {
			if key != d && !strings.HasPrefix(key, d+"/") {
				continue
			}
			// A more specific allow can give the file back.
			ok, err := s.authz.Can(ctx, principalFrom(u), key, authz.CapRead)
			if err != nil {
				return nil, err
			}
			if !ok {
				out = append(out, f.ID)
			}
			break
		}
	}
	return out, nil
}

// hideDenied returns st without the files the user may not read.
func (s *Server) hideDenied(ctx context.Context, u *auth.User, libID string, st *catalog.Store) (*catalog.Store, error) {
	hidden, err := s.deniedFiles(ctx, u, libID, st, "", "")
	if err != nil {
		return nil, err
	}
	return st.Hiding(hidden), nil
}

// hideDeniedOr500 is hideDenied for a handler; ok is false when a response was
// written.
func (s *Server) hideDeniedOr500(
	w http.ResponseWriter, r *http.Request, u *auth.User, libID string, st *catalog.Store,
) (*catalog.Store, bool) {
	out, err := s.hideDenied(r.Context(), u, libID, st)
	if err != nil {
		s.writeCatalogError(w, r, err)
		return nil, false
	}
	return out, true
}

// itemReadable reports whether an item has a file the user may read (or none
// at all that is denied). It looks only at that item's files.
func (s *Server) itemReadable(
	ctx context.Context, u *auth.User, libID string, st *catalog.Store, itemType, id string,
) (bool, error) {
	hidden, err := s.deniedFiles(ctx, u, libID, st, itemType, id)
	if err != nil || len(hidden) == 0 {
		return err == nil, err
	}
	return st.Hiding(hidden).Visible(ctx, itemType, id)
}
