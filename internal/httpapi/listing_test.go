package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Jishnu-Prasad888/popcorn/internal/auth"
	"github.com/Jishnu-Prasad888/popcorn/internal/authz"
	"github.com/Jishnu-Prasad888/popcorn/internal/catalog"
)

// referenceList is the plain way to answer a listing: every full card of every
// library, decorated, filtered, sorted and cut. The endpoint must agree.
func referenceList(t *testing.T, f *catalogFixture, userID, itemType, query string) (items []any, total float64) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/?"+query, nil)
	u := &auth.User{ID: userID, Role: auth.RoleAdmin}
	var cards []catalog.Card
	only := r.URL.Query().Get("lib")
	for _, id := range f.libs {
		if only != "" && only != id {
			continue
		}
		lib, err := f.server.libraries.Get(context.Background(), id)
		must(t, err)
		st, release, err := f.server.openCatalog(lib)
		must(t, err)
		list := st.Movies
		if itemType == "show" {
			list = st.Shows
		}
		got, err := list(context.Background(), filterFromQuery(r))
		release()
		must(t, err)
		cards = append(cards, got...)
	}
	f.server.loadUserState(context.Background(), u.ID).decorate(cards)
	cards = applyWatched(cards, r.URL.Query().Get("watched"))
	sortCards(cards, r.URL.Query().Get("sort"), r.URL.Query().Get("order"))
	page, n := paginate(cards, r)
	b, err := json.Marshal(page)
	must(t, err)
	must(t, json.Unmarshal(b, &items))
	return items, float64(n)
}

func TestListingMatchesReference(t *testing.T) {
	f := newCatalogFixture(t, 2, 80, 20)
	queries := []string{""}
	filters := []string{"", "genre=drama", "year=1999", "decade=2000", "min_rating=6", "language=jpn", "resolution=4k",
		"director=p3", "actor=Person%2005", "studio=studio%201", "q=Film", "unmatched=1", "category=anime", "lib=lib1"}
	for _, sort := range []string{"", "title", "release", "rating", "added", "runtime", "size", "played", "updated"} {
		for _, order := range []string{"", "asc", "desc"} {
			queries = append(queries, "sort="+sort+"&order="+order+"&limit=17&offset=3",
				"sort="+sort+"&order="+order+"&limit=200", "sort="+sort+"&order="+order)
		}
	}
	for _, filter := range filters {
		queries = append(queries, filter, filter+"&limit=5&offset=2", filter+"&limit=5&offset=10000",
			filter+"&sort=rating&limit=8", filter+"&limit=-1&offset=-4")
	}
	for _, watched := range []string{"watched", "unwatched", "in_progress", "favorite", "watchlist"} {
		queries = append(queries, "watched="+watched, "watched="+watched+"&sort=added&limit=6&offset=1")
	}
	for _, itemType := range []string{"movie", "show"} {
		for _, q := range queries {
			want, wantTotal := referenceList(t, f, f.ids["admin"], itemType, q)
			var got struct {
				Items []any   `json:"items"`
				Total float64 `json:"total"`
			}
			must(t, json.Unmarshal(f.get(t, f.admin, "/api/v1/"+itemType+"s?"+q), &got))
			if got.Total != wantTotal || !reflect.DeepEqual(got.Items, want) {
				t.Fatalf("%ss?%s: total %v (want %v), ids %v (want %v)", itemType, q, got.Total, wantTotal,
					itemIDs(got.Items), itemIDs(want))
			}
		}
	}
}

func itemIDs(items []any) []string {
	var out []string
	for _, i := range items {
		out = append(out, i.(map[string]any)["id"].(string))
	}
	return out
}

var previewRefs = regexp.MustCompile(`"preview":\[[^\]]*\]`)

// hiddenByDeny are items of the fixture whose every file is under private/.
var hiddenByDeny = []string{"m0-00000", "m0-00010", "s0-0000", "s0-0007", "s0-0000-se1", "s0-0000-se1-e1", "s0-0001-se2", "s0-0001-se2-e1"}

