package history

import "strings"

const wordDelimiters = " \t\n;&()|<>"

// Words splits a command into words the way that bash's history expansion and
// readline's yank-last-arg do: quotes are kept, operators are words of their
// own, redirections include descriptors, and a comment ends the command.
func Words(line string) []string {
	var words []string
	for i := 0; i < len(line); {
		if strings.IndexByte(" \t\n", line[i]) >= 0 {
			i++
			continue
		}
		if line[i] == '#' {
			break
		}
		end := WordEnd(line, i)
		words = append(words, line[i:end])
		i = end
	}
	return words
}

// WordEnd returns the end of the word which starts at i.
func WordEnd(s string, i int) int {
	at := func(i int) byte {
		if i < len(s) {
			return s[i]
		}
		return 0
	}
	digits := func(i int) int {
		for at(i) >= '0' && at(i) <= '9' {
			i++
		}
		return i
	}
	switch at(i) {
	case '(', ')', '\n':
		return i + 1
	}
	if j := digits(i); j > i && (at(j) == '<' || at(j) == '>') {
		i = j // a file descriptor
	}
	depth := 0 // of parentheses, as in $(...)
	switch c, next := at(i), at(i+1); c {
	case '<', '>', ';', '&', '|':
		switch {
		case next == c && c == '<' && (at(i+2) == '-' || at(i+2) == '<'):
			return i + 3
		case next == c, c == '&' && next == '>', c == '>' && next == '|':
			return i + 2
		case next == '&' && (c == '<' || c == '>'):
			j := digits(i + 2)
			if at(j) == '-' {
				j++
			}
			return j
		case next == '(' && (c == '<' || c == '>'):
			i += 2
			depth = 1
		default:
			return i + 1
		}
	}
	var quote byte
	for ; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\' && quote != '\'':
			i++
		case depth > 0:
			if c == '(' {
				depth++
			} else if c == ')' {
				depth--
			}
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case strings.IndexByte("<>$!@?+*", c) >= 0 && at(i+1) == '(':
			depth = 1
			i++
		case strings.IndexByte(wordDelimiters, c) >= 0:
			return i
		case c == '"' || c == '\'' || c == '`':
			quote = c
		}
	}
	return len(s)
}
