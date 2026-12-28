package shell

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/interp"

	"github.com/bn4t/bsh/internal/history"
	"github.com/bn4t/bsh/internal/term"
)

// errorsCtx returns the handler context of a builtin, with its Stderr
// starting each message like the interpreter's errors, such as
// "script.sh: line 3: ".
func errorsCtx(ctx context.Context) interp.HandlerContext {
	hc := interp.HandlerCtx(ctx)
	if prefix := hc.ErrorPrefix(); prefix != "" {
		hc.Stderr = prefixWriter{hc.Stderr, prefix}
	}
	return hc
}

// prefixWriter writes a prefix before each message, which fmt.Fprintf
// and the like write at once.
type prefixWriter struct {
	w      io.Writer
	prefix string
}

func (p prefixWriter) Write(b []byte) (int, error) {
	if _, err := io.WriteString(p.w, p.prefix); err != nil {
		return 0, err
	}
	return p.w.Write(b)
}

// historyHandler implements the history builtin.
func (sh *Shell) historyHandler(ctx context.Context, args []string) error {
	hc := errorsCtx(ctx)
	return sh.historyBuiltin(ctx, hc.Stdout, hc.Stderr, hc.Dir, args[1:])
}

const historyUsage = `usage: history [N]                       show the last N commands (default 25)
       history search [flags] TERMS...    search history (all terms must match)
           -d, --cwd       only commands run in the current directory
           -s, --session   only commands from this shell session
           --failed        only commands that failed
           --success       only commands that succeeded
           -n N            show at most N results (default 50)
           -u, --unique    collapse repeated commands
           -r, --raw       print only the commands
       history delete ID...               delete entries by id
       history forget                     delete every entry of the last command
       history import [--format bash|zsh] [FILE...]
                                          import ~/.bash_history and ~/.zsh_history
       history stats                      summary and most used programs
       history path                       print where the history is`

type histStyles struct {
	id, date, fail, dir term.Style
}

func newHistStyles(w io.Writer) histStyles {
	f, ok := w.(*os.File)
	if !ok || !term.IsTerminal(f.Fd()) {
		return histStyles{}
	}
	return histStyles{
		id:   term.Gray,
		date: term.Cyan,
		fail: term.Red,
		dir:  term.Blue,
	}
}

// openHistory opens the history for a builtin to query, even in a
// non-interactive shell, which doesn't record history, as in
// bsh -c 'history search docker'. It reports whether there is one.
func (sh *Shell) openHistory() bool {
	if sh.hist == nil && sh.opts.HistoryPath != "-" {
		path := sh.opts.HistoryPath
		if path == "" {
			path = history.DefaultPath()
		}
		if h, err := history.Open(path); err == nil {
			sh.hist = h
		}
	}
	return sh.hist != nil
}

