package catalog

import "testing"

func TestFold(t *testing.T) {
	for in, want := range map[string]string{
		"Spider-Man: No Way Home": "spider man no way home",
		"Amélie":                  "amelie",
		"Schindler's List":        "schindlers list",
		"WALL·E":                  "wall e",
		"Fast & Furious":          "fast and furious",
		"Søren":                   "soren",
		"!!!":                     "",
	} {
		if got := Fold(in); got != want {
			t.Errorf("Fold(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMatchRank(t *testing.T) {
	for _, c := range []struct {
		title, q string
		want     int
	}{
		{"Up", "up", 0},
		{"Spider-Man", "spiderman", 0},
		{"Upgrade", "up", 1},
		{"The Dark Knight", "knight dark", 2},
		{"Cup Final", "up", 3},
		{"Heat", "1995", 4},
	} {
		if got := MatchRank(c.title, c.q); got != c.want {
			t.Errorf("MatchRank(%q, %q) = %d, want %d", c.title, c.q, got, c.want)
		}
	}
}
