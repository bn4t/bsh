package expand

import (
	"strings"
	"unicode/utf8"
)

// splitPlain is [ReadFields] for a line without any escapes, whose fields are
// parts of the line itself, appending them to dst. ok is false if IFS has
// other than ASCII characters.
func splitPlain(dst []string, s, ifs string, n int) (fields []string, ok bool) {
	var delims, spaces charSet
	for i := range len(ifs) {
		c := ifs[i]
		if c >= utf8.RuneSelf {
			return nil, false
		}
		delims[c] = true
		spaces[c] = c == ' ' || c == '\t' || c == '\n'
	}
	skipSpace := func(s string) string {
		for len(s) > 0 && spaces[s[0]] {
			s = s[1:]
		}
		return s
	}
	word := func(s string) (string, string) {
		s = skipSpace(s)
		i := 0
		for i < len(s) && !delims[s[i]] {
			i++
		}
		w, s := s[:i], s[i:]
		if len(s) > 0 {
			if spaces[s[0]] {
				if s = skipSpace(s); len(s) > 0 && delims[s[0]] {
					s = skipSpace(s[1:])
				}
			} else {
				s = skipSpace(s[1:])
			}
		}
		return w, s
	}
	fields = dst
	var w string
	if n < 0 {
		for len(skipSpace(s)) > 0 {
			w, s = word(s)
			fields = append(fields, w)
		}
		return fields, true
	}
	for range n - 1 {
		w, s = word(s)
		fields = append(fields, w)
	}
	// The last field is the rest of the line; see [ReadFields].
	s = skipSpace(s)
	if w, rest := word(s); rest == "" {
		s = w
	} else {
		s = strings.TrimRightFunc(s, func(r rune) bool { return r < utf8.RuneSelf && spaces[r] })
	}
	return append(fields, s), true
}
