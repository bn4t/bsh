# bsh — Ben's shell

A bash-compatible interactive shell written in Go, with a
searchable history.

- **Bash compatible**: bsh has its own bash parser and interpreter in
  `internal/sh`, forked from [mvdan.cc/sh](https://github.com/mvdan/sh) (BSD-3, see
  `internal/sh/LICENSE`): arrays, `[[ ]]`, functions, arithmetic, here-docs,
  process substitution, traps, aliases, and more.
- **Job control**: `Ctrl‑Z`, `fg`, `bg`, `jobs`, `kill %n`, `wait`, with process
  groups and terminal hand-over like bash, so `vim`, `less` and friends
  suspend and resume properly.
- **Searchable history**: every command is stored with its directory, exit
  status, duration, session and timestamp, and can be searched by any of them.
- **Line editor** written from scratch (raw mode, key decoding, rendering in
  `internal/term` and `internal/editor`): syntax highlighting, fish-style
  autosuggestions from history and file names, tab completion, a Ctrl‑R
  history search panel, undo, and bash's history expansion (`!!`, `!$`, `^a^b`).
- **Terminal integration**: prompt marks (OSC 133) for jumping between
  commands, the working directory (OSC 7) for new tabs, and the window title.
- **No dependencies** other than Go's standard library, even for tests. No cgo.
- **Fast**: loops and functions which run often are compiled to closures, with
  the interpreter as the fallback for anything unusual
  (`internal/sh/interp/compile.go`).

## Install

```sh
go install github.com/bn4t/bsh@latest   # or: go build -o bsh .
./bsh
```

To use it as your login shell, add its path to `/etc/shells` and run `chsh -s /path/to/bsh`.

## Usage

```
bsh                      interactive shell
bsh script.sh args...    run a script
bsh -s args...           run what's on standard input (the default if it isn't a terminal)
bsh -c 'cmd' [name args] run a command string ($0=name, $1...=args)
bsh -l / --login         login shell: source /etc/profile, then ~/.config/bsh/profile, ~/.bash_profile or ~/.profile
bsh --norc               skip ~/.config/bsh/bshrc
bsh --rcfile FILE        use FILE instead of ~/.config/bsh/bshrc
bsh --nohistory          don't record history
bsh --noediting          plain input, without the line editor (also with TERM=dumb)
```

bash's other options work too, also combined: `-e`, `-euo pipefail`, `-O extglob`,
`+x`, `-lc 'cmd'`, `--noprofile`, `--posix` and so on. Scripts run while they
are being read, as in bash: what follows an `exit` doesn't matter, and commands
of a script on standard input can read the rest of it.

bsh keeps its configuration in `$XDG_CONFIG_HOME/bsh` (default
`~/.config/bsh`): interactive shells source `bshrc` there, and login shells
`profile` (falling back to `~/.bash_profile` or `~/.profile`). `PS1`, `PS2` and `PROMPT_COMMAND` work as in
bash (`\u \h \w \W \$ \t \n \e \[ \]`… plus `$(...)` and `$VAR`, and
`PROMPT_DIRTRIM`). Unless something sets `PS1`, bsh shows its own prompt:
directory, git branch, duration of slow commands, and the exit status of failed
ones. Scripts source the file which `BASH_ENV` names, if any.

## Keys

| Key | Action |
| --- | --- |
| `→` / `End` / `Ctrl‑E` / `Ctrl‑F` | accept the gray autosuggestion |
| `Alt‑F` | accept one word of the suggestion |
| `↑` / `↓` | history, filtered by what you've typed |
| `Ctrl‑R` | history search panel (press again to cycle global → directory → session) |
| `Tab` / `Shift‑Tab` | complete commands, files, `$VARS`; press again to cycle |
| `Alt‑Enter` | insert a newline (Enter also continues unfinished commands) |
| `Ctrl‑A/E`, `Alt‑B/F` | start/end of line, word left/right |
| `Ctrl‑W`, `Alt‑Backspace`, `Alt‑D` | delete word back / back (alnum) / forward |
| `Ctrl‑U`, `Ctrl‑K`, `Ctrl‑Y` | kill to start / to end, yank (all of what several keys killed in a row) |
| `Ctrl‑V` | insert the next key as it is, like a tab or an escape |
| `Ctrl‑T`, `Ctrl‑L` | transpose, clear screen |
| `Alt‑.` | insert the last argument of the previous command; again for older ones |
| `Ctrl‑_`, `Ctrl‑X Ctrl‑U` | undo |
| `Ctrl‑X Ctrl‑E` | edit the line in `$VISUAL` / `$EDITOR`, then run it |
| `Ctrl‑C`, `Ctrl‑D` | abandon line, exit on an empty line (see `IGNOREEOF`) |
| `Ctrl‑Z` (while a command runs) | stop it; `fg` / `bg` continue it |