func (sh *Shell) historyBuiltin(ctx context.Context, stdout, stderr io.Writer, cwd string, args []string) error {
	if len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' && strings.Trim(args[0][1:], "anrw") == "" {
		// Bash needs these to share its history between shells, such as in
		// PROMPT_COMMAND, which bsh always does.
		return nil
	}
	if !sh.openHistory() {
		fmt.Fprintln(stderr, "history: history is not enabled in this shell")
		return interp.ExitStatus(1)
	}
	sub := ""
	if len(args) > 0 {
		sub = args[0]
	}
	st := newHistStyles(stdout)
	switch {
	case sub == "":
		return sh.printHistory(ctx, stdout, st, history.Query{Limit: 25}, false)
	case isNumber(sub):
		n, _ := strconv.Atoi(sub)
		return sh.printHistory(ctx, stdout, st, history.Query{Limit: n}, false)
	case sub == "search" || sub == "s":
		return sh.historySearch(ctx, stdout, stderr, cwd, st, args[1:])
	case sub == "delete" || sub == "rm":
		var ids []int64
		for _, a := range args[1:] {
			id, err := strconv.ParseInt(a, 10, 64)
			if err != nil {
				fmt.Fprintf(stderr, "history: delete: invalid id %q\n", a)
				return interp.ExitStatus(2)
			}
			ids = append(ids, id)
		}
		n, err := sh.hist.Delete(ctx, ids...)
		if err != nil {
			fmt.Fprintf(stderr, "history: %v\n", err)
			return interp.ExitStatus(1)
		}
		fmt.Fprintf(stdout, "deleted %d entr%s\n", n, plural(n, "y", "ies"))
		return nil
	case sub == "forget":
		// The "last command" is the one before this `history forget`.
		res, err := sh.hist.Search(ctx, history.Query{Scope: history.ScopeSession, Session: sh.hist.Session, Limit: 1})
		if err != nil || len(res) == 0 {
			fmt.Fprintln(stderr, "history: forget: nothing to forget")
			return interp.ExitStatus(1)
		}
		n, err := sh.hist.DeleteCommand(ctx, res[0].Command)
		if err != nil {
			fmt.Fprintf(stderr, "history: %v\n", err)
			return interp.ExitStatus(1)
		}
		fmt.Fprintf(stdout, "forgot %q (%d entr%s)\n", res[0].Command, n, plural(n, "y", "ies"))
		return nil
	case sub == "import":
		return sh.historyImport(ctx, stdout, stderr, args[1:])
	case sub == "stats":
		s, err := sh.hist.Stats(ctx, 10)
		if err != nil {
			fmt.Fprintf(stderr, "history: %v\n", err)
			return interp.ExitStatus(1)
		}
		fmt.Fprintf(stdout, "commands:  %d (%d distinct)\n", s.Total, s.Distinct)
		fmt.Fprintf(stdout, "sessions:  %d\n", s.Sessions)
		fmt.Fprintf(stdout, "failed:    %d\n", s.Failed)
		if !s.First.IsZero() {
			fmt.Fprintf(stdout, "since:     %s\n", s.First.Format("2006-01-02"))
		}
		if len(s.Top) > 0 {
			fmt.Fprintln(stdout, "\ntop programs:")
			for _, c := range s.Top {
				fmt.Fprintf(stdout, "  %6d  %s\n", c.Count, c.Command)
			}
		}
		return nil
	case sub == "path":
		fmt.Fprintln(stdout, sh.hist.Path())
		return nil
	case sub == "-h" || sub == "--help" || sub == "help":
		fmt.Fprintln(stdout, historyUsage)
		return nil
	default:
		fmt.Fprintf(stderr, "history: unknown command %q\n%s\n", sub, historyUsage)
		return interp.ExitStatus(2)
	}
}

const fcUsage = "fc: usage: fc [-e ename] [-lnr] [first] [last] or fc -s [pat=rep] [command]"

