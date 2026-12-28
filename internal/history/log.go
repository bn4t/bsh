package history

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// The history file is a log, which is only ever appended to, other than to
// delete entries. It starts with a header:
//
//	magic   8 bytes
//	stamp   8 bytes, see [Store.importLegacy]
//
// Frames follow, each written at once and holding any number of items, so
// that adding several entries is atomic:
//
//	size    4 bytes, little endian: the size of the payload
//	crc     4 bytes, little endian: CRC-32C of the payload
//	payload items, each starting with a byte for its kind
//
// Numbers in items are varints and strings are preceded by their length:
//
//	itemEntry  id, started and duration in milliseconds, exit code,
//	           session, hostname, directory, command
//	itemState  the lowest id for new entries, the last imported id
//
// A shell which is killed or a computer which loses power while writing may
// leave an incomplete frame at the end, which the size and checksum reveal.
// Readers ignore it, and the next writer replaces it.
//
// Shells hold a lock on the file while they write to it, but not to read.
// Deleting writes a new file and renames it into place, so that nothing is
// left of what was deleted, and so that other shells notice.

const (
	logMagic   = "bshlog1\n"
	headerSize = 16
	frameSize  = 8 // without the payload

	itemEntry = 1
	itemState = 2

	// maxFrame limits the size of a payload, as a sanity check.
	maxFrame = 1 << 30
	// readSize is how much is read at once.
	readSize = 1 << 20
	// rewriteFrame is about how large frames are in a rewritten file.
	rewriteFrame = 256 << 10

	lockTimeout = 5 * time.Second
)

var (
	// Most shells never need it, as only interactive ones use the history.
	crcTable = sync.OnceValue(func() *crc32.Table { return crc32.MakeTable(crc32.Castagnoli) })

	errNotLog = errors.New("not a bsh history file")
	errItem   = errors.New("malformed history item")
)

// logFile is an open history file.
type logFile struct {
	path string
	f    *os.File
	info os.FileInfo // of f, to notice when another file replaced it
	off  int64       // up to where it was read
}

func openLog(path string) (*logFile, error) {
	l := &logFile{path: path}
	if err := l.open(); err != nil {
		return nil, err
	}
	return l, nil
}