In the search panel: type to filter (all words must match), `↑/↓` select,
`Enter` runs, `Tab` puts the command on the line for editing, `Esc` cancels.

Typeahead is kept: keys you type while a command runs go to the next prompt.

Tab completion knows git (subcommands, aliases, branches, remotes), make
targets, ssh/scp hosts (from `~/.ssh/config` and `known_hosts`), jobs and
signals for `kill`/`fg`/`bg`, variable names for `export`/`unset`, and
commands after `sudo`, `which`, `env` and the like. Completions registered
with `complete` take precedence.

Other commands' bash completion scripts load on demand, the first time
you complete their arguments, as with bash-completion: bsh looks in
`~/.config/bsh/completions`, `~/.local/share/bash-completion/completions`,
`share/bash-completion/completions` under `XDG_DATA_DIRS` and Homebrew, and
`etc/bash_completion.d` (Homebrew's, `/usr/local`'s and `/etc`'s). So `git`,
`gh`, `brew`, `uv`, `docker`, `kubectl` and the like complete their
subcommands and options without setup. bsh provides the bash-completion
helpers most scripts use (`_init_completion`, `_get_comp_words_by_ref`,
`_filedir`, …). Set `BSH_COMPLETION_LOADER=0` to turn this off.

When history has no suggestion, bsh suggests the only file or command name
that completes the word being typed. Arguments naming existing files are
underlined. An unknown command gets a "did you mean" hint (define
`command_not_found_handle` to replace it, as in bash).

History expansion works as in bash: `!!`, `!n`, `!-n`, `!prefix`, `!?text?`,
word designators (`!$`, `!^`, `!*`, `!!:2`, `!!:1-3`), modifiers (`:h`, `:t`,
`:r`, `:e`, `:p`, `:q`, `:x`, `:s/old/new/`, `:gs/old/new/`, `:&`) and `^old^new`.
The expanded line is printed before it runs; with `shopt -s histverify`, it is
put on the line for editing instead.

Set `BSH_TERM_INTEGRATION=0` to turn off the OSC sequences, or `BSH_TITLE=0`
to keep bsh from setting the window title.

## History

The history lives at `$BSH_HISTFILE`, else `$XDG_DATA_HOME/bsh/history.log`,
else `~/.local/share/bsh/history.log`. Lines starting with a space aren't
recorded, and neither are immediate repeats (set `BSH_HISTORY_DEDUPE=0` to keep them).

```
history [N]                     last N commands (default 25)
history search [flags] TERMS    -d/--cwd, -s/--session, --failed, --success,
                                -n N, -u/--unique, -r/--raw (commands only)
history delete ID...            delete entries
history forget                  delete every copy of the last command
history import [FILE...]        import ~/.bash_history and ~/.zsh_history (default)
history stats                   totals and most-used programs
history path                    where the history is
```

If the file can't be used, bsh says so and keeps the history in memory
(set `BSH_HISTFILE=/dev/null` to ask for that).

bash's `fc` works on the same numbers: `fc -l [first [last]]` lists,
`fc -s [old=new] [cmd]` runs a command again, and `fc [first [last]]`
edits commands in `$FCEDIT` or `$EDITOR` before running them.

The builtin also works from other shells, e.g. `bsh -c 'history search docker'`
(non-interactive shells query history but never record it).

The history is a small database made for just this: a log which all shells
append to, with a checksum for each entry so that a crash loses at most the
last one, and a table of the distinct commands in memory which answers
searches without an index. `internal/history/log.go` describes the format.
Deleting entries rewrites the file, so nothing is left of them.

Older versions of bsh used SQLite. Entries of a `history.db` next to the
history are imported when bsh starts. The database itself stays as it is, so
commands deleted from the history are still in there until you delete it.

## Bash compatibility

Beyond the basics, bsh supports: file descriptors above 2 (`exec 3>&1`,
`{fd}>file`, `N<>file`, `>|`, `read -u`), `printf -v`/`%q`/`%(fmt)T`,
`PIPESTATUS`, `FUNCNAME`, `BASHPID`, `SECONDS`, `EPOCHREALTIME`,
`declare -i/-l/-u`, extglob in parameter expansions, `wait -n`, `read -t`,
`caller`, `ulimit`, `coproc`, `TIMEFORMAT`, `command_not_found_handle`, traps on signals and on
`EXIT`, `ERR`, `DEBUG` and `RETURN` (with `BASH_COMMAND`, `set -E`/`-T`, and
`wait` interrupted by a trapped signal), and programmable completion
(`complete -F func / -W words / -A action`, `compgen`, `compopt`, with
`COMP_WORDS`, `COMP_CWORD`, `COMP_LINE` and `COMPREPLY`), `BASH_SOURCE`,
`declare -F`, error messages located like bash's (`script.sh: line 3: …`,
or `bsh: …` at the prompt), every `set -o` option (`noclobber` acts; the others are kept for
scripts that set them), and zsh-only expansions like `${(k)a}`, which, as in
bash, only fail when they run. `BASH_VERSION` reports 5.2 so that scripts
checking for bash run.

