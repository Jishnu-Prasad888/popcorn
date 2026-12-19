package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jishnu-Prasad888/popcorn/internal/audit"
	"github.com/Jishnu-Prasad888/popcorn/internal/auth"
	"github.com/Jishnu-Prasad888/popcorn/internal/authz"
	"github.com/Jishnu-Prasad888/popcorn/internal/crypto"
	"github.com/Jishnu-Prasad888/popcorn/internal/db"
	"github.com/Jishnu-Prasad888/popcorn/internal/library"
	"github.com/Jishnu-Prasad888/popcorn/internal/librarydb"
	"github.com/Jishnu-Prasad888/popcorn/internal/userdata"
)

// A seeded catalog for listing tests and benchmarks: libraries with movies,
// shows, credits and artwork, and two people with watch state. Ids, names and
// times are fixed so that two runs give the same answers.
type catalogFixture struct {
	handler http.Handler
	server  *Server
	pool    *sql.DB
	libs    []string // library ids
	roots   []string
	admin   *testClient
	viewer  *testClient
	ids     map[string]string // username → user id
}

var fixtureGenres = []string{"Drama", "Comedy", "Action", "Horror", "Sci-Fi", "Western"}

func fixtureTime(n int) string {
	return time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(n) * time.Minute).Format(time.RFC3339Nano)
}

func must(tb testing.TB, err error) {
	tb.Helper()
	if err != nil {
		tb.Fatal(err)
	}
}

func newCatalogFixture(tb testing.TB, nLibs, movies, shows int) *catalogFixture {
	tb.Helper()
	tmp := tb.TempDir()
	pool, err := db.Open(filepath.Join(tmp, "test.db"))
	must(tb, err)
	tb.Cleanup(func() { _ = pool.Close() })
	must(tb, db.Migrate(pool))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	auditSvc := audit.New(pool, logger)
	libManager := library.NewManager(pool, logger, auditSvc, crypto.NewKeys(""))
	f := &catalogFixture{pool: pool, ids: map[string]string{}}
	f.server = New(Dependencies{
		Logger: logger, DB: pool, Auth: auth.NewService(pool, logger, auditSvc),
		Authz: authz.NewService(pool, logger, nil), Libraries: libManager,
		UserData: userdata.New(pool), DataDir: tmp,
	})
	f.handler = f.server.Handler()

	for l := 0; l < nLibs; l++ {
		root := filepath.Join(tmp, fmt.Sprintf("lib%d", l))
		must(tb, os.MkdirAll(root, 0o755))
		lib, _, err := libManager.Register(context.Background(), root, fmt.Sprintf("Library %d", l))
		must(tb, err)
		// Fixed ids: some listings order ties by library id.
		id := fmt.Sprintf("lib%d", l)
		_, err = pool.Exec(`UPDATE libraries SET id = ? WHERE id = ?`, id, lib.ID)
		must(tb, err)
		f.libs = append(f.libs, id)
		f.roots = append(f.roots, root)
		seedCatalog(tb, root, l, movies/nLibs, shows/nLibs)
	}

	f.admin = &testClient{handler: f.handler}
	f.send(tb, f.admin, http.MethodPost, "/api/v1/auth/bootstrap", `{"username":"admin","password":"correct-horse-battery"}`)
	f.send(tb, f.admin, http.MethodPost, "/api/v1/auth/login", `{"username":"admin","password":"correct-horse-battery"}`)
	f.send(tb, f.admin, http.MethodPost, "/api/v1/users", `{"username":"viewer","password":"viewer-password"}`)
	f.viewer = &testClient{handler: f.handler}
	f.send(tb, f.viewer, http.MethodPost, "/api/v1/auth/login", `{"username":"viewer","password":"viewer-password"}`)
	rows, err := pool.Query(`SELECT username, id FROM users`)
	must(tb, err)
	for rows.Next() {
		var n, id string
		must(tb, rows.Scan(&n, &id))
		f.ids[n] = id
	}
	must(tb, rows.Close())
	for _, lib := range f.libs {
		f.grant(tb, lib, "allow", authz.LibraryKey(lib), "read")
	}
	f.seedUserState(tb, f.ids["admin"], movies/nLibs, shows/nLibs)
	f.seedUserState(tb, f.ids["viewer"], movies/nLibs, shows/nLibs)
	return f
}