func TestListingsHideDeniedFiles(t *testing.T) {
	f := newCatalogFixture(t, 1, 80, 16)
	lib := f.libs[0]
	// Something saved on every hidden item, so lists and history would show it.
	for _, id := range []string{"m0-00000", "m0-00010"} {
		_, err := f.pool.Exec(`INSERT OR IGNORE INTO user_items (user_id, list, library_id, item_type, item_id, created_at)
			VALUES (?, 'favorite', ?, 'movie', ?, ?)`, f.ids["viewer"], lib, id, fixtureTime(1))
		must(t, err)
	}
	lp := "/api/v1/libraries/" + lib
	urls := []string{"/api/v1/movies", "/api/v1/shows", "/api/v1/movies?limit=500", "/api/v1/movies?watched=watched",
		"/api/v1/home", "/api/v1/search?q=Film", "/api/v1/search?q=Series", "/api/v1/search?q=Chapter",
		"/api/v1/search?q=Drama", "/api/v1/me/lists/favorite", "/api/v1/me/lists/watchlist", "/api/v1/me/history",
		"/api/v1/collections", "/api/v1/collections/recently_added", "/api/v1/collections/unwatched",
		"/api/v1/collections/favorites", "/api/v1/collections/most_watched", "/api/v1/collections/recently_played",
		"/api/v1/collections/recently_added/queue", "/api/v1/collections/favorites/queue",
		lp + "/shows/s0-0001", lp + "/movies/m0-00012", lp + "/people/p0", lp + "/people/p3"}

	mentioned := func(body, id string) bool { return strings.Contains(body, `"`+id+`"`) }
	seenByAdmin := map[string]bool{}
	for _, u := range urls {
		body := string(f.get(t, f.admin, u))
		for _, id := range hiddenByDeny {
			seenByAdmin[id] = seenByAdmin[id] || mentioned(body, id)
		}
	}
	for _, id := range hiddenByDeny {
		if !seenByAdmin[id] && id != "s0-0001-se2-e1" { // the fixture is meant to show them
			t.Fatalf("admin never sees %s: the test proves nothing about it", id)
		}
	}

	f.grant(t, lib, "deny", authz.FolderKey(lib, "private"), "read")
	for _, u := range urls {
		// A collection's "preview" only echoes the references the user saved.
		body := previewRefs.ReplaceAllString(string(f.get(t, f.viewer, u)), "")
		for _, id := range hiddenByDeny {
			if mentioned(body, id) {
				t.Errorf("%s shows %s", u, id)
			}
		}
		if strings.Contains(body, "private/") {
			t.Errorf("%s reveals a denied path", u)
		}
	}

	status := func(path string) int { return f.send(t, f.viewer, http.MethodGet, path, "").Code }
	for path, want := range map[string]int{
		lp + "/movies/m0-00000": 404, lp + "/movies/m0-00012": 200, lp + "/movies/m0-00001": 200,
		lp + "/shows/s0-0000": 404, lp + "/shows/s0-0001": 200,
		lp + "/seasons/s0-0001-se2/episodes": 404, lp + "/seasons/s0-0001-se1/episodes": 200,
		lp + "/episodes/s0-0000-se1-e1": 404, lp + "/episodes/s0-0001-se1-e1": 200,
		lp + "/art/movie/m0-00000/poster": 404, lp + "/art/show/s0-0000/backdrop": 404,
		lp + "/art/season/s0-0001-se2/poster": 404, lp + "/art/episode/s0-0000-se1-e1/poster": 404,
	} {
		if got := status(path); got != want {
			t.Errorf("GET %s = %d, want %d", path, got, want)
		}
	}
	if rec := f.send(t, f.viewer, http.MethodPut, "/api/v1/me/lists/favorite/"+lib+"/movie/m0-00000", ""); rec.Code != 404 {
		t.Errorf("saving a denied movie = %d, want 404", rec.Code)
	}

	// A show counts only the episodes that can be read.
	var show struct {
		Show struct {
			Episodes int              `json:"episode_count"`
			Seasons  []catalog.Season `json:"seasons"`
		} `json:"show"`
	}
	must(t, json.Unmarshal(f.get(t, f.viewer, lp+"/shows/s0-0001"), &show))
	if show.Show.Episodes != 3 || len(show.Show.Seasons) != 1 {
		t.Errorf("episodes %d, seasons %d; want 3 and 1", show.Show.Episodes, len(show.Show.Seasons))
	}
	// A playlist keeps its entry but not the item.
	var pl struct {
		Entries []struct {
			ID   string        `json:"id"`
			Item *catalog.Card `json:"item"`
		} `json:"entries"`
	}
	must(t, json.Unmarshal(f.get(t, f.viewer, "/api/v1/playlists/pl-"+f.ids["viewer"]), &pl))
	for _, e := range pl.Entries {
		if slices.Contains(hiddenByDeny, e.ID) && e.Item != nil {
			t.Errorf("playlist shows %s", e.ID)
		}
	}

	// A more specific allow gives a file back.
	f.grant(t, lib, "allow", authz.FileKey(lib, "private/m0-00000-4k.mp4"), "read")
	if got := status(lp + "/movies/m0-00000"); got != 200 {
		t.Errorf("re-allowed movie = %d, want 200", got)
	}
	if !mentioned(string(f.get(t, f.viewer, "/api/v1/movies")), "m0-00000") {
		t.Error("re-allowed movie is not listed")
	}
}

