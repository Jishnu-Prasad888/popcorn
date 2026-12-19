package httpapi

import (
	"testing"

	"github.com/Jishnu-Prasad888/popcorn/internal/authz"
)

// BenchmarkListing times the browsing endpoints over 5,000 movies and 200
// shows. Run with -run=^$ -bench=Listing -benchmem.
func BenchmarkListing(b *testing.B) {
	f := newCatalogFixture(b, 1, 5000, 200)
	lib := f.libs[0]
	lp := "/api/v1/libraries/" + lib
	cases := []struct{ name, url string }{
		{"movie_page", lp + "/movies/m0-00003"},
		{"show_page", lp + "/shows/s0-0001"},
		{"episode_page", lp + "/episodes/s0-0001-se1-e2"},
		{"list_title", "/api/v1/movies?limit=60"},
		{"list_rating_unwatched", "/api/v1/movies?limit=60&sort=rating&watched=unwatched"},
		{"list_shows", "/api/v1/shows?limit=60"},
		{"home", "/api/v1/home"},
		{"search", "/api/v1/search?q=film+a"},
		{"history", "/api/v1/me/history"},
		{"favorites", "/api/v1/me/lists/favorite"},
		{"collections", "/api/v1/collections"},
		{"art", lp + "/art/movie/m0-00003/poster"},
	}
	run := func(prefix string, c *testClient) {
		for _, tc := range cases {
			b.Run(prefix+tc.name, func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					f.send(b, c, "GET", tc.url, "")
				}
			})
		}
	}
	run("admin/", f.admin)
	f.grant(b, lib, "deny", authz.FolderKey(lib, "private"), "read")
	run("viewer_deny/", f.viewer)
}
