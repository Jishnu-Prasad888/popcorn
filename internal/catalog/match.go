package catalog

import (
	"database/sql/driver"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
	"modernc.org/sqlite"
)

// Title matching ignores case, accents and punctuation, so "amelie" finds
// "Amélie", "spiderman" and "spider man" find "Spider-Man", and the words of a
// query may come in any order.

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("popcorn_fold", 1,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			s, _ := args[0].(string)
			return Fold(s), nil
		})
}

var letterFolds = map[rune]string{
	'ß': "ss", 'æ': "ae", 'œ': "oe", 'ø': "o", 'đ': "d", 'ł': "l", 'ı': "i", '&': " and ",
}

// Fold reduces text to lower-case words separated by single spaces.
func Fold(s string) string {
	var b strings.Builder
	space := false
	write := func(r rune) {
		switch {
		case unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r):
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
		default:
			space = true
		}
	}
	for _, r := range norm.NFD.String(s) {
		r = unicode.ToLower(r)
		// Latin, Greek and Cyrillic accents. Marks of other scripts are part
		// of the word.
		if r >= 0x300 && r <= 0x36f {
			continue
		}
		// "Schindler's" reads as "schindlers".
		if r == '\'' || r == '’' {
			continue
		}
		if to, ok := letterFolds[r]; ok {
			for _, x := range to {
				write(x)
			}
			continue
		}
		write(r)
	}
	return b.String()
}

var episodeCodeWord = regexp.MustCompile(`^s(\d{1,2})e(\d{1,3})$`)

// words splits a query for matching; episode codes are padded ("s1e2" is
// "s01e02").
func words(q string) []string {
	out := strings.Fields(Fold(q))
	for i, w := range out {
		if m := episodeCodeWord.FindStringSubmatch(w); m != nil {
			season, _ := strconv.Atoi(m[1])
			episode, _ := strconv.Atoi(m[2])
			out[i] = "s" + pad2(season) + "e" + pad2(episode)
		}
	}
	return out
}

func pad2(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

// allWords is a condition that every word is somewhere in expr (SQL). Words
// hold only letters and digits, so they need no LIKE escaping.
func allWords(expr string, ws []string) (string, []any) {
	conds := make([]string, len(ws))
	args := make([]any, len(ws))
	for i, w := range ws {
		conds[i] = "popcorn_fold(" + expr + ") LIKE ?"
		args[i] = "%" + w + "%"
	}
	return "(" + strings.Join(conds, " AND ") + ")", args
}

// matchText is the condition for a title or name in expr to match q: all its
// words, or the whole of it with the spaces ignored. A query without a letter
// or digit is looked for as typed.
func matchText(expr, q string) (string, []any) {
	ws := words(q)
	if len(ws) == 0 {
		return "(" + expr + " LIKE ? ESCAPE '\\')", []any{"%" + escapeLike(q) + "%"}
	}
	cond, args := allWords(expr, ws)
	cond = "(" + cond + " OR replace(popcorn_fold(" + expr + "), ' ', '') LIKE ?)"
	return cond, append(args, "%"+strings.Join(ws, "")+"%")
}

// MatchRank orders search hits: 0 the title itself, 1 starts with the query,
// 2 every word starts a word of the title, 3 found inside it, 4 matched on
// something else (year, genre, original title, overview).
func MatchRank(title, q string) int {
	t, f := Fold(title), Fold(q)
	if f == "" {
		return 4
	}
	squash := func(s string) string { return strings.ReplaceAll(s, " ", "") }
	switch {
	case squash(t) == squash(f):
		return 0
	case strings.HasPrefix(t, f) || strings.HasPrefix(squash(t), squash(f)):
		return 1
	}
	starts, inside := true, true
	for _, w := range words(q) {
		starts = starts && strings.Contains(" "+t, " "+w)
		inside = inside && strings.Contains(t, w)
	}
	switch {
	case starts:
		return 2
	case inside || strings.Contains(squash(t), squash(f)):
		return 3
	}
	return 4
}
