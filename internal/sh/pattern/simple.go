package pattern

import (
	"strings"
	"unicode/utf8"
)

// maxStars is how many "*" a [Simple] pattern may have.
const maxStars = 3

// Simple is a pattern whose only metacharacter is "*", like most patterns in
// scripts, such as *.txt or foo. It can be used without translating it into
// a regular expression, giving the same results outside of [Filenames] mode.
type Simple struct {
	segs  [maxStars + 1]string // the literal text around each "*"
	stars int
}

// ParseSimple reports whether pat is a [Simple] pattern.
func ParseSimple(pat string) (s Simple, ok bool) {
	start := 0           // of the current segment
	var unescaped []byte // the current segment up to start, if it has escapes
	ascii := true
	end := func(i int) {
		seg := pat[start:i]
		if unescaped != nil {
			seg = string(append(unescaped, seg...))
			unescaped = nil
		}
		s.segs[s.stars] = seg
	}
	for i := 0; i < len(pat); i++ {
		switch c := pat[i]; c {
		case '?', '[', '(', 0:
			// A "(" may follow an extended operator, and [Regexp]
			// gives null bytes a meaning.
			return Simple{}, false
		case '\\':
			if i+1 == len(pat) || pat[i+1] == 0 {
				return Simple{}, false
			}
			if unescaped == nil {
				unescaped = make([]byte, 0, len(pat)-start)
			}
			unescaped = append(unescaped, pat[start:i]...)
			i++
			start = i // the escaped character is literal
			ascii = ascii && pat[i] < utf8.RuneSelf
		case '*':
			if i > 0 && start == i && s.stars > 0 && unescaped == nil {
				start = i + 1 // "**" is the same as "*"
				continue
			}
			if s.stars == maxStars {
				return Simple{}, false
			}
			end(i)
			s.stars++
			start = i + 1
		default:
			ascii = ascii && c < utf8.RuneSelf
		}
	}
	end(len(pat))
	if !ascii && (!utf8.ValidString(pat) || strings.ContainsRune(pat, utf8.RuneError)) {
		// Regular expressions treat all invalid bytes alike.
		return Simple{}, false
	}
	return s, true
}

// Literal returns the only string that the pattern matches,
// or false if it has any "*".
func (s *Simple) Literal() (string, bool) {
	return s.segs[0], s.stars == 0
}

// Match reports whether the pattern matches an entire string.
func (s *Simple) Match(str string) bool {
	if s.stars == 0 {
		return str == s.segs[0]
	}
	str, ok := strings.CutPrefix(str, s.segs[0])
	if !ok {
		return false
	}
	if str, ok = strings.CutSuffix(str, s.segs[s.stars]); !ok {
		return false
	}
	for _, seg := range s.segs[1:s.stars] {
		i := strings.Index(str, seg)
		if i < 0 {
			return false
		}
		str = str[i+len(seg):]
	}
	return true
}

// TrimPrefix removes the shortest or longest prefix of str which the pattern
// matches. ok is false for patterns with more than one "*".
func (s *Simple) TrimPrefix(str string, shortest bool) (_ string, ok bool) {
	if s.stars > 1 {
		return "", false
	}
	rest, found := strings.CutPrefix(str, s.segs[0])
	if !found || s.stars == 0 {
		return rest, true
	}
	var i int
	if shortest {
		i = strings.Index(rest, s.segs[1])
	} else {
		i = strings.LastIndex(rest, s.segs[1])
	}
	if i < 0 {
		return str, true
	}
	return rest[i+len(s.segs[1]):], true
}

// TrimSuffix is like [Simple.TrimPrefix], but for a suffix.
func (s *Simple) TrimSuffix(str string, shortest bool) (_ string, ok bool) {
	if s.stars > 1 {
		return "", false
	}
	rest, found := strings.CutSuffix(str, s.segs[s.stars])
	if !found || s.stars == 0 {
		return rest, true
	}
	var i int
	if shortest {
		i = strings.LastIndex(rest, s.segs[0])
	} else {
		i = strings.Index(rest, s.segs[0])
	}
	if i < 0 {
		return str, true
	}
	return rest[:i], true
}