func (f *catalogFixture) send(tb testing.TB, c *testClient, method, path, body string) *httptest.ResponseRecorder {
	tb.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range c.cookies {
		req.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	c.applySetCookies(rec.Result().Cookies())
	return rec
}

func (f *catalogFixture) get(tb testing.TB, c *testClient, path string) []byte {
	tb.Helper()
	rec := f.send(tb, c, http.MethodGet, path, "")
	if rec.Code != http.StatusOK {
		tb.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body.String())
	}
	return rec.Body.Bytes()
}

// grant adds a permission for the viewer.
func (f *catalogFixture) grant(tb testing.TB, lib, effect, key string, caps ...string) {
	tb.Helper()
	b, err := json.Marshal(map[string]any{"user_id": f.ids["viewer"], "key": key, "caps": caps, "effect": effect})
	must(tb, err)
	rec := f.send(tb, f.admin, http.MethodPost, "/api/v1/libraries/"+lib+"/permissions", string(b))
	if rec.Code != http.StatusCreated {
		tb.Fatalf("grant = %d %s", rec.Code, rec.Body.String())
	}
}

type seeder struct {
	tb testing.TB
	tx *sql.Tx
}

func (s seeder) exec(q string, args ...any) {
	s.tb.Helper()
	_, err := s.tx.Exec(q, args...)
	must(s.tb, err)
}

// file adds a video file with its probe result and one audio stream.
func (s seeder) file(id, rel, status string, n, height int) {
	s.exec(`INSERT INTO indexed_files (id, rel_path, size_bytes, mod_time, media_type, status, first_seen_at, last_seen_at, indexed_at)
		VALUES (?, ?, ?, ?, 'video', ?, ?, ?, ?)`, id, rel, 1000+(n*37)%911, fixtureTime(n), status, fixtureTime(n), fixtureTime(n), fixtureTime(n))
	s.exec(`INSERT INTO video_files (file_id, container, duration_secs, height, width, video_codec, probed_at)
		VALUES (?, 'mp4', ?, ?, ?, 'h264', ?)`, id, 3000+(n*13)%4000, height, height*16/9, fixtureTime(n))
	s.exec(`INSERT INTO media_streams (file_id, stream_index, kind, type_index, language) VALUES (?, 1, 'audio', 0, ?)`,
		id, []string{"eng", "fra", "jpn"}[n%3])
}

func (s seeder) credits(itemType, itemID string, n int) {
	s.exec(`INSERT INTO credits (item_type, item_id, person_id, role, ord) VALUES (?, ?, ?, 'director', 0)`,
		itemType, itemID, fmt.Sprintf("p%d", n%17))
	for i := 0; i < 3; i++ {
		s.exec(`INSERT OR IGNORE INTO credits (item_type, item_id, person_id, role, character, ord) VALUES (?, ?, ?, 'cast', 'Someone', ?)`,
			itemType, itemID, fmt.Sprintf("p%d", (n*(i+2)+i)%61), i+1)
	}
}

func (s seeder) art(itemType, itemID string, n int) {
	for i, kind := range []string{"poster", "backdrop"} {
		if n%(i+4) != 0 {
			s.exec(`INSERT INTO artwork (item_type, item_id, kind, source, path, updated_at) VALUES (?, ?, ?, 'provider', ?, ?)`,
				itemType, itemID, kind, "artwork/"+itemID+"-"+kind+".jpg", fixtureTime(n))
		}
	}
}

func genresFor(n int) string {
	g := []string{fixtureGenres[0]}
	if n%5 < 2 {
		g = []string{fixtureGenres[1]}
	}
	for i, m := range []int{3, 5, 11, 13} {
		if n%m == 0 {
			g = append(g, fixtureGenres[i+2])
		}
	}
	b, _ := json.Marshal(g)
	return string(b)
}

