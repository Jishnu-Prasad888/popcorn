package httpapi

import (
	"context"
	"net/http"
	"sort"

	"github.com/Jishnu-Prasad888/popcorn/internal/auth"
	"github.com/Jishnu-Prasad888/popcorn/internal/authz"
	"github.com/Jishnu-Prasad888/popcorn/internal/catalog"
	"github.com/Jishnu-Prasad888/popcorn/internal/library"
	"github.com/Jishnu-Prasad888/popcorn/internal/userdata"
)

func (s *Server) canEdit(r *http.Request, u *auth.User, libID string) bool {
	if u != nil && u.Role == auth.RoleAdmin {
		return true
	}
	if s.authz == nil {
		return false
	}
	ok, err := s.authz.Can(r.Context(), principalFrom(u), authz.LibraryKey(libID), authz.CapEdit)
	return err == nil && ok
}

// resolver is one request's view of the readable libraries: it turns saved
// references into cards and listing keys into full cards, fetching only what is
// asked for, with the files the caller may not read hidden.
type resolver struct {
	s      *Server
	r      *http.Request
	u      *auth.User
	libs   map[string]*library.Library
	order  []string            // library ids
	hidden map[string][]string // library id → files left out
	known  map[string]*catalog.Card
	keys   map[string][]catalog.Card // item type → every library's keys
}

func (s *Server) newResolver(r *http.Request, u *auth.User) *resolver {
	res := &resolver{s: s, r: r, u: u, libs: map[string]*library.Library{}, hidden: map[string][]string{},
		known: map[string]*catalog.Card{}, keys: map[string][]catalog.Card{}}
	for _, l := range s.readableLibraries(r, u) {
		l := l
		res.libs[l.ID] = &l
		res.order = append(res.order, l.ID)
	}
	return res
}

// open borrows a readable library's catalog; ok is false when the library is
// not readable or not available.
func (res *resolver) open(libID string) (*catalog.Store, func(), bool) {
	lib, ok := res.libs[libID]
	if !ok {
		return nil, nil, false
	}
	st, release, err := res.s.openCatalog(lib)
	if err != nil {
		return nil, nil, false
	}
	hidden, done := res.hidden[libID]
	if !done {
		if hidden, err = res.s.deniedFiles(res.r.Context(), res.u, libID, st, "", ""); err != nil {
			res.s.logger.Error("file permissions", "library", libID, "error", err)
			release()
			return nil, nil, false
		}
		res.hidden[libID] = hidden
	}
	return st.Hiding(hidden), release, true
}

// all lists the keys (see catalog.Store.Keys) of every movie or show. The
// slice is the caller's to filter and sort.
func (res *resolver) all(itemType string) []catalog.Card {
	cards, ok := res.keys[itemType]
	if !ok {
		for _, id := range res.order {
			st, release, ok := res.open(id)
			if !ok {
				continue
			}
			got, err := st.Keys(res.r.Context(), itemType, catalog.Filter{})
			release()
			if err != nil {
				res.s.logger.Error("list catalog", "library", id, "error", err)
				continue
			}
			cards = append(cards, got...)
		}
		res.keys[itemType] = cards
	}
	return append([]catalog.Card(nil), cards...)
}

// fetch loads the cards of the references not yet known.
func (res *resolver) fetch(refs []userdata.Ref) {
	want := map[string]map[string][]string{} // library → type → ids
	for _, ref := range refs {
		if _, ok := res.known[ref.Key()]; ok {
			continue
		}
		res.known[ref.Key()] = nil // gone or not readable, unless found below
		if want[ref.LibraryID] == nil {
			want[ref.LibraryID] = map[string][]string{}
		}
		want[ref.LibraryID][ref.Type] = append(want[ref.LibraryID][ref.Type], ref.ID)
	}
	ctx := res.r.Context()
	for libID, types := range want {
		st, release, ok := res.open(libID)
		if !ok {
			continue
		}
		for itemType, ids := range types {
			var cards []catalog.Card
			var err error
			switch itemType {
			case "movie":
				cards, err = st.Movies(ctx, catalog.Filter{IDs: ids})
			case "show":
				cards, err = st.Shows(ctx, catalog.Filter{IDs: ids})
			case "episode":
				cards, err = st.EpisodeCards(ctx, ids)
			}
			if err != nil {
				res.s.logger.Error("load cards", "library", libID, "error", err)
				continue
			}
			for i := range cards {
				res.known[userdata.Ref{LibraryID: libID, Type: itemType, ID: cards[i].ID}.Key()] = &cards[i]
			}
		}
		release()
	}
}