## Job control

Interactive shells on a terminal run each command line as a foreground job in
its own process group. As in bash:

- `Ctrl‑Z` stops the job and abandons the rest of the line (`$?` is 128 +
  SIGTSTP: 148 on Linux, 146 on macOS);
  `Ctrl‑C` interrupts it (`$?` is 130).
- `cmd &` prints `[n] pid`; finished and stopped jobs are reported before
  the next prompt. A background job reading from the terminal is stopped.
- `jobs [-lnprs]`, `fg [%n]`, `bg [%n]`, `kill [-SIG] %n|pid`, `kill -l`,
  `wait`, `disown [-ahr]`.
- `exit` with stopped jobs warns once (`There are stopped jobs.`); exiting
  again sends them `SIGHUP` and `SIGCONT`.

Without a terminal (scripts, `-c`, `bsh -i` on a pipe) there is no job
control unless `set -m` turns it on, and background jobs run in the shell's
process group.

Subshells and background jobs which aren't a single program are goroutines
rather than processes. Their process IDs in `$!` and `BASHPID` are made up:
they start at 4194305 and work with `wait`, `kill` and `jobs`, but other
programs don't know them.

## Layout

```
main.go                    flags, mode selection (main_test.go drives bsh on a pty)
internal/sh/               bsh's own parser and interpreter (fork of mvdan.cc/sh), incl. job control
internal/shell/            interpreter wiring, prompt, highlighting, completion, builtins
internal/editor/           line editor, search panel, completion menu
internal/term/             raw mode, key decoding, display width, styles
internal/history/          log database, search, suggestions, bash/zsh/SQLite import
```

## Known limitations

- Some bash builtins aren't implemented yet (`bind`, parts of `shopt`).
  `complete -D/-E/-I` are kept and listed, but not used for completion.
- `ulimit` in a subshell applies to the programs it starts, not to what the
  subshell itself does. While one of them starts, the limit also holds for
  other subshells running at the same time, whose writes may fail.
- A job stopped with `Ctrl‑Z` while a shell function or loop runs only stops
  the program; the rest of the function or loop is abandoned rather than
  resumable with `fg`.
- A script's background jobs end when it exits, unless they are a single
  program: `server &` goes on, `{ sleep 1; server; } &` doesn't.
- `set -e` in an interactive shell doesn't exit the shell on failure.
