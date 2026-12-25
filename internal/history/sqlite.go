package history

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"os"
	"time"
)

// This file reads the SQLite database in which older versions of bsh kept the
// history. It only knows as much of SQLite's file format as that takes; see
// https://www.sqlite.org/fileformat.html.

const sqliteMagic = "SQLite format 3\x00"

func isSQLite(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var b [len(sqliteMagic)]byte
	_, err = io.ReadFull(f, b[:])
	return err == nil && string(b[:]) == sqliteMagic
}

// importLegacy adds entries of the SQLite database at path which were not
// imported yet: all of them at first, and later any which a shell of an older
// version, which was still running, added in the meantime.
//
// The stamp in the log's header tells if there may be any without having to
// read either file.
func (s *Store) importLegacy(path string) error {
	stamp := sqliteStamp(path)
	if s.log.stamp() == stamp {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.locked(func() error {
		stamp := sqliteStamp(path) // before reading it
		entries, err := readSQLite(path)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		// Keep the ids if possible.
		keep := len(s.table.rows) == 0
		next, last := s.table.next, s.imported
		var payload []byte
		for i := range entries {
			e := &entries[i]
			if e.ID <= s.imported {
				continue
			}
			last = max(last, e.ID)
			id := next
			if keep {
				id = max(id, e.ID)
			}
			payload = appendEntry(payload, id, e)
			next = id + 1
		}
		if len(payload) > 0 {
			if err := s.write(appendState(payload, next, last)); err != nil {
				return err
			}
		}
		return s.log.setStamp(stamp)
	})
}

// sqliteStamp returns a number which changes whenever the database does.
func sqliteStamp(path string) uint64 {
	h := fnv.New64a()
	for _, p := range []string{path, path + "-wal"} {
		if info, err := os.Stat(p); err == nil {
			fmt.Fprintln(h, info.Size(), info.ModTime().UnixNano())
		}
	}
	return h.Sum64() | 1 // unlike that of a new log
}

// sqliteDB is a snapshot of a database.
type sqliteDB struct {
	file     []byte
	wal      map[uint32][]byte // newer versions of pages
	pageSize int
	usable   int // part of each page which is not reserved
}

var errSQLite = errors.New("malformed SQLite database")

// readSQLite returns all entries in the database, by id.
func readSQLite(path string) (entries []Entry, err error) {
	// Rather than taking part in SQLite's locking, make sure that nothing
	// changed while reading. This is likely the first time already.
	var file, wal []byte
	for try := 0; ; try++ {
		stamp := sqliteStamp(path)
		if wal, err = os.ReadFile(path + "-wal"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if file, err = os.ReadFile(path); err != nil {
			return nil, err
		}
		if sqliteStamp(path) == stamp {
			break
		}
		if try == 20 {
			return nil, errors.New("the SQLite database keeps changing")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Anything malformed leads to indexes out of range.
	defer func() {
		if r := recover(); r != nil {
			entries, err = nil, errSQLite
		}
	}()
	if string(file[:len(sqliteMagic)]) != sqliteMagic {
		return nil, errSQLite
	}
	db := &sqliteDB{file: file, pageSize: int(binary.BigEndian.Uint16(file[16:]))}
	if db.pageSize == 1 {
		db.pageSize = 1 << 16
	}
	db.usable = db.pageSize - int(file[20])
	if db.pageSize < 512 || db.usable < 480 {
		return nil, errSQLite
	}
	db.readWAL(wal)
	if enc := binary.BigEndian.Uint32(db.page(1)[56:]); enc > 1 {
		return nil, errors.New("the SQLite database is not in UTF-8")
	}

	root := int64(0)
	err = db.table(1, 0, func(_ int64, cols []sqliteValue) {
		if cols[0].str == "table" && cols[1].str == "history" {
			root = cols[3].num
		}
	})
	if err != nil || root == 0 {
		return nil, err // no table means no entries
	}
	err = db.table(uint32(root), 0, func(id int64, cols []sqliteValue) {
		entries = append(entries, Entry{
			ID:        id,
			Command:   cols[1].str,
			Cwd:       cols[2].str,
			ExitCode:  int(cols[3].num),
			StartedAt: time.UnixMilli(cols[4].num),
			Duration:  time.Duration(cols[5].num) * time.Millisecond,
			Session:   cols[6].str,
			Hostname:  cols[7].str,
		})
	})
	return entries, err
}

// readWAL finds the pages of finished transactions in the write-ahead log,
// which were not copied to the database yet.
func (db *sqliteDB) readWAL(wal []byte) {
	const headerSize, frameHeaderSize = 32, 24
	if len(wal) < headerSize {
		return
	}
	var order binary.ByteOrder = binary.LittleEndian
	switch binary.BigEndian.Uint32(wal) {
	case 0x377f0682:
	case 0x377f0683:
		order = binary.BigEndian
	default:
		return
	}
	if int(binary.BigEndian.Uint32(wal[8:])) != db.pageSize {
		return
	}
	var s0, s1 uint32
	checksum := func(b []byte) {
		for ; len(b) >= 8; b = b[8:] {
			s0 += order.Uint32(b) + s1
			s1 += order.Uint32(b[4:]) + s0
		}
	}
	valid := func(b []byte) bool {
		return binary.BigEndian.Uint32(b) == s0 && binary.BigEndian.Uint32(b[4:]) == s1
	}
	checksum(wal[:24])
	if !valid(wal[24:]) {
		return
	}
	salts := string(wal[16:24])
	db.wal = map[uint32][]byte{}
	pending := map[uint32][]byte{}
	for b := wal[headerSize:]; len(b) >= frameHeaderSize+db.pageSize; b = b[frameHeaderSize+db.pageSize:] {
		page := b[frameHeaderSize : frameHeaderSize+db.pageSize]
		checksum(b[:8])
		checksum(page)
		if string(b[8:16]) != salts || !valid(b[16:]) {
			return
		}
		pending[binary.BigEndian.Uint32(b)] = page
		if binary.BigEndian.Uint32(b[4:]) != 0 { // the end of a transaction
			for n, page := range pending {
				db.wal[n] = page
			}
			clear(pending)
		}
	}
}

func (db *sqliteDB) page(n uint32) []byte {
	if page, ok := db.wal[n]; ok {
		return page
	}
	return db.file[(int(n)-1)*db.pageSize : int(n)*db.pageSize]
}

// sqliteValue is an integer or a string.
type sqliteValue struct {
	num int64
	str string
}

// table calls fn for each row in the table whose root is the given page.
func (db *sqliteDB) table(n uint32, depth int, fn func(id int64, cols []sqliteValue)) error {
	if depth > 40 {
		return errSQLite // pages which refer to each other
	}
	page := db.page(n)
	header := page
	if n == 1 {
		header = page[100:] // follows the header of the database
	}
	cells := int(binary.BigEndian.Uint16(header[3:]))
	switch header[0] {
	case 0x05: // has other pages below it
		for i := range cells {
			cell := page[binary.BigEndian.Uint16(header[12+2*i:]):]
			if err := db.table(binary.BigEndian.Uint32(cell), depth+1, fn); err != nil {
				return err
			}
		}
		return db.table(binary.BigEndian.Uint32(header[8:]), depth+1, fn)
	case 0x0d: // has rows
		for i := range cells {
			cell := page[binary.BigEndian.Uint16(header[8+2*i:]):]
			size, cell := sqliteVarint(cell)
			id, cell := sqliteVarint(cell)
			fn(id, sqliteRecord(db.payload(cell, int(size))))
		}
		return nil
	}
	return errSQLite
}

// payload returns a row's data, which continues on other pages if it's long.
func (db *sqliteDB) payload(cell []byte, size int) []byte {
	if size < 0 || size > math.MaxInt32 {
		panic(errSQLite)
	}
	if size <= db.usable-35 {
		return cell[:size]
	}
	least := (db.usable-12)*32/255 - 23
	local := least + (size-least)%(db.usable-4)
	if local > db.usable-35 {
		local = least
	}
	data := append([]byte(nil), cell[:local]...)
	for next := binary.BigEndian.Uint32(cell[local:]); len(data) < size; {
		page := db.page(next)
		next = binary.BigEndian.Uint32(page)
		data = append(data, page[4:4+min(size-len(data), db.usable-4)]...)
	}
	return data
}

// sqliteRecord decodes the columns of a row.
func sqliteRecord(b []byte) []sqliteValue {
	size, types := sqliteVarint(b)
	types = types[:int(size)-(len(b)-len(types))]
	data := b[size:]
	var cols []sqliteValue
	for len(types) > 0 {
		var typ int64
		typ, types = sqliteVarint(types)
		var v sqliteValue
		n := 0
		switch {
		case typ == 8 || typ == 9:
			v.num = typ - 8
		case typ >= 1 && typ <= 6:
			n = [...]int{0, 1, 2, 3, 4, 6, 8}[typ]
			v.num = int64(int8(data[0]))
			for _, c := range data[1:n] {
				v.num = v.num<<8 | int64(c)
			}
		case typ == 7:
			n = 8
			v.num = int64(math.Float64frombits(binary.BigEndian.Uint64(data)))
		case typ >= 12:
			n = int(typ-12) / 2
			v.str = string(data[:n])
		}
		data = data[n:]
		cols = append(cols, v)
	}
	return cols
}

// sqliteVarint decodes a number at the start of b, returning what follows it.
func sqliteVarint(b []byte) (int64, []byte) {
	n := uint64(0)
	for i := range 8 {
		n = n<<7 | uint64(b[i]&0x7f)
		if b[i] < 0x80 {
			return int64(n), b[i+1:]
		}
	}
	return int64(n<<8 | uint64(b[8])), b[9:]
}