// card resolves one reference; ok is false when the item is gone or not
// readable.
func (res *resolver) card(ref userdata.Ref) (catalog.Card, bool) {
	res.fetch([]userdata.Ref{ref})
	if c := res.known[ref.Key()]; c != nil {
		return *c, true
	}
	return catalog.Card{}, false
}

func (res *resolver) cards(refs []userdata.Ref) []catalog.Card {
	res.fetch(refs)
	out := []catalog.Card{}
	for _, ref := range refs {
		if c, ok := res.card(ref); ok {
			out = append(out, c)
		}
	}
	return out
}

// full replaces listing keys with their full cards, keeping order and state.
func (res *resolver) full(keys []catalog.Card) []catalog.Card {
	refs := cardRefs(keys)
	res.fetch(refs)
	out := make([]catalog.Card, 0, len(keys))
	for i, ref := range refs {
		if c, ok := res.card(ref); ok {
			c.State = keys[i].State
			out = append(out, c)
		}
	}
	return out
}

// visible reports whether a reference is not hidden from the caller by a deny
// on its files.
func (res *resolver) visible(ref userdata.Ref) bool {
	st, release, ok := res.open(ref.LibraryID)
	if !ok {
		return true // left to the caller's own checks
	}
	defer release()
	v, err := st.Visible(res.r.Context(), ref.Type, ref.ID)
	return err == nil && v
}

// nextUpFor returns the next episode to watch of a show.
func (res *resolver) nextUpFor(ctx context.Context, libID, showID string, us *userState) (*catalog.Card, bool) {
	st, release, ok := res.open(libID)
	if !ok {
		return nil, false
	}
	defer release()
	eps, err := st.Episodes(ctx, showID, "", "")
	if err != nil {
		return nil, false
	}
	us.decorate(eps)
	return nextUp(eps)
}

type homeRow struct {
	ID    string         `json:"id"`
	Title string         `json:"title"`
	Kind  string         `json:"kind"` // cards, landscape, collections
	Items []catalog.Card `json:"items"`
	Link  string         `json:"link,omitempty"`
}

