package expand

import (
	"cmp"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PromptInfo is what the escapes in a prompt tell about the shell.
type PromptInfo struct {
	Dir     string // for \w and \W
	Home    string // which they show as ~
	DirTrim string // how many parts of the directory \w keeps, if it's a number
	Shell   string // \s
	Version string // \v
	Release string // \V
	Jobs    int    // \j
	Command int    // \#

	History func() int64          // \!, or nil if it's the same as \#
	TTY     func() string         // \l, or nil if there is none
	Visible func(s string) string // shows control characters, unless it's nil
}

// DecodePrompt replaces the backslash escapes of a prompt like PS1. What is
// left to do is to expand the result like the text within double quotes, but
// with literal quotes. Whatever the escapes insert is safe from that, such as
// the name of a directory like $(reboot).
func DecodePrompt(ps string, info PromptInfo) string {
	var sb strings.Builder
	now := time.Now()
	insert := func(s string) {
		if info.Visible != nil {
			s = info.Visible(s)
		}
		promptQuoter.WriteString(&sb, s)
	}
	for i := 0; i < len(ps); i++ {
		if ps[i] != '\\' || i+1 == len(ps) {
			sb.WriteByte(ps[i])
			continue
		}
		i++
		switch c := ps[i]; c {
		case 'a':
			sb.WriteByte('\a')
		case 'e':
			sb.WriteByte('\x1b')
		case 'n':
			sb.WriteByte('\n')
		case 'r':
			sb.WriteByte('\r')
		case '[', ']':
			// These surround text without any width, which isn't needed as
			// widths are measured from the result.
		case 'd':
			sb.WriteString(Strftime("%a %b %d", now))
		case 't':
			sb.WriteString(Strftime("%H:%M:%S", now))
		case 'T':
			sb.WriteString(Strftime("%I:%M:%S", now))
		case '@':
			sb.WriteString(Strftime("%I:%M %p", now))
		case 'A':
			sb.WriteString(Strftime("%H:%M", now))
		case 'D':
			layout, rest, ok := strings.Cut(ps[i+1:], "}")
			if !ok || !strings.HasPrefix(layout, "{") {
				sb.WriteString(`\D`)
				break
			}
			insert(Strftime(cmp.Or(layout[1:], "%X"), now))
			i = len(ps) - len(rest) - 1
		case 'h', 'H':
			host, _ := os.Hostname()
			if c == 'h' {
				host, _, _ = strings.Cut(host, ".")
			}
			insert(host)
		case 'u':
			insert(userName())
		case 'w':
			insert(trimDir(TildePath(info.Dir, info.Home), info.DirTrim))
		case 'W':
			insert(filepath.Base(TildePath(info.Dir, info.Home)))
		case 's':
			insert(info.Shell)
		case 'v':
			sb.WriteString(info.Version)
		case 'V':
			sb.WriteString(info.Release)
		case 'j':
			sb.WriteString(strconv.Itoa(info.Jobs))
		case '#':
			sb.WriteString(strconv.Itoa(info.Command))
		case '!':
			n := int64(info.Command)
			if info.History != nil {
				n = info.History()
			}
			sb.WriteString(strconv.FormatInt(n, 10))
		case 'l':
			tty := "tty"
			if info.TTY != nil {
				tty = info.TTY()
			}
			insert(tty)
		case '$':
			if os.Geteuid() == 0 {
				sb.WriteByte('#')
			} else {
				sb.WriteString(`\$`) // not the start of an expansion
			}
		case '\\':
			sb.WriteByte('\\') // which like in Bash may quote what follows
		default:
			if i+3 <= len(ps) && c >= '0' && c <= '3' {
				if n, err := strconv.ParseUint(ps[i:i+3], 8, 8); err == nil {
					sb.WriteByte(byte(n))
					i += 2
					break
				}
			}
			sb.WriteByte('\\')
			sb.WriteByte(c)
		}
	}
	return sb.String()
}

var promptQuoter = strings.NewReplacer(`\`, `\\`, "$", `\$`, "`", "\\`")

// userName looks up the name just once, as asking the system takes a while.
var userName = sync.OnceValue(func() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return ""
})

// TildePath shortens a directory within the home directory to ~, as in Bash.
func TildePath(dir, home string) string {
	if len(home) > 1 && (dir == home || strings.HasPrefix(dir, home+"/")) {
		return "~" + dir[len(home):]
	}
	return dir
}

// trimDir shortens a directory to its last parts, for PROMPT_DIRTRIM.
func trimDir(dir, trim string) string {
	n, err := strconv.Atoi(trim)
	if err != nil || n <= 0 {
		return dir
	}
	prefix, rest := "", strings.TrimPrefix(dir, "/")
	if dir == "~" || strings.HasPrefix(dir, "~/") {
		prefix, rest = "~/", strings.TrimPrefix(dir[1:], "/")
	}
	parts := strings.Split(rest, "/")
	if len(parts) <= n {
		return dir
	}
	return prefix + ".../" + strings.Join(parts[len(parts)-n:], "/")
}

// prompt expands a string like a prompt, for ${x@P}: first its backslash
// escapes, then any parameters, command substitutions and arithmetic.
func (e *expander) prompt(ps string) (string, error) {
	var info PromptInfo
	if e.PromptInfo != nil {
		info = e.PromptInfo()
	}
	text := DecodePrompt(ps, info)
	if !strings.ContainsAny(text, "$`\\") {
		return text, nil
	}
	word := parseText(text)
	if word == nil {
		return text, nil
	}
	field, err := e.wordField(word.Parts, quoteDouble, false)
	if err != nil {
		return "", err
	}
	return e.fieldJoin(field)
}
