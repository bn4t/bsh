// Package term is bsh's own terminal layer: raw mode, terminal size, key
// decoding, styles and display widths. It depends only on golang.org/x/sys.
package term

import (
	"io"

	"golang.org/x/sys/unix"
)

// State is a saved terminal mode.
type State struct{ t unix.Termios }

// IsTerminal reports whether fd refers to a terminal.
func IsTerminal[FD ~int | ~uintptr](fd FD) bool {
	_, err := unix.IoctlGetTermios(int(fd), ioctlGetTermios)
	return err == nil
}

// GetState returns the current terminal mode.
func GetState(fd uintptr) (*State, error) {
	t, err := unix.IoctlGetTermios(int(fd), ioctlGetTermios)
	if err != nil {
		return nil, err
	}
	return &State{*t}, nil
}

// Restore sets a terminal mode saved earlier. Pending input is kept.
func Restore(fd uintptr, s *State) error {
	return unix.IoctlSetTermios(int(fd), ioctlSetTermios, &s.t)
}

// MakeRaw puts the terminal in the mode a line editor needs and returns the
// previous mode. Unlike a fully raw mode, output processing stays on, so
// that a newline printed by anything else still starts a new line.
func MakeRaw(fd uintptr) (*State, error) {
	old, err := GetState(fd)
	if err != nil {
		return nil, err
	}
	t := old.t
	t.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	t.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	t.Cflag &^= unix.CSIZE | unix.PARENB
	t.Cflag |= unix.CS8
	t.Cc[unix.VMIN] = 1
	t.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(int(fd), ioctlSetTermios, &t); err != nil {
		return nil, err
	}
	return old, nil
}

// GetSize returns the terminal's width and height in cells.
func GetSize(fd uintptr) (width, height int, err error) {
	ws, err := unix.IoctlGetWinsize(int(fd), unix.TIOCGWINSZ)
	if err != nil {
		return 0, 0, err
	}
	return int(ws.Col), int(ws.Row), nil
}

// ReadPassword reads a line from the terminal without echoing it, for
// read -s. The trailing newline is not included.
func ReadPassword[FD ~int | ~uintptr](fd FD) ([]byte, error) {
	old, err := GetState(uintptr(fd))
	if err != nil {
		return nil, err
	}
	t := old.t
	t.Lflag &^= unix.ECHO
	t.Lflag |= unix.ICANON | unix.ISIG
	t.Iflag |= unix.ICRNL
	if err := unix.IoctlSetTermios(int(fd), ioctlSetTermios, &t); err != nil {
		return nil, err
	}
	defer Restore(uintptr(fd), old)
	var line []byte
	var b [1]byte
	for {
		n, err := unix.Read(int(fd), b[:])
		if n == 1 {
			if b[0] == '\n' {
				return line, nil
			}
			line = append(line, b[0])
			continue
		}
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return line, err
		}
		if len(line) == 0 {
			return nil, io.EOF
		}
		return line, nil
	}
}