// open opens the file at the log's path, creating it if needed.
func (l *logFile) open() error {
	f, err := os.OpenFile(l.path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	if err := checkMagic(f); err != nil || !info.Mode().IsRegular() {
		if err == nil {
			err = errNotLog
		}
		f.Close()
		return fmt.Errorf("%s: %w", l.path, err)
	}
	if l.f != nil {
		l.f.Close()
	}
	l.f, l.info, l.off = f, info, headerSize
	return nil
}

// checkMagic checks that f starts like a history file, or is empty.
func checkMagic(f *os.File) error {
	var magic [len(logMagic)]byte
	if n, err := f.ReadAt(magic[:], 0); err != nil && err != io.EOF {
		return err
	} else if string(magic[:n]) != logMagic[:n] {
		return errNotLog
	}
	return nil
}

// replaced reports whether the path now refers to another file, or whether
// the file became shorter.
func (l *logFile) replaced() bool {
	info, err := os.Stat(l.path)
	return err != nil || !os.SameFile(info, l.info) || l.off > headerSize && info.Size() < l.off
}

// lock waits until no other shell is writing. The file may be another one
// afterwards, in which case it reports true.
func (l *logFile) lock() (reopened bool, err error) {
	for deadline := time.Now().Add(lockTimeout); ; {
		err := syscall.Flock(int(l.f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil, errors.Is(err, syscall.ENOTSUP), errors.Is(err, syscall.ENOLCK):
			// Some network file systems have no locks; go on without.
			if !l.replaced() {
				return reopened, l.init()
			}
			// Someone deleted entries just before we got the lock.
			l.unlock()
			if err := l.open(); err != nil {
				return true, err
			}
			reopened = true
		case errors.Is(err, syscall.EINTR):
		case errors.Is(err, syscall.EWOULDBLOCK):
			if time.Now().After(deadline) {
				return reopened, fmt.Errorf("%s is locked by another shell", l.path)
			}
			time.Sleep(time.Millisecond)
		default:
			return reopened, err
		}
	}
}

func (l *logFile) unlock() { _ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN) }

// init writes the header of a new file, with the lock held.
func (l *logFile) init() error {
	info, err := l.f.Stat()
	if err != nil || info.Size() >= headerSize {
		return err
	}
	var header [headerSize]byte
	copy(header[:], logMagic)
	_, err = l.f.WriteAt(header[:], 0)
	return err
}

// stamp returns the header's stamp, or zero.
func (l *logFile) stamp() uint64 {
	var b [8]byte
	if _, err := l.f.ReadAt(b[:], int64(len(logMagic))); err != nil {
		return 0
	}
	return binary.LittleEndian.Uint64(b[:])
}

func (l *logFile) setStamp(stamp uint64) error {
	_, err := l.f.WriteAt(binary.LittleEndian.AppendUint64(nil, stamp), int64(len(logMagic)))
	return err
}

// read calls fn for the payload of each new frame since the last call. If there
// is something to read, it first calls expect with the size.
func (l *logFile) read(expect func(size int), fn func(payload []byte) error) error {
	info, err := l.f.Stat()
	if err != nil || info.Size() <= l.off {
		return err
	}
	end := info.Size()
	expect(int(end - l.off))
	var mem, buf []byte // buf is the part of mem that starts at l.off
	for l.off < end {
		payload := frameAt(buf)
		if payload == nil && int64(len(buf)) < end-l.off {
			// Read on, reusing the memory: the history may be large.
			want := int64(readSize)
			if size := frameLen(buf); size > len(buf) {
				want = max(want, int64(size))
			} else if size > 0 {
				want = end - l.off // the frame is damaged; see below
			}
			want = min(want, end-l.off)
			if int64(len(mem)) < want {
				mem = make([]byte, want)
			}
			have := copy(mem, buf)
			n, err := l.f.ReadAt(mem[have:want], l.off+int64(have))
			if err != nil && err != io.EOF {
				return err
			}
			if buf = mem[:have+n]; n == 0 {
				end = l.off + int64(len(buf)) // the file became shorter
			}
			continue
		}
		if payload == nil {
			// Either the end is incomplete, or something damaged the file.
			// In the latter case, go on with the next intact frame.
			skip := 1
			for skip < len(buf) && frameAt(buf[skip:]) == nil {
				skip++
			}
			if skip >= len(buf) {
				return nil
			}
			buf = buf[skip:]
			l.off += int64(skip)
			continue
		}
		if err := fn(payload); err != nil {
			return err
		}
		buf = buf[frameSize+len(payload):]
		l.off += int64(frameSize + len(payload))
	}
	return nil
}

// frameLen returns how long the frame at the start of b says it is, or 0 if
// that isn't known yet.
func frameLen(b []byte) int {
	if len(b) <= frameSize {
		return 0
	}
	return frameSize + int(min(binary.LittleEndian.Uint32(b), maxFrame))
}

// frameAt returns the payload of the frame at the start of b, or nil if there
// is no intact one.
func frameAt(b []byte) []byte {
	if len(b) <= frameSize {
		return nil
	}
	size := binary.LittleEndian.Uint32(b)
	if size == 0 || size > maxFrame || int(size) > len(b)-frameSize {
		return nil
	}
	payload := b[frameSize : frameSize+int(size)]
	if kind := payload[0]; kind != itemEntry && kind != itemState {
		return nil
	}
	if crc32.Checksum(payload, crcTable()) != binary.LittleEndian.Uint32(b[4:]) {
		return nil
	}
	return payload
}

func appendFrame(b, payload []byte) []byte {
	b = binary.LittleEndian.AppendUint32(b, uint32(len(payload)))
	b = binary.LittleEndian.AppendUint32(b, crc32.Checksum(payload, crcTable()))
	return append(b, payload...)
}

// append adds a frame after everything read so far, which must be all there
// is, with the lock held.
func (l *logFile) append(payload []byte) error {
	if len(payload) > maxFrame {
		return errors.New("too large for the history")
	}
	// Remove what's left of a frame which wasn't written entirely.
	if info, err := l.f.Stat(); err != nil {
		return err
	} else if info.Size() > l.off {
		if err := l.f.Truncate(l.off); err != nil {
			return err
		}
	}
	frame := appendFrame(make([]byte, 0, frameSize+len(payload)), payload)
	if _, err := l.f.WriteAt(frame, l.off); err != nil {
		_ = l.f.Truncate(l.off)
		return err
	}
	l.off += int64(len(frame))
	return nil
}

// rewrite replaces the file by one with the given frames, with the lock held.
func (l *logFile) rewrite(frames []byte) error {
	f, err := os.CreateTemp(filepath.Dir(l.path), filepath.Base(l.path)+".tmp*") // mode 0600
	if err != nil {
		return err
	}
	fail := func(err error) error {
		f.Close()
		os.Remove(f.Name())
		return err
	}
	header := binary.LittleEndian.AppendUint64([]byte(logMagic), l.stamp())
	if _, err := f.Write(append(header, frames...)); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	info, err := f.Stat()
	if err != nil {
		return fail(err)
	}
	if err := os.Rename(f.Name(), l.path); err != nil {
		return fail(err)
	}
	l.f.Close() // and with it, the lock
	l.f, l.info, l.off = f, info, int64(headerSize+len(frames))
	return nil
}

// item is a decoded item of a frame. Its strings refer to the payload.
type item struct {
	kind              byte
	id                int64 // or the lowest one for new entries
	imported          int64
	started, duration int64
	exit              int64
	session, host     []byte
	cwd, cmd          []byte
}

func appendString(b []byte, s string) []byte {
	return append(binary.AppendUvarint(b, uint64(len(s))), s...)
}

func appendEntry(b []byte, id int64, e *Entry) []byte {
	b = append(b, itemEntry)
	b = binary.AppendVarint(b, id)
	b = binary.AppendVarint(b, e.StartedAt.UnixMilli())
	b = binary.AppendVarint(b, e.Duration.Milliseconds())
	b = binary.AppendVarint(b, int64(e.ExitCode))
	b = appendString(b, e.Session)
	b = appendString(b, e.Hostname)
	b = appendString(b, e.Cwd)
	return appendString(b, e.Command)
}

func appendState(b []byte, next, imported int64) []byte {
	b = append(b, itemState)
	b = binary.AppendVarint(b, next)
	return binary.AppendVarint(b, imported)
}

// next decodes the item at the start of b, returning what follows it.
func (it *item) next(b []byte) (rest []byte, err error) {
	ok := true
	num := func() int64 {
		n, size := binary.Varint(b)
		if size <= 0 {
			ok, b = false, nil
			return 0
		}
		b = b[size:]
		return n
	}
	str := func() []byte {
		n, size := binary.Uvarint(b)
		if size <= 0 || n > uint64(len(b)-size) {
			ok, b = false, nil
			return nil
		}
		s := b[size : size+int(n)]
		b = b[size+int(n):]
		return s
	}
	it.kind, b = b[0], b[1:]
	switch it.kind {
	case itemEntry:
		it.id, it.started, it.duration, it.exit = num(), num(), num(), num()
		it.session, it.host, it.cwd, it.cmd = str(), str(), str(), str()
	case itemState:
		it.id, it.imported = num(), num()
	default:
		ok = false
	}
	if !ok {
		return nil, errItem
	}
	return b, nil
}
