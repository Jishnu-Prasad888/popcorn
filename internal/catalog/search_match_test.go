package catalog

import (
	"database/sql"
	"testing"
)

func TestMatchTextInSQL(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, c := range []struct {
		title, q string
		want     bool
	}{
		{"Spider-Man: Homecoming", "spiderman", true},
		{"Spider-Man: Homecoming", "homecoming spider", true},
		{"Amélie", "amelie", true},
		{"WALL·E", "walle", true},
		{"Schindler's List", "schindlers", true},
		{"Heat", "heath", false},
		{"100% Wolf", "100%", true},
		{"Heat", "!!!", false},
	} {
		cond, args := matchText("t", c.q)
		var got bool
		query := "SELECT " + cond + " FROM (SELECT ? AS t)"
		if err := db.QueryRow(query, append(args, c.title)...).Scan(&got); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		if got != c.want {
			t.Errorf("%q matches %q = %v, want %v", c.q, c.title, got, c.want)
		}
	}
}
