package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Jishnu-Prasad888/popcorn/internal/catalog"
)

func episode(season, number int, state catalog.UserState) catalog.Card {
	return catalog.Card{ID: string(rune('a'+season)) + string(rune('0'+number)),
		SeasonNumber: season, State: &state}
}

func TestNextUp(t *testing.T) {
	at := func(n string) string { return "2026-01-0" + n + "T00:00:00Z" }
	done := func(n string) catalog.UserState {
		return catalog.UserState{Played: true, PlayCount: 1, LastPlayedAt: at(n)}
	}
	part := func(n string) catalog.UserState { return catalog.UserState{PositionSecs: 600, LastPlayedAt: at(n)} }
	none := catalog.UserState{}
	marked := catalog.UserState{Played: true, PlayCount: 1}

	for name, c := range map[string]struct {
		states  []catalog.UserState
		want    int // episode index, -1 for none
		wrapped bool
	}{
		"an old half-watched episode does not pull back": {[]catalog.UserState{done("1"), part("2"), done("3"), done("4"), none}, 4, false},
		"the half-watched episode just left":             {[]catalog.UserState{done("1"), done("2"), part("3"), none}, 2, false},
		"after the last finished one":                    {[]catalog.UserState{done("1"), done("2"), none, none}, 2, false},
		"opened for a moment":                            {[]catalog.UserState{done("1"), {PositionSecs: 5, LastPlayedAt: at("9")}, none}, 1, false},
		"rewatch part way":                               {[]catalog.UserState{done("1"), {Played: true, PositionSecs: 600, LastPlayedAt: at("9")}, done("2")}, 1, false},
		"rewatch continues in order":                     {[]catalog.UserState{{Played: true, PlayCount: 2, LastPlayedAt: at("9")}, done("2"), done("3")}, 1, false},
		"marked by hand":                                 {[]catalog.UserState{marked, marked, none}, 2, false},
		"backfill does not move the place":               {[]catalog.UserState{marked, marked, none, part("1")}, 3, false},
		"only a skipped one is left":                     {[]catalog.UserState{none, done("1")}, 0, true},
		"all watched":                                    {[]catalog.UserState{done("1"), done("2")}, -1, false},
	} {
		var eps []catalog.Card
		for i, s := range c.states {
			eps = append(eps, episode(1, i, s))
		}
		got, wrapped := nextUp(eps)
		want := ""
		if c.want >= 0 {
			want = eps[c.want].ID
		}
		id := ""
		if got != nil {
			id = got.ID
		}
		if id != want || wrapped != c.wrapped {
			t.Errorf("%s: got %q wrapped=%v, want %q wrapped=%v", name, id, wrapped, want, c.wrapped)
		}
	}
}

func TestResumeFollowsWhatWasWatched(t *testing.T) {
	f := newCatalogFixture(t, 1, 5, 4)
	lib := f.libs[0]
	report := func(id string, pos int) {
		body, _ := json.Marshal(map[string]any{"library_id": lib, "type": "episode", "id": id,
			"position_secs": pos, "duration_secs": 1000})
		if rec := f.send(t, f.admin, http.MethodPost, "/api/v1/playback/progress", string(body)); rec.Code != 200 {
			t.Fatalf("progress: %d %s", rec.Code, rec.Body)
		}
	}
	// Ids of the episodes of one show, in order.
	var show struct {
		Next *catalog.Card `json:"next_up"`
		Show struct {
			Seasons []catalog.Season `json:"seasons"`
		} `json:"show"`
	}
	load := func() {
		must(t, json.Unmarshal(f.get(t, f.admin, "/api/v1/libraries/"+lib+"/shows/s0-0001"), &show))
	}
	load()
	var season struct {
		Episodes []catalog.Card `json:"episodes"`
	}
	must(t, json.Unmarshal(f.get(t, f.admin,
		"/api/v1/libraries/"+lib+"/seasons/"+show.Show.Seasons[0].ID+"/episodes"), &season))
	eps := season.Episodes
	if len(eps) < 2 {
		t.Fatalf("fixture has %d episodes", len(eps))
	}

	report(eps[0].ID, 500)  // left part way
	report(eps[1].ID, 1000) // then the next one, to the end
	load()
	if show.Next != nil && show.Next.ID == eps[0].ID {
		t.Error("went back to the older half-watched episode")
	}
	home := string(f.get(t, f.admin, "/api/v1/home"))
	if strings.Contains(home, `"id":"continue"`) && strings.Contains(home, `"position_secs":500`) {
		t.Error("Continue Watching still offers the older episode")
	}

	report(eps[0].ID, 3) // a glance changes nothing
	load()
	if show.Next != nil && show.Next.ID == eps[0].ID {
		t.Error("a glance moved the place")
	}
}
