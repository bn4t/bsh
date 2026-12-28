package term

import (
	"bytes"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Key is a key press. Name describes it, like "a", "ctrl+a", "alt+f",
// "enter", "shift+tab" or "ctrl+left"; Text is the text it types, if any.
type Key struct {
	Name string
	Text string
}

func (k Key) String() string { return k.Name }

// Paste is text pasted with bracketed paste mode.
type Paste string

// Decoder turns terminal input into Key and Paste events.
type Decoder struct {
	buf     []byte
	inPaste bool
	paste   []byte
}

var (
	pasteStart = []byte("\x1b[200~")
	pasteEnd   = []byte("\x1b[201~")
)

// Feed adds input and returns the events it completes. An incomplete escape
// sequence is kept until more input arrives or Flush is called.
func (d *Decoder) Feed(b []byte) []any {
	d.buf = append(d.buf, b...)
	return d.decode(false)
}

// Pending reports whether input is buffered waiting for more, such as a
// lone Escape that may start a sequence.
func (d *Decoder) Pending() bool { return len(d.buf) > 0 }

// InPaste reports whether a bracketed paste is in progress.
func (d *Decoder) InPaste() bool { return d.inPaste }

// Flush decodes whatever is buffered as if no more input follows: a lone
// Escape becomes the escape key.
func (d *Decoder) Flush() []any {
	if d.inPaste {
		return nil // pastes can be slow; wait for their end
	}
	return d.decode(true)
}

func (d *Decoder) decode(final bool) []any {
	var out []any
	for len(d.buf) > 0 {
		if d.inPaste {
			i := bytes.Index(d.buf, pasteEnd)
			if i < 0 {
				// Keep a possible partial end marker in the buffer.
				keep := 0
				for k := min(len(pasteEnd)-1, len(d.buf)); k > 0; k-- {
					if bytes.HasPrefix(pasteEnd, d.buf[len(d.buf)-k:]) {
						keep = k
						break
					}
				}
				d.paste = append(d.paste, d.buf[:len(d.buf)-keep]...)
				d.buf = d.buf[len(d.buf)-keep:]
				return out
			}
			d.paste = append(d.paste, d.buf[:i]...)
			d.buf = d.buf[i+len(pasteEnd):]
			text := strings.ReplaceAll(string(d.paste), "\r\n", "\n")
			out = append(out, Paste(strings.ReplaceAll(text, "\r", "\n")))
			d.inPaste, d.paste = false, nil
			continue
		}
		if bytes.HasPrefix(d.buf, pasteStart) {
			d.buf = d.buf[len(pasteStart):]
			d.inPaste = true
			continue
		}
		ev, n := decodeKey(d.buf, final)
		if n == 0 {
			break // need more input
		}
		d.buf = d.buf[n:]
		if ev.Name != "" {
			out = append(out, ev)
		}
	}
	if len(d.buf) == 0 {
		d.buf = d.buf[:0:0] // don't hold on to a large paste buffer
	}
	return out
}

// decodeKey decodes one key from b. It returns n == 0 if b holds an
// incomplete sequence and more input may follow.
func decodeKey(b []byte, final bool) (Key, int) {
	c := b[0]
	if c == 0x1b {
		if len(b) == 1 {
			if final {
				return Key{Name: "esc"}, 1
			}
			return Key{}, 0
		}
		switch b[1] {
		case '[':
			return decodeCSI(b, final)
		case 'O':
			if len(b) < 3 {
				if final {
					return Key{Name: "alt+O", Text: ""}, 2
				}
				return Key{}, 0
			}
			if name := ss3Key(b[2]); name != "" {
				return Key{Name: name}, 3
			}
			return Key{Name: "unknown"}, 3
		case 0x1b:
			return Key{Name: "esc"}, 1
		}
		if c := b[1]; c < 0x20 && c != '\r' {
			// Escape and then a control key, typed quickly.
			return Key{Name: "esc"}, 1
		}
		// Escape followed by a key is that key with Alt.
		k, n := decodeKey(b[1:], final)
		if n == 0 {
			return Key{}, 0
		}
		if k.Name == "" || strings.HasPrefix(k.Name, "alt+") {
			return k, n + 1
		}
		return Key{Name: "alt+" + k.Name}, n + 1
	}
	if c < 0x20 || c == 0x7f {
		return Key{Name: controlName(c)}, 1
	}
	if !utf8.FullRune(b) {
		if final {
			return Key{Name: "unknown"}, len(b)
		}
		return Key{}, 0
	}
	r, size := utf8.DecodeRune(b)
	if r == utf8.RuneError && size <= 1 {
		return Key{Name: "unknown"}, 1
	}
	s := string(b[:size])
	if r == ' ' {
		return Key{Name: "space", Text: " "}, 1
	}
	return Key{Name: s, Text: s}, size
}

// The names are looked up with functions rather than in maps, which would be
// built whenever the shell starts.

// controlName returns the name of a control character.
func controlName(c byte) string {
	switch c {
	case 0:
		return "ctrl+space"
	case '\r':
		return "enter"
	case '\t':
		return "tab"
	case 0x1c:
		return `ctrl+\`
	case 0x1d:
		return "ctrl+]"
	case 0x1e:
		return "ctrl+^"
	case 0x1f:
		return "ctrl+_"
	case 0x7f:
		return "backspace"
	}
	return "ctrl+" + string(rune('a'+c-1))
}

// ss3Key names the key which sends ESC O c.
func ss3Key(c byte) string {
	if c == 'M' {
		return "enter"
	}
	if c == 'Z' {
		return ""
	}
	return csiFinalKey(c)
}

// csiFinalKey names the key whose sequence ends with c.
func csiFinalKey(c byte) string {
	switch c {
	case 'A':
		return "up"
	case 'B':
		return "down"
	case 'C':
		return "right"
	case 'D':
		return "left"
	case 'H':
		return "home"
	case 'F':
		return "end"
	case 'P':
		return "f1"
	case 'Q':
		return "f2"
	case 'R':
		return "f3"
	case 'S':
		return "f4"
	case 'Z':
		return "shift+tab"
	}
	return ""
}

// csiTildeKeys names the keys which send ESC [ number ~.
var csiTildeKeys = [...]string{
	1: "home", 2: "insert", 3: "delete", 4: "end", 5: "pgup", 6: "pgdown",
	7: "home", 8: "end", 15: "f5", 17: "f6", 18: "f7", 19: "f8", 20: "f9",
	21: "f10", 23: "f11", 24: "f12",
}

func decodeCSI(b []byte, final bool) (Key, int) {
	i := 2
	for i < len(b) && b[i] >= 0x20 && b[i] <= 0x3f {
		i++
	}
	if i >= len(b) {
		if final {
			return Key{Name: "alt+["}, 2
		}
		return Key{}, 0
	}
	fin := b[i]
	n := i + 1
	if fin < 0x40 || fin > 0x7e {
		return Key{Name: "unknown"}, n
	}
	params := strings.Split(string(b[2:i]), ";")
	num := func(k int) int {
		if k >= len(params) {
			return 0
		}
		v, _ := strconv.Atoi(params[k])
		return v
	}
	var name string
	switch fin {
	case '~':
		if code := num(0); code >= 0 && code < len(csiTildeKeys) {
			name = csiTildeKeys[code]
		}
	case 'u': // fixterms/kitty: CSI codepoint ; modifiers u
		code := num(0)
		switch code {
		case 13:
			name = "enter"
		case 9:
			name = "tab"
		case 27:
			name = "esc"
		case 127:
			name = "backspace"
		default:
			if code > 0 {
				name = string(rune(code))
			}
		}
	default:
		name = csiFinalKey(fin)
	}
	if name == "" {
		return Key{Name: "unknown"}, n
	}
	if mod := num(1) - 1; mod > 0 {
		prefix := ""
		if mod&4 != 0 {
			prefix += "ctrl+"
		}
		if mod&2 != 0 {
			prefix += "alt+"
		}
		if mod&1 != 0 && name != "shift+tab" {
			prefix += "shift+"
		}
		name = prefix + name
	}
	return Key{Name: name}, n
}
