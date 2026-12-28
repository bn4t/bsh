package editor

import (
	"errors"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"unicode/utf8"

	"github.com/bn4t/bsh/internal/term"
)

// Run runs the interactive editor until the handler asks it to exit.
//
// The editor reads the terminal only while a line is being edited, like
// readline: keys typed while a command runs stay in the terminal's input
// queue, for the command itself or for the next prompt.
func Run(cfg Config, h Handler) error {
	t, err := newTerminal(os.Stdin, os.Stdout)
	if err != nil {
		return err
	}
	defer t.close()
	m := newModel(cfg)
	var cmds []cmd
	for {
		req, err := t.edit(m, cmds)
		if err != nil {
			return err
		}
		resp := h(req)
		if resp.Exit {
			return nil
		}
		cmds = m.next(resp.Next)
	}
}

type terminal struct {
	in, out *os.File
	fd      int

	dec       term.Decoder
	cursorRow int // the cursor's row within what was drawn last
	lastFrame string

	wakeR, wakeW int
	resized      atomic.Bool
	results      chan any
	winch        chan os.Signal
}

func newTerminal(in, out *os.File) (*terminal, error) {
	t := &terminal{in: in, out: out, fd: int(in.Fd()), results: make(chan any, 16)}
	var p [2]int
	if err := syscall.Pipe(p[:]); err != nil {
		return nil, err
	}
	t.wakeR, t.wakeW = p[0], p[1]
	_ = syscall.SetNonblock(t.wakeR, true)
	_ = syscall.SetNonblock(t.wakeW, true)
	t.winch = make(chan os.Signal, 1)
	signal.Notify(t.winch, syscall.SIGWINCH)
	go func() {
		for range t.winch {
			t.resized.Store(true)
			t.wake()
		}
	}()
	return t, nil
}

func (t *terminal) close() {
	signal.Stop(t.winch)
	close(t.winch)
	syscall.Close(t.wakeR)
	syscall.Close(t.wakeW)
}

// wake interrupts the poll in edit.
func (t *terminal) wake() { _, _ = syscall.Write(t.wakeW, []byte{0}) }

// start runs background work, delivering its result as an event.
func (t *terminal) start(c cmd) {
	go func() {
		t.results <- c()
		t.wake()
	}()
}

func (t *terminal) write(s string) { _, _ = t.out.WriteString(s) }

func (t *terminal) size() (int, int) {
	w, h, err := term.GetSize(t.out.Fd())
	if err != nil || w <= 0 {
		return 80, 24
	}
	return w, h
}

