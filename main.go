// Command bsh is Ben's shell: a bash-compatible interactive shell with
// SQLite-backed, searchable history.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/bn4t/bsh/internal/term"

	"github.com/bn4t/bsh/internal/shell"
)

const usage = `usage: bsh [options] [script [args...]]
       bsh [options] -c command [name [args...]]

options:
  -c command     run command and exit
  -i             force an interactive shell
  -l, --login    act as a login shell (source /etc/profile and ~/.config/bsh/profile)
  -s             read commands from standard input
  --norc         don't read ~/.config/bsh/bshrc
  --rcfile FILE  read FILE instead of ~/.config/bsh/bshrc
  --nohistory    don't record or load history
  --version      print the version and exit
  -h, --help     show this help
`

func main() {
	os.Exit(run(os.Args))
}

func run(argv []string) int {
	opts := shell.Options{Name: "bsh"}
	if len(argv) > 0 && strings.HasPrefix(filepath.Base(argv[0]), "-") {
		opts.Login = true // invoked as a login shell, e.g. "-bsh"
	}
	var command *string
	forceInteractive, fromStdin := false, false
	args := argv[1:]
parse:
	for len(args) > 0 {
		a := args[0]
		switch {
		case a == "--":
			args = args[1:]
			break parse
		case a == "-c":
			if len(args) < 2 {
				fmt.Fprintln(os.Stderr, "bsh: -c: option requires an argument")
				return 2
			}
			c := args[1]
			command = &c
			args = args[2:]
			break parse
		case a == "-i":
			forceInteractive = true
		case a == "-l" || a == "--login":
			opts.Login = true
		case a == "-s":
			fromStdin = true
		case a == "--norc":
			opts.NoRC = true
		case a == "--rcfile":
			if len(args) < 2 {
				fmt.Fprintln(os.Stderr, "bsh: --rcfile: option requires an argument")
				return 2
			}
			opts.RCFile = args[1]
			args = args[1:]
		case a == "--nohistory":
			opts.HistoryPath = "-"
		case a == "--version":
			fmt.Printf("bsh %s\n", shell.Version)
			return 0
		case a == "-h" || a == "--help":
			fmt.Print(usage)
			return 0
		case strings.HasPrefix(a, "-") && len(a) > 1:
			fmt.Fprintf(os.Stderr, "bsh: %s: invalid option\n%s", a, usage)
			return 2
		default:
			break parse
		}
		args = args[1:]
	}

	switch {
	case command != nil:
		// bash: bsh -c 'cmd' name arg1 arg2 → $0=name, $1=arg1, ...
		if len(args) > 0 {
			opts.Name, opts.Args = args[0], args[1:]
		}
		opts.Interactive = forceInteractive
		sh, err := shell.New(opts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
			return 1
		}
		defer sh.Close()
		return sh.RunString(*command)

	case len(args) > 0 && !fromStdin:
		f, err := os.Open(args[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
			return 127
		}
		defer f.Close()
		opts.Name, opts.Args = args[0], args[1:]
		sh, err := shell.New(opts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
			return 1
		}
		defer sh.Close()
		return sh.RunReader(f, args[0])
	}

	opts.Args = args
	tty := term.IsTerminal(os.Stdin.Fd()) && term.IsTerminal(os.Stdout.Fd())
	opts.Interactive = forceInteractive || tty
	sh, err := shell.New(opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
		return 1
	}
	defer sh.Close()
	if !opts.Interactive {
		return sh.RunReader(os.Stdin, "")
	}
	return sh.Interactive()
}