func seedCatalog(tb testing.TB, root string, lib, movies, shows int) {
	tb.Helper()
	ldb, err := librarydb.Open(filepath.Join(root, ".popcorn"))
	must(tb, err)
	defer func() { _ = ldb.Close() }()
	tx, err := ldb.Begin()
	must(tb, err)
	s := seeder{tb, tx}
	for i := 0; i < 61; i++ {
		s.exec(`INSERT INTO people (id, name, tmdb_id, updated_at) VALUES (?, ?, ?, ?)`,
			fmt.Sprintf("p%d", i), fmt.Sprintf("Person %02d", i), 100+i, fixtureTime(i))
	}
	heights := []int{2160, 1080, 720, 480, 0}
	for i := 0; i < movies; i++ {
		n := i*2 + lib
		id := fmt.Sprintf("m%d-%05d", lib, i)
		var rating, imdb, year any
		if i%9 != 0 {
			rating = float64(i%50)/5 + 0.1
		}
		if i%4 == 0 {
			imdb = float64(i%30) / 3
		}
		if i%11 != 0 {
			year = 1990 + i%30
		}
		status := []string{"unmatched", "matched", "manual", "failed"}[i%4]
		title := fmt.Sprintf("Film %c %05d", 'A'+(i*7)%26, n)
		if i%31 == 5 {
			title = "Film Twin" // equal titles: the id breaks the tie
		}
		s.exec(`INSERT INTO movies (id, match_key, title, sort_title, year, release_date, overview, runtime_mins, rating, imdb_rating,
				genres, studios, original_language, match_status, added_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, id, title, map[bool]string{true: "", false: strings.ToLower(title)}[i == 41], year, map[bool]any{true: fmt.Sprintf("%d-03-0%d", 1990+i%30, 1+i%9), false: nil}[i%3 == 0 && i%11 != 0],
			map[bool]any{true: "A long enough overview of the film, as a metadata provider writes one.", false: nil}[i%8 != 0],
			map[bool]any{true: 80 + i%90, false: nil}[i%5 != 0], rating, imdb, genresFor(i), `["Studio `+fmt.Sprint(i%3)+`"]`,
			[]string{"en", "fr", "ja"}[i%3], status, fixtureTime((n*7919)%100003), fixtureTime((n*104729)%100003))
		fs := "present"
		if i%23 == 0 {
			fs = "missing"
		}
		if i%29 == 0 {
			fs = "deleted"
		}
		dir := "movies"
		if i%10 == 0 {
			dir = "private"
		}
		s.file("f-"+id, fmt.Sprintf("%s/%s.mp4", dir, id), fs, n, heights[i%5])
		s.exec(`INSERT INTO movie_files (file_id, movie_id) VALUES (?, ?)`, "f-"+id, id)
		if i%12 == 0 || i%20 == 0 { // a second version, sometimes in the private folder
			s.file("g-"+id, fmt.Sprintf("private/%s-4k.mp4", id), "present", n+1, 2160)
			s.exec(`INSERT INTO movie_files (file_id, movie_id, position) VALUES (?, ?, 1)`, "g-"+id, id)
		}
		s.credits("movie", id, i)
		s.art("movie", id, i)
	}
	for i := 0; i < shows; i++ {
		n := i*2 + lib
		id := fmt.Sprintf("s%d-%04d", lib, i)
		title := fmt.Sprintf("Series %c %04d", 'A'+(i*5)%26, n)
		s.exec(`INSERT INTO shows (id, match_key, title, sort_title, year, first_air_date, overview, rating, category, genres, studios,
				original_language, added_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, 'Overview of the series.', ?, ?, ?, '["Network"]', 'en', ?, ?)`,
			id, id, title, strings.ToLower(title), 2000+i%20, fmt.Sprintf("%d-01-01", 2000+i%20), float64(i%40)/4+0.2,
			[]string{"tv", "anime", "web"}[i%3], genresFor(i+1), fixtureTime((n*6007)%100003+100003), fixtureTime((n*3001)%100003+100003))
		s.credits("show", id, i+3)
		s.art("show", id, i+1)
		for sn := 0; sn <= 2; sn++ {
			if sn == 0 && i%4 != 0 {
				continue
			}
			sid := fmt.Sprintf("%s-se%d", id, sn)
			order := sn
			if sn == 0 {
				order = 99
			}
			s.exec(`INSERT INTO seasons (id, show_id, season_number, sort_order) VALUES (?, ?, ?, ?)`, sid, id, sn, order)
			for en := 1; en <= 3; en++ {
				eid := fmt.Sprintf("%s-e%d", sid, en)
				s.exec(`INSERT INTO episodes (id, show_id, season_id, season_number, episode_number, title, overview, sort_order, added_at, updated_at)
					VALUES (?, ?, ?, ?, ?, ?, 'What happens.', ?, ?, ?)`,
					eid, id, sid, sn, en, fmt.Sprintf("Chapter %d of %04d", en, n), en, fixtureTime(n*10+sn*3+en), fixtureTime(n*10+sn*3+en))
				dir := "shows"
				if i%7 == 0 || (i%7 == 1 && sn == 2) {
					dir = "private/shows"
				}
				s.file("f-"+eid, fmt.Sprintf("%s/%s.mp4", dir, eid), "present", n+en, heights[(i+sn)%4])
				s.exec(`INSERT INTO episode_files (file_id, episode_id) VALUES (?, ?)`, "f-"+eid, eid)
				s.art("episode", eid, i+en)
			}
		}
	}
	must(tb, tx.Commit())
}

func (f *catalogFixture) seedUserState(tb testing.TB, user string, movies, shows int) {
	tb.Helper()
	tx, err := f.pool.Begin()
	must(tb, err)
	s := seeder{tb, tx}
	state := func(lib, typ, id, show string, n int) {
		pos, played := 0, 0
		if n%5 < 2 {
			played = 1
		} else {
			pos = 40 + n%500
		}
		var sh any
		if show != "" {
			sh = show
		}
		s.exec(`INSERT INTO playback_state (user_id, library_id, item_type, item_id, show_id, position_secs, duration_secs,
				played, play_count, last_played_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, 3600, ?, ?, ?, ?)`,
			user, lib, typ, id, sh, pos, played, played, fixtureTime(200000+n), fixtureTime(200000+n))
		if played == 1 {
			s.exec(`INSERT INTO watch_history (user_id, library_id, item_type, item_id, show_id, watched_at, watched_secs, completed)
				VALUES (?, ?, ?, ?, ?, ?, 3500, 1)`, user, lib, typ, id, sh, fixtureTime(200000+n))
		}
	}
	item := func(list, lib, typ, id string, n int) {
		s.exec(`INSERT INTO user_items (user_id, list, library_id, item_type, item_id, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			user, list, lib, typ, id, fixtureTime(300000+n))
	}
	col := "col-" + user
	s.exec(`INSERT INTO collections (id, owner_id, name, created_at, updated_at) VALUES (?, ?, 'Mine', ?, ?)`, col, user, fixtureTime(1), fixtureTime(1))
	pl := "pl-" + user
	s.exec(`INSERT INTO playlists (id, owner_id, name, created_at, updated_at) VALUES (?, ?, 'Queue', ?, ?)`, pl, user, fixtureTime(1), fixtureTime(1))
	pos := 0
	for l, lib := range f.libs {
		for i := 0; i < movies; i += 3 {
			id := fmt.Sprintf("m%d-%05d", l, i)
			state(lib, "movie", id, "", i*5+l)
			if i%2 == 0 {
				item("favorite", lib, "movie", id, i*4+l)
			}
			if i%5 == 0 {
				item("watchlist", lib, "movie", id, i*4+l)
				pos++
				s.exec(`INSERT INTO collection_items (collection_id, library_id, item_type, item_id, position, added_at) VALUES (?, ?, 'movie', ?, ?, ?)`,
					col, lib, id, pos, fixtureTime(pos))
				s.exec(`INSERT INTO playlist_items (id, playlist_id, library_id, item_type, item_id, position, added_at) VALUES (?, ?, ?, 'movie', ?, ?, ?)`,
					fmt.Sprintf("%s-%d", pl, pos), pl, lib, id, pos, fixtureTime(pos))
			}
		}
		for i := 0; i < shows; i += 2 {
			id := fmt.Sprintf("s%d-%04d", l, i)
			for en := 1; en <= 2+i%2; en++ {
				state(lib, "episode", fmt.Sprintf("%s-se1-e%d", id, en), id, i*9+en*2+l+(i%3))
			}
			if i%4 == 0 {
				item("favorite", lib, "show", id, i*4+l+2)
				pos++
				s.exec(`INSERT INTO collection_items (collection_id, library_id, item_type, item_id, position, added_at) VALUES (?, ?, 'show', ?, ?, ?)`,
					col, lib, id, pos, fixtureTime(pos))
				s.exec(`INSERT INTO playlist_items (id, playlist_id, library_id, item_type, item_id, position, added_at) VALUES (?, ?, ?, 'episode', ?, ?, ?)`,
					fmt.Sprintf("%s-%d", pl, pos), pl, lib, id+"-se1-e1", pos, fixtureTime(pos))
			}
		}
	}
	must(tb, tx.Commit())
}