// The movie page's history must not depend on how much else was watched since.
func TestMovieHistoryBeyondTheNewest500(t *testing.T) {
	f := newCatalogFixture(t, 1, 8, 0)
	for i := range 600 {
		_, err := f.pool.Exec(`INSERT INTO watch_history (user_id, library_id, item_type, item_id, watched_at, completed)
			VALUES (?, ?, 'movie', ?, ?, 1)`, f.ids["admin"], f.libs[0], fmt.Sprintf("other-%d", i), fixtureTime(900000+i))
		must(t, err)
	}
	var got struct {
		History []struct {
			ID string `json:"id"`
		} `json:"history"`
	}
	must(t, json.Unmarshal(f.get(t, f.admin, "/api/v1/libraries/"+f.libs[0]+"/movies/m0-00000"), &got))
	if len(got.History) != 1 || got.History[0].ID != "m0-00000" {
		t.Errorf("history = %+v, want the one watch of m0-00000", got.History)
	}
}

// Looking state up item by item and reading all of it must agree.
func TestUserStateByItemMatchesAll(t *testing.T) {
	f := newCatalogFixture(t, 2, 60, 16)
	for _, user := range f.ids {
		all := f.server.loadUserState(context.Background(), user)
		all.fetchAll()
		byItem := f.server.loadUserState(context.Background(), user)
		for l, lib := range f.libs {
			for i := range 30 {
				id := fmt.Sprintf("m%d-%05d", l, i)
				if got, want := byItem.stateFor(lib, "movie", id, 0), all.stateFor(lib, "movie", id, 0); *got != *want {
					t.Fatalf("movie %s: %+v, want %+v", id, got, want)
				}
			}
			for i := range 8 {
				id := fmt.Sprintf("s%d-%04d", l, i)
				if got, want := byItem.stateFor(lib, "show", id, 6), all.stateFor(lib, "show", id, 6); *got != *want {
					t.Fatalf("show %s: %+v, want %+v", id, got, want)
				}
				ep := id + "-se1-e1"
				if got, want := byItem.stateFor(lib, "episode", ep, 0), all.stateFor(lib, "episode", ep, 0); *got != *want {
					t.Fatalf("episode %s: %+v, want %+v", ep, got, want)
				}
			}
		}
	}
}