// handleHome — GET /api/v1/home
//
// The rows of the home page: featured titles, Continue Watching, Next Up,
// recently added, recommendations and genre rows.
func (s *Server) handleHome(w http.ResponseWriter, r *http.Request, u *auth.User) {
	ctx := r.Context()
	res := s.newResolver(r, u)
	us := s.loadUserState(ctx, u.ID)
	// Choose from the listing keys; the chosen cards are filled in at the end.
	movies := res.all("movie")
	shows := res.all("show")
	us.decorate(movies)
	us.decorate(shows)

	rows := []homeRow{}
	add := func(row homeRow) {
		if len(row.Items) > 0 {
			rows = append(rows, row)
		}
	}

	// Continue Watching holds what was left part way; Next Up the episode after
	// the one last finished. A show is in one of them, chosen by what was
	// watched last.
	var cont, next []catalog.Card
	if s.userdata != nil {
		states, _ := s.userdata.InProgress(ctx, u.ID, 40)
		for _, st := range states {
			if st.Type != "movie" {
				continue
			}
			if c, ok := res.card(st.Ref); ok {
				cont = append(cont, c)
			}
		}
		recent, _ := s.userdata.RecentShows(ctx, u.ID, 40)
		for _, ref := range recent {
			e, wrapped := res.nextUpFor(ctx, ref.LibraryID, ref.ID, us)
			switch {
			case e == nil:
			case e.State != nil && e.State.PositionSecs > resumeAfterSecs:
				cont = append(cont, *e)
			case !wrapped:
				next = append(next, *e)
			}
		}
	}
	us.decorate(cont)
	sort.SliceStable(cont, func(i, j int) bool { return cont[i].State.LastPlayedAt > cont[j].State.LastPlayedAt })

	// Featured: the hero. What the person is in the middle of, then new
	// arrivals and favourites that have a backdrop.
	var featured []catalog.Card
	seen := map[string]bool{}
	pick := func(c catalog.Card) {
		k := c.LibraryID + c.ID
		if seen[k] || len(featured) >= 6 {
			return
		}
		seen[k] = true
		featured = append(featured, c)
	}
	for _, c := range cont {
		if c.Type == "movie" && c.Art.Backdrop {
			pick(c)
		}
		if c.Type == "episode" && c.ShowArt != nil && c.ShowArt.Backdrop {
			if sh, ok := res.card(userdata.Ref{LibraryID: c.LibraryID, Type: "show", ID: c.ShowID}); ok {
				sh.State = us.stateFor(sh.LibraryID, "show", sh.ID, sh.EpisodeCount)
				pick(sh)
			}
		}
	}
	recentAll := append(append([]catalog.Card{}, movies...), shows...)
	sortCards(recentAll, "added", "")
	for _, c := range recentAll {
		if c.Art.Backdrop && c.Overview != "" && (c.State == nil || !c.State.Played) {
			pick(c)
		}
	}
	add(homeRow{ID: "featured", Title: "Featured", Kind: "hero", Items: featured})
	add(homeRow{ID: "continue", Title: "Continue Watching", Kind: "landscape", Items: limitCards(cont, 20)})
	add(homeRow{ID: "next_up", Title: "Next Up", Kind: "landscape", Items: limitCards(next, 20)})

	recentMovies := append([]catalog.Card{}, movies...)
	sortCards(recentMovies, "added", "")
	add(homeRow{ID: "recent_movies", Title: "Recently Added Movies", Kind: "cards", Items: limitCards(recentMovies, 24),
		Link: "/movies?sort=added"})
	recentShows := append([]catalog.Card{}, shows...)
	sortCards(recentShows, "updated", "")
	add(homeRow{ID: "recent_shows", Title: "New Episodes", Kind: "cards", Items: limitCards(recentShows, 24),
		Link: "/shows?sort=updated"})

	if s.userdata != nil {
		wl, _ := s.userdata.List(ctx, u.ID, "watchlist")
		refs := make([]userdata.Ref, len(wl))
		for i, it := range wl {
			refs[i] = it.Ref
		}
		items := res.cards(refs)
		us.decorate(items)
		add(homeRow{ID: "watchlist", Title: "Your Watchlist", Kind: "cards", Items: limitCards(items, 24), Link: "/watchlist"})
	}

	// Because you watched: titles like the last movie the person finished.
	if s.userdata != nil {
		hist, _ := s.userdata.History(ctx, u.ID, 30, 0)
		for _, h := range hist {
			if h.Type != "movie" {
				continue
			}
			src, ok := res.card(h.Ref)
			if !ok {
				continue
			}
			st, release, ok := res.open(h.LibraryID)
			if !ok {
				continue
			}
			rel, _ := st.Related(ctx, "movie", h.ID, 20)
			release()
			us.decorate(rel)
			rel = applyWatched(rel, "unwatched")
			add(homeRow{ID: "because", Title: "Because you watched " + src.Title, Kind: "cards", Items: rel})
			break
		}
	}

	// Top rated, unwatched.
	top := applyWatched(append([]catalog.Card{}, movies...), "unwatched")
	sortCards(top, "rating", "")
	add(homeRow{ID: "top_rated", Title: "Top Rated", Kind: "cards", Items: limitCards(top, 24), Link: "/movies?sort=rating"})

	// Genre rows: the most common genres.
	count := map[string]int{}
	for _, c := range recentAll {
		for _, g := range c.Genres {
			count[g]++
		}
	}
	type gc struct {
		g string
		n int
	}
	var genres []gc
	for g, n := range count {
		genres = append(genres, gc{g, n})
	}
	sort.Slice(genres, func(i, j int) bool { return genres[i].n > genres[j].n })
	for i := 0; i < len(genres) && i < 4; i++ {
		g := genres[i].g
		var items []catalog.Card
		for _, c := range recentAll {
			for _, cg := range c.Genres {
				if cg == g {
					items = append(items, c)
					break
				}
			}
		}
		sortCards(items, "rating", "")
		add(homeRow{ID: "genre:" + g, Title: g, Kind: "cards", Items: limitCards(items, 20), Link: "/movies?genre=" + g})
	}

	for i := range rows {
		switch rows[i].ID {
		case "continue", "next_up", "watchlist", "because":
		default:
			rows[i].Items = res.full(rows[i].Items)
		}
	}

	var cols []userdata.Collection
	if s.userdata != nil {
		cols, _ = s.userdata.Collections(ctx, u.ID)
	}
	if cols == nil {
		cols = []userdata.Collection{}
	}
	writeJSON(w, s.logger, http.StatusOK, map[string]any{
		"rows":        rows,
		"collections": cols,
		"counts": map[string]int{
			"movies": len(movies), "shows": len(shows),
		},
	})
}

func limitCards(c []catalog.Card, n int) []catalog.Card {
	if len(c) > n {
		return c[:n]
	}
	if c == nil {
		return []catalog.Card{}
	}
	return c
}