// fcHandler implements bash's fc builtin over bsh's history, whose entries
// are numbered as in history and !n: fc -l lists commands, fc -s runs one
// again, and fc alone edits commands in $FCEDIT or $EDITOR, then runs them.
// Like bash, a command fc runs takes its place in history.
func (sh *Shell) fcHandler(ctx context.Context, args []string) error {
	hc := interp.HandlerCtx(ctx)
	errs := errorsCtx(ctx).Stderr
	fail := func(code int, format string, a ...any) error {
		fmt.Fprintf(errs, "fc: "+format+"\n", a...)
		return interp.ExitStatus(code)
	}
	var list, noNums, reverse, rerun bool
	editor := ""
	args = args[1:]
options:
	for len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' && !isNumber(args[0]) {
		opt := args[0]
		args = args[1:]
		if opt == "--" {
			break
		}
		for i := 1; i < len(opt); i++ {
			switch opt[i] {
			case 'l':
				list = true
			case 'n':
				noNums = true
			case 'r':
				reverse = true
			case 's':
				rerun = true
			case 'e':
				switch {
				case i+1 < len(opt):
					editor = opt[i+1:]
				case len(args) > 0:
					editor, args = args[0], args[1:]
				default:
					return fail(2, "-e: option requires an argument\n%s", fcUsage)
				}
				continue options
			default:
				return fail(2, "-%c: invalid option\n%s", opt[i], fcUsage)
			}
		}
	}
	if editor == "-" {
		rerun = true
	}
	if !sh.openHistory() {
		return fail(1, "history is not enabled in this shell")
	}
	recent, err := sh.hist.Search(ctx, history.Query{Limit: 5000}) // newest first
	if err != nil {
		return fail(1, "%v", err)
	}
	if len(recent) == 0 && list {
		return nil
	}
	// find returns the index in recent of the command a spec names: a
	// history number, a negative offset from the last command, or the
	// start of a command. A negative offset past the oldest command
	// clamps to it, as fc -l -16 lists fewer when there are fewer.
	find := func(spec string) (int, bool) {
		n, err := strconv.ParseInt(spec, 10, 64)
		switch {
		case err != nil:
			for i, e := range recent {
				if strings.HasPrefix(e.Command, spec) {
					return i, true
				}
			}
			return 0, false
		case n <= 0:
			return min(int(max(-n, 1))-1, len(recent)-1), len(recent) > 0
		}
		for i, e := range recent {
			if e.ID == n {
				return i, true
			}
		}
		return 0, false
	}

	if rerun {
		var pat, rep string
		if len(args) > 0 && strings.Contains(args[0], "=") {
			pat, rep, _ = strings.Cut(args[0], "=")
			args = args[1:]
		}
		spec := "-1"
		if len(args) > 0 {
			spec = args[0]
		}
		i, ok := find(spec)
		if !ok {
			return fail(1, "no command found")
		}
		cmd := recent[i].Command
		if pat != "" {
			cmd = strings.ReplaceAll(cmd, pat, rep)
		}
		return sh.fcRun(ctx, hc, cmd)
	}

	first, last := "", ""
	if len(args) > 0 {
		first = args[0]
	}
	if len(args) > 1 {
		last = args[1]
	}
	switch {
	case list && first == "":
		first, last = "-16", "-1"
	case list && last == "":
		last = "-1"
	case first == "":
		first, last = "-1", "-1"
	case last == "":
		last = first
	}
	fi, ok1 := find(first)
	li, ok2 := find(last)
	if !ok1 || !ok2 {
		return fail(1, "history specification out of range")
	}
	// Oldest first, unless first is newer than last; -r reverses that.
	older, newer := max(fi, li), min(fi, li)
	var cmds []history.Entry
	for i := older; i >= newer; i-- {
		cmds = append(cmds, recent[i])
	}
	if (fi < li) != reverse {
		slices.Reverse(cmds)
	}
	if list {
		for _, e := range cmds {
			if noNums {
				fmt.Fprintf(hc.Stdout, "\t %s\n", e.Command)
			} else {
				fmt.Fprintf(hc.Stdout, "%d\t %s\n", e.ID, e.Command)
			}
		}
		return nil
	}

	// Edit the commands, then run what the editor saved.
	f, err := os.CreateTemp("", "bsh-fc-*.sh")
	if err != nil {
		return fail(1, "%v", err)
	}
	defer os.Remove(f.Name())
	for _, e := range cmds {
		fmt.Fprintln(f, e.Command)
	}
	if err := f.Close(); err != nil {
		return fail(1, "%v", err)
	}
	// Like bash, -e takes a command line, such as "sed -i s/a/b/".
	if editor == "" {
		editor = "${FCEDIT:-${EDITOR:-vi}}"
	}
	if err := hc.Builtin(ctx, []string{"eval", editor + " " + expand.ShellQuote(f.Name())}); err != nil {
		return err // like bash, a failed editor runs nothing
	}
	data, err := os.ReadFile(f.Name())
	if err != nil {
		return fail(1, "%v", err)
	}
	cmd := strings.TrimRight(string(data), "\n")
	if strings.TrimSpace(cmd) == "" {
		return nil
	}
	return sh.fcRun(ctx, hc, cmd)
}

// fcRun echoes and runs a command for fc, which records it in place of the
// fc command.
func (sh *Shell) fcRun(ctx context.Context, hc interp.HandlerContext, cmd string) error {
	fmt.Fprintln(hc.Stderr, cmd)
	sh.fcRan = cmd
	return hc.Builtin(ctx, []string{"eval", cmd})
}

