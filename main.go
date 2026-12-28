// Command bsh is Ben's shell: a bash-compatible interactive shell with
// a searchable history.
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
  -c             run the command string which is the first argument
  -i             force an interactive shell
  -l, --login    act as a login shell (source /etc/profile and ~/.config/bsh/profile)
  -s             read commands from standard input
  -o OPTION      set an option, like "set -o"; also -e, -u, -x and the like
  -O OPTION      set an option, like "shopt -s"
  +o, +O, +x     unset options
  --norc         don't read ~/.config/bsh/bshrc
  --rcfile FILE  read FILE instead of ~/.config/bsh/bshrc
  --noprofile    don't read the profile
  --nohistory    don't record or load history
  --noediting    don't edit lines, highlight or suggest
  --version      print the version and exit
  -h, --help     show this help
`

func main() {
	status := run(os.Args)
	os.Exit(status)
}

// options are the parsed command line.
type options struct {
	shell.Options
	command                     bool // -c: the first argument is a command string
	forceInteractive, fromStdin bool
	list                        []string // set -o and shopt options to list first
}

// parseArgs parses the command line like bash. It returns the arguments which
// aren't options, and an exit status if there is nothing to run.
func parseArgs(argv []string) (opts options, args []string, status int) {
	opts.Name, opts.Main = "bsh", true
	if len(argv) > 0 && strings.HasPrefix(filepath.Base(argv[0]), "-") {
		opts.Login = true // invoked as a login shell, e.g. "-bsh"
	}
	fail := func(format string, a ...any) (options, []string, int) {
		fmt.Fprintf(os.Stderr, "bsh: "+format+"\n", a...)
		return opts, nil, 2
	}
	for args = argv[1:]; len(args) > 0; {
		arg := args[0]
		if arg == "" || arg[0] != '-' && arg[0] != '+' || arg == "+" {
			break
		}
		args = args[1:]
		if arg == "-" || arg == "--" {
			break
		}
		if strings.HasPrefix(arg, "--") {
			switch arg {
			case "--login":
				opts.Login = true
			case "--norc":
				opts.NoRC = true
			case "--noprofile":
				opts.NoProfile = true
			case "--noediting":
				opts.NoEditing = true
			case "--nohistory":
				opts.HistoryPath = "-"
			case "--posix":
				opts.Flags = append(opts.Flags, "-o", "posix")
			case "--verbose":
				opts.Flags = append(opts.Flags, "-v")
			case "--rcfile", "--init-file":
				if len(args) == 0 {
					return fail("%s: option requires an argument", arg)
				}
				opts.RCFile, args = args[0], args[1:]
			case "--version":
				fmt.Printf("bsh %s\n", shell.Version)
				return opts, nil, 0
			case "--help":
				fmt.Print(usage)
				return opts, nil, 0
			default:
				return fail("%s: invalid option\n%s", arg, usage)
			}
			continue
		}
		sign := arg[:1]
		for _, c := range arg[1:] {
			switch c {
			case 'c':
				opts.command = true
			case 'i':
				opts.forceInteractive = true
			case 'l':
				opts.Login = true
			case 's':
				opts.fromStdin = true
			case 'o', 'O':
				if len(args) == 0 {
					opts.list = append(opts.list, sign+string(c))
					break
				}
				name := args[0]
				args = args[1:]
				switch {
				case c == 'o':
					opts.Flags = append(opts.Flags, sign+"o", name)
				case sign == "-":
					opts.Shopts = append(opts.Shopts, "-s"+name)
				default:
					opts.Shopts = append(opts.Shopts, "-u"+name)
				}
			case 'h':
				if arg == "-h" && len(argv) == 2 {
					fmt.Print(usage)
					return opts, nil, 0
				}
				opts.Flags = append(opts.Flags, sign+"h")
			default:
				if !strings.ContainsRune("abefkmnptuvxBCEHPT", c) {
					return fail("%s%c: invalid option\n%s", sign, c, usage)
				}
				opts.Flags = append(opts.Flags, sign+string(c))
			}
		}
	}
	if opts.command && len(args) == 0 {
		return fail("-c: option requires an argument")
	}
	return opts, args, -1
}

func run(argv []string) int {
	opts, args, status := parseArgs(argv)
	if status >= 0 {
		return status
	}
	opts.Interactive = opts.forceInteractive

	var command string
	var script *os.File
	switch {
	case opts.command:
		// bash: bsh -c 'cmd' name arg1 arg2 → $0=name, $1=arg1, ...
		if command, args = args[0], args[1:]; len(args) > 0 {
			opts.Name, opts.Args = args[0], args[1:]
		}
	case len(args) > 0 && !opts.fromStdin:
		var err error
		if script, status, err = shell.OpenScript(args[0]); err != nil {
			fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
			return status
		}
		defer script.Close()
		opts.Name, opts.Args = args[0], args[1:]
	default:
		opts.Args = args
		tty := term.IsTerminal(os.Stdin.Fd()) && term.IsTerminal(os.Stdout.Fd())
		opts.Interactive = opts.Interactive || tty
	}

	sh, err := shell.New(opts.Options)
	if err != nil {
		fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
		return 2
	}
	for _, flag := range opts.list {
		sh.ListOptions(flag)
	}
	switch {
	case opts.command:
		return runScript(sh, func() int { return sh.RunString(command) })
	case script != nil:
		return runScript(sh, func() int { return sh.RunReader(script, args[0]) })
	case !opts.Interactive:
		return runScript(sh, func() int { return sh.RunReader(os.Stdin, "") })
	}
	defer sh.Close()
	return sh.Interactive()
}

func runScript(sh *shell.Shell, run func() int) int {
	status := run()
	sh.Close()
	sh.DieOfSignal()
	return status
}
