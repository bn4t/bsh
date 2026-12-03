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
			if name, ok := ss3Keys[b[2]]; ok {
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
		return Key{Name: controlNames[c]}, 1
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

var controlNames = func() [128]string {
	var n [128]string
	for c := byte(1); c <= 26; c++ {
		n[c] = "ctrl+" + string(rune('a'+c-1))
	}
	n[0] = "ctrl+space"
	n['\r'] = "enter"
	n['\t'] = "tab"
	n[0x1c] = `ctrl+\`
	n[0x1d] = "ctrl+]"
	n[0x1e] = "ctrl+^"
	n[0x1f] = "ctrl+_"
	n[0x7f] = "backspace"
	return n
}()

var ss3Keys = map[byte]string{
	'A': "up", 'B': "down", 'C': "right", 'D': "left", 'H': "home", 'F': "end",
	'P': "f1", 'Q': "f2", 'R': "f3", 'S': "f4", 'M': "enter",
}

var csiFinalKeys = map[byte]string{
	'A': "up", 'B': "down", 'C': "right", 'D': "left", 'H': "home", 'F': "end",
	'P': "f1", 'Q': "f2", 'R': "f3", 'S': "f4", 'Z': "shift+tab",
}

var csiTildeKeys = map[int]string{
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
		name = csiTildeKeys[num(0)]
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
		name = csiFinalKeys[fin]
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