func (sh *Shell) historySearch(ctx context.Context, stdout, stderr io.Writer, cwd string, st histStyles, args []string) error {
	var byCwd, bySession, failed, success, unique, raw bool
	limit := 50
	var terms []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "-d", "--cwd":
			byCwd = true
		case "-s", "--session":
			bySession = true
		case "--failed":
			failed = true
		case "--success":
			success = true
		case "-u", "--unique":
			unique = true
		case "-r", "--raw":
			raw = true
		case "-n", "--limit":
			if i+1 >= len(args) || !isNumber(args[i+1]) {
				fmt.Fprintln(stderr, "history search: -n needs a number")
				return interp.ExitStatus(2)
			}
			i++
			limit, _ = strconv.Atoi(args[i])
		case "--":
			terms = append(terms, args[i+1:]...)
			i = len(args)
		default:
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				fmt.Fprintf(stderr, "history search: unknown flag %s\n%s\n", a, historyUsage)
				return interp.ExitStatus(2)
			}
			terms = append(terms, a)
		}
	}
	q := history.Query{
		Text:    strings.Join(terms, " "),
		Cwd:     cwd,
		Session: sh.hist.Session,
		Limit:   limit,
		Dedupe:  unique,
	}
	switch {
	case byCwd:
		q.Scope = history.ScopeCwd
	case bySession:
		q.Scope = history.ScopeSession
	}
	switch {
	case failed:
		q.Status = -1
	case success:
		q.Status = 1
	}
	return sh.printHistory(ctx, stdout, st, q, raw)
}

func (sh *Shell) printHistory(ctx context.Context, w io.Writer, st histStyles, q history.Query, raw bool) error {
	res, err := sh.hist.Search(ctx, q)
	if err != nil {
		fmt.Fprintf(os.Stderr, "history: %v\n", err)
		return interp.ExitStatus(1)
	}
	if len(res) == 0 && q.Text != "" {
		return interp.ExitStatus(1)
	}
	// Print oldest first, like bash, so the newest is next to the prompt.
	for i := len(res) - 1; i >= 0; i-- {
		e := res[i]
		if raw {
			fmt.Fprintln(w, e.Command)
			continue
		}
		status := "  "
		if e.ExitCode != 0 {
			status = st.fail.Render(fmt.Sprintf("%-3d", e.ExitCode))
		} else {
			status = "   "
		}
		fmt.Fprintf(w, "%s  %s %s %s  %s\n",
			st.id.Render(fmt.Sprintf("%6d", e.ID)),
			st.date.Render(e.StartedAt.Format("2006-01-02 15:04")),
			st.dir.Render(fmt.Sprintf("%-8s", fmtDuration(e.Duration))),
			status,
			strings.ReplaceAll(e.Command, "\n", "\n"+strings.Repeat(" ", 40)))
	}
	return nil
}

func (sh *Shell) historyImport(ctx context.Context, stdout, stderr io.Writer, args []string) error {
	fs := flag.NewFlagSet("history import", flag.ContinueOnError)
	fs.SetOutput(stderr)
	format := fs.String("format", "", "bash or zsh (default: detect)")
	if err := fs.Parse(args); err != nil {
		return interp.ExitStatus(2)
	}
	files := fs.Args()
	if len(files) == 0 {
		home, _ := os.UserHomeDir()
		for _, f := range []string{".bash_history", ".zsh_history"} {
			p := filepath.Join(home, f)
			if _, err := os.Stat(p); err == nil {
				files = append(files, p)
			}
		}
		if hf := os.Getenv("HISTFILE"); hf != "" {
			if _, err := os.Stat(hf); err == nil && !contains(files, hf) {
				files = append(files, hf)
			}
		}
	}
	if len(files) == 0 {
		fmt.Fprintln(stderr, "history: import: no history files found")
		return interp.ExitStatus(1)
	}
	for _, f := range files {
		n, err := sh.hist.ImportFile(ctx, f, *format)
		if err != nil {
			if errors.Is(err, history.ErrUnknownFormat) {
				err = fmt.Errorf("unknown format %q", *format)
			}
			fmt.Fprintf(stderr, "history: import %s: %v\n", f, err)
			return interp.ExitStatus(1)
		}
		fmt.Fprintf(stdout, "imported %d commands from %s\n", n, f)
	}
	return nil
}

func fmtDuration(d time.Duration) string {
	switch {
	case d <= 0:
		return ""
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

func isNumber(s string) bool {
	_, err := strconv.Atoi(s)
	return err == nil
}

func plural(n int64, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}