// edit edits one line, returning when it is accepted, abandoned or ends.
func (t *terminal) edit(m *model, cmds []cmd) (Request, error) {
	saved, err := term.MakeRaw(t.in.Fd())
	if err != nil {
		return Request{}, err
	}
	defer term.Restore(t.in.Fd(), saved)
	m.width, m.height = t.size()
	t.write("\x1b[?2004h") // bracketed paste
	defer t.write("\x1b[?2004l")
	t.freshLine(m.width)
	t.write(m.cfg.PromptStart)
	t.cursorRow, t.lastFrame = 0, ""
	for _, c := range cmds {
		t.start(c)
	}

	buf := make([]byte, 4096)
	dirty := true
	for m.done == nil {
		if dirty && !t.readable(0) {
			t.render(m, false)
			dirty = false
		}
		timeout := -1
		if t.dec.Pending() && !t.dec.InPaste() {
			timeout = 30 // a lone Escape: wait briefly for the rest of a sequence
		}
		fds := []term.PollFd{{Fd: int32(t.fd), Events: term.PollIn}, {Fd: int32(t.wakeR), Events: term.PollIn}}
		n, err := term.Poll(fds, timeout)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return Request{}, err
		}
		var evs []any
		if n == 0 {
			evs = t.dec.Flush()
		}
		if fds[1].Revents != 0 {
			var drain [64]byte
			for {
				if k, _ := syscall.Read(t.wakeR, drain[:]); k <= 0 {
					break
				}
			}
			if t.resized.Swap(false) {
				w, h := t.size()
				evs = append(evs, resizeMsg{w, h})
				// Repaint even if the frame is unchanged: terminals like
				// Ghostty erase a marked prompt (OSC 133) when they resize,
				// expecting the shell to draw it again, and a new tab is
				// resized right after the shell starts.
				t.lastFrame = ""
			}
		more:
			for {
				select {
				case r := <-t.results:
					evs = append(evs, r)
				default:
					break more
				}
			}
		}
		if fds[0].Revents != 0 {
			// Read a byte at a time, so that typeahead after an accepted
			// line stays queued in the terminal for the command; pastes
			// are read in bulk.
			size := 1
			if t.dec.InPaste() {
				size = len(buf)
			}
			k, err := syscall.Read(t.fd, buf[:size])
			if errors.Is(err, syscall.EINTR) || errors.Is(err, syscall.EAGAIN) {
				continue
			}
			if k <= 0 {
				// The terminal is gone.
				m.finish(Request{EOF: true}, "")
				break
			}
			if m.verbatim && buf[0] < utf8.RuneSelf {
				// Not a paste, which would turn \r into a newline.
				m.update(term.Key{Name: "unknown", Text: string(buf[:1])})
				dirty = true
			} else {
				evs = append(evs, t.dec.Feed(buf[:k])...)
			}
			m.verbatim = false
		}
		for _, ev := range evs {
			if c := m.update(ev); c != nil {
				t.start(c)
			}
			dirty = true
		}
		if m.wantExternal {
			m.wantExternal = false
			// Hand the terminal to the editor, then take it back.
			t.clear()
			t.write("\x1b[?2004l")
			_ = term.Restore(t.in.Fd(), saved)
			text, ok := m.cfg.EditExternal(m.text())
			if _, err := term.MakeRaw(t.in.Fd()); err != nil {
				return Request{}, err
			}
			t.write("\x1b[?2004h")
			t.freshLine(m.width)
			if ok {
				// Like bash, run what was edited.
				text = strings.TrimRight(text, "\n")
				m.setBuffer(text)
				if strings.TrimSpace(text) != "" {
					m.finish(Request{Line: text}, "")
				} else {
					m.edited()
				}
			}
			dirty = true
		}
		if m.clearScreen {
			m.clearScreen = false
			t.write("\x1b[H\x1b[2J")
			t.cursorRow, t.lastFrame = 0, ""
		}
	}
	t.render(m, true)
	req := *m.done
	return req, nil
}

// clear erases what was drawn, leaving the cursor where it started.
func (t *terminal) clear() {
	var b strings.Builder
	if t.cursorRow > 0 {
		b.WriteString("\x1b[" + strconv.Itoa(t.cursorRow) + "A")
	}
	b.WriteString("\r\x1b[J")
	t.write(b.String())
	t.cursorRow, t.lastFrame = 0, ""
}

// readable reports whether input is waiting, within timeout milliseconds.
func (t *terminal) readable(timeout int) bool {
	fds := []term.PollFd{{Fd: int32(t.fd), Events: term.PollIn}}
	n, _ := term.Poll(fds, timeout)
	return n > 0
}

// freshLine makes sure the prompt starts at the beginning of a line, like
// zsh's PROMPT_SP: if the last output didn't end with a newline, a marker
// is left after it and the prompt goes on the next line.
func (t *terminal) freshLine(width int) {
	t.write("\x1b[7m%\x1b[0m" + strings.Repeat(" ", max(width-1, 0)) + "\r\x1b[K")
}

// render draws the editor in place of what was drawn before. The final
// render leaves the accepted line and moves to a new line below it.
func (t *terminal) render(m *model, final bool) {
	frame, cx, cy := m.view(final)
	key := frame + "\x00" + strconv.Itoa(cx) + "," + strconv.Itoa(cy)
	if !final && key == t.lastFrame {
		return
	}
	t.lastFrame = key
	var b strings.Builder
	b.WriteString("\x1b[?2026h\x1b[?25l") // synchronized update, hide cursor
	if t.cursorRow > 0 {
		b.WriteString("\x1b[" + strconv.Itoa(t.cursorRow) + "A")
	}
	b.WriteString("\r\x1b[J")
	b.WriteString(strings.ReplaceAll(frame, "\n", "\r\n"))
	if final {
		b.WriteString("\r\n")
		t.cursorRow = 0
	} else {
		rows := strings.Count(frame, "\n") + 1
		if up := rows - 1 - cy; up > 0 {
			b.WriteString("\x1b[" + strconv.Itoa(up) + "A")
		}
		b.WriteString("\r")
		if cx > 0 {
			b.WriteString("\x1b[" + strconv.Itoa(cx) + "C")
		}
		t.cursorRow = cy
	}
	b.WriteString("\x1b[?25h\x1b[?2026l")
	t.write(b.String())
}
