package shell

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/term"
	"mvdan.cc/sh/v3/interp"

	"github.com/bn4t/bsh/internal/history"
)

const historyBuiltinName = "__bsh_history"

// builtinMiddleware adds bsh's own builtins in front of running programs.
func (sh *Shell) builtinMiddleware(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
	return func(ctx context.Context, args []string) error {
		switch args[0] {
		case historyBuiltinName:
			hc := interp.HandlerCtx(ctx)
			return sh.historyBuiltin(ctx, hc.Stdout, hc.Stderr, hc.Dir, args[1:])
		}
		hc := interp.HandlerCtx(ctx)
		if _, err := interp.LookPathDir(hc.Dir, hc.Env, args[0]); err != nil {
			if strings.Contains(args[0], "/") {
				fmt.Fprintf(hc.Stderr, "bsh: %s: No such file or directory\n", args[0])
			} else {
				fmt.Fprintf(hc.Stderr, "bsh: %s: command not found\n", args[0])
			}
			return interp.ExitStatus(127)
		}
		return next(ctx, args)
	}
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
       history path                       print the database location`

type histStyles struct {
	id, date, fail, dir lipgloss.Style
}

func newHistStyles(w io.Writer) histStyles {
	f, ok := w.(*os.File)
	if !ok || !term.IsTerminal(f.Fd()) {
		return histStyles{}
	}
	return histStyles{
		id:   lipgloss.NewStyle().Foreground(lipgloss.Color("8")),
		date: lipgloss.NewStyle().Foreground(lipgloss.Color("6")),
		fail: lipgloss.NewStyle().Foreground(lipgloss.Color("1")),
		dir:  lipgloss.NewStyle().Foreground(lipgloss.Color("4")),
	}
}

func (sh *Shell) historyBuiltin(ctx context.Context, stdout, stderr io.Writer, cwd string, args []string) error {
	if sh.hist == nil && sh.opts.HistoryPath != "-" {
		// Non-interactive shells don't record history, but can query it,
		// e.g. bsh -c 'history search docker'.
		path := sh.opts.HistoryPath
		if path == "" {
			path = history.DefaultPath()
		}
		if h, err := history.Open(path); err == nil {
			sh.hist = h
		}
	}
	if sh.hist == nil {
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
		p := sh.opts.HistoryPath
		if p == "" {
			p = history.DefaultPath()
		}
		fmt.Fprintln(stdout, p)
		return nil
	case sub == "-h" || sub == "--help" || sub == "help":
		fmt.Fprintln(stdout, historyUsage)
		return nil
	default:
		fmt.Fprintf(stderr, "history: unknown command %q\n%s\n", sub, historyUsage)
		return interp.ExitStatus(2)
	}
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
