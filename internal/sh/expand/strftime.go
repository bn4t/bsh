// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package expand

import (
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// time formats an argument for %(layout)T: seconds since the epoch, or -1 for
// now, like without an argument, or -2 for when the shell started.
func (p *Printf) time(layout, arg string, exists bool) string {
	n := int64(-1)
	if exists {
		n = p.signed(arg)
	}
	var t time.Time
	switch {
	case n == -1:
		t = time.Now()
	case n == -2 && !p.Start.IsZero():
		t = p.Start
	default:
		t = time.Unix(n, 0)
	}
	if layout == "" {
		layout = "%X" // like bash
	}
	return Strftime(layout, t.In(location(p.Env)))
}

// location returns the time zone of the shell's TZ variable.
func location(env Environ) *time.Location {
	vr := env.Get("TZ")
	tz, set := vr.String(), vr.IsSet() && vr.Exported
	if old, oldSet := os.LookupEnv("TZ"); set == oldSet && (!set || tz == old) {
		return time.Local // which Go took from there
	}
	if !set {
		tz = ":/etc/localtime"
	}
	if loc, ok := locations.Load(tz); ok {
		return loc.(*time.Location)
	}
	loc := loadLocation(strings.TrimPrefix(tz, ":"))
	locations.Store(tz, loc)
	return loc
}

var locations sync.Map // from TZ to *[time.Location]

func loadLocation(tz string) *time.Location {
	if strings.HasPrefix(tz, "/") {
		if data, err := os.ReadFile(tz); err == nil {
			if loc, err := time.LoadLocationFromTZData("Local", data); err == nil {
				return loc
			}
		}
		return time.UTC
	}
	if loc, err := time.LoadLocation(tz); err == nil {
		return loc
	}
	// Rules like EST5EDT,M3.2.0,M11.1.0, which Go only knows as the end of a
	// time zone file: here one with a single zone and no changes.
	const counts = "\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x04"
	file := "TZif2" + strings.Repeat("\x00", 15) + counts + "\x00\x00\x00\x00\x00\x00UTC\x00"
	if loc, err := time.LoadLocationFromTZData(tz, []byte(file+file+"\n"+tz+"\n")); err == nil {
		return loc
	}
	return time.UTC
}

// Strftime formats t like C's strftime.
func Strftime(layout string, t time.Time) string {
	var b []byte
	// num adds a number padded to a width.
	num := func(n, width int, pad byte, flag byte) {
		switch flag {
		case '-':
			width = 0
		case '_':
			pad = ' '
		case '0':
			pad = '0'
		}
		s := strconv.Itoa(n)
		b = append(appendRepeat(b, pad, width-len(s)), s...)
	}
	for i := 0; i < len(layout); i++ {
		if layout[i] != '%' || i+1 == len(layout) {
			b = append(b, layout[i])
			continue
		}
		start := i
		i++
		flag := byte(0)
		if strings.IndexByte("-_0^#", layout[i]) >= 0 && i+1 < len(layout) {
			flag = layout[i]
			i++
		}
		if (layout[i] == 'E' || layout[i] == 'O') && i+1 < len(layout) {
			i++ // alternative formats, which most locales have none of
		}
		text := len(b)
		switch layout[i] {
		case 'a':
			b = t.AppendFormat(b, "Mon")
		case 'A':
			b = t.AppendFormat(b, "Monday")
		case 'b', 'h':
			b = t.AppendFormat(b, "Jan")
		case 'B':
			b = t.AppendFormat(b, "January")
		case 'c':
			b = t.AppendFormat(b, "Mon Jan _2 15:04:05 2006")
		case 'C':
			num(t.Year()/100, 2, '0', flag)
		case 'd':
			num(t.Day(), 2, '0', flag)
		case 'D', 'x':
			b = t.AppendFormat(b, "01/02/06")
		case 'e':
			num(t.Day(), 2, ' ', flag)
		case 'F':
			b = t.AppendFormat(b, "2006-01-02")
		case 'g':
			year, _ := t.ISOWeek()
			num(year%100, 2, '0', flag)
		case 'G':
			year, _ := t.ISOWeek()
			num(year, 4, '0', flag)
		case 'H':
			num(t.Hour(), 2, '0', flag)
		case 'I':
			num((t.Hour()+11)%12+1, 2, '0', flag)
		case 'j':
			num(t.YearDay(), 3, '0', flag)
		case 'k':
			num(t.Hour(), 2, ' ', flag)
		case 'l':
			num((t.Hour()+11)%12+1, 2, ' ', flag)
		case 'm':
			num(int(t.Month()), 2, '0', flag)
		case 'M':
			num(t.Minute(), 2, '0', flag)
		case 'n':
			b = append(b, '\n')
		case 'p':
			b = t.AppendFormat(b, "PM")
		case 'P':
			b = t.AppendFormat(b, "pm")
		case 'r':
			b = t.AppendFormat(b, "03:04:05 PM")
		case 'R':
			b = t.AppendFormat(b, "15:04")
		case 's':
			b = strconv.AppendInt(b, t.Unix(), 10)
		case 'S':
			num(t.Second(), 2, '0', flag)
		case 't':
			b = append(b, '\t')
		case 'T', 'X':
			b = t.AppendFormat(b, "15:04:05")
		case 'u':
			num((int(t.Weekday())+6)%7+1, 1, '0', flag)
		case 'U': // weeks start on Sunday
			num((t.YearDay()+6-int(t.Weekday()))/7, 2, '0', flag)
		case 'V':
			_, week := t.ISOWeek()
			num(week, 2, '0', flag)
		case 'w':
			num(int(t.Weekday()), 1, '0', flag)
		case 'W': // weeks start on Monday
			num((t.YearDay()+6-(int(t.Weekday())+6)%7)/7, 2, '0', flag)
		case 'y':
			num(t.Year()%100, 2, '0', flag)
		case 'Y':
			num(t.Year(), 4, '0', flag)
		case 'z':
			b = t.AppendFormat(b, "-0700")
		case 'Z':
			b = t.AppendFormat(b, "MST")
		case '%':
			b = append(b, '%')
		default:
			b = append(b, layout[start:i+1]...)
		}
		if flag == '^' || flag == '#' {
			b = append(b[:text], strings.ToUpper(string(b[text:]))...)
		}
	}
	return string(b)
}
