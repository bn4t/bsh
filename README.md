# bsh — Ben's shell

A bash-compatible interactive shell written in Go, with SQLite-backed,
searchable history.

- **Bash compatible**: scripts and commands run on [mvdan.cc/sh](https://github.com/mvdan/sh),
  a bash parser and interpreter in Go: arrays, `[[ ]]`, functions, arithmetic,
  here-docs, process substitution, traps, aliases, and more.
- **SQLite history**: every command is stored with its directory, exit
  status, duration, session and timestamp, and can be searched by any of them.
- **Line editor** built on [Bubble Tea](https://github.com/charmbracelet/bubbletea) v2
  and [Lip Gloss](https://github.com/charmbracelet/lipgloss): syntax highlighting,
  fish-style autosuggestions, tab completion, and a Ctrl‑R history search panel.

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
bsh -c 'cmd' [name args] run a command string ($0=name, $1...=args)
bsh -l / --login         login shell: source /etc/profile and ~/.bsh_profile, ~/.bash_profile or ~/.profile
bsh --norc               skip ~/.bshrc
bsh --rcfile FILE        use FILE instead of ~/.bshrc
bsh --nohistory          don't record history
```

Interactive shells source `~/.bshrc`. `PS1`, `PS2` and `PROMPT_COMMAND` work as in
bash (`\u \h \w \W \$ \t \n \e \[ \]`… plus `$(...)` and `$VAR`). Without
`PS1`, bsh shows its own prompt: directory, git branch, duration of slow
commands, and the exit status of failed ones.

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
| `Ctrl‑U`, `Ctrl‑K`, `Ctrl‑Y` | kill to start / to end, yank |
| `Ctrl‑T`, `Ctrl‑L` | transpose, clear screen |
| `Ctrl‑C`, `Ctrl‑D` | abandon line, exit on an empty line |

In the search panel: type to filter (all words must match), `↑/↓` select,
`Enter` runs, `Tab` puts the command on the line for editing, `Esc` cancels.

Typeahead is kept: keys you type while a command runs go to the next prompt.

## History

The database lives at `$BSH_HISTFILE`, else `$XDG_DATA_HOME/bsh/history.db`,
else `~/.local/share/bsh/history.db`. Lines starting with a space aren't
recorded, and neither are immediate repeats (set `BSH_HISTORY_DEDUPE=0` to keep them).

```
history [N]                     last N commands (default 25)
history search [flags] TERMS    -d/--cwd, -s/--session, --failed, --success,
                                -n N, -u/--unique, -r/--raw (commands only)
history delete ID...            delete entries
history forget                  delete every copy of the last command
history import [FILE...]        import ~/.bash_history and ~/.zsh_history (default)
history stats                   totals and most-used programs
history path                    where the database is
```

The builtin also works from other shells, e.g. `bsh -c 'history search docker'`
(non-interactive shells query history but never record it). It's plain SQLite,
so `sqlite3 "$(bsh -c 'history path')"` works too.

## Layout

```
main.go                    flags, mode selection
internal/shell/            interpreter wiring, prompt, highlighting, completion, builtins
internal/editor/           Bubble Tea line editor, search panel, completion menu
internal/history/          SQLite store, search, suggestions, bash/zsh import
```

## Known limitations

- **No job control yet**: `Ctrl‑Z`, `fg`, `bg` and `jobs` don't work. Ctrl‑Z is
  ignored so a stopped program can't hang the shell. Background jobs (`cmd &`, `wait`) work.
- Bash builtins that mvdan.cc/sh doesn't implement (`complete`, `compgen`,
  `bind`, `fc`, `coproc`, parts of `shopt`) are unavailable.
- An `EXIT` trap also fires when an interactive line fails with `${var?}`
  (interpreter quirk).
- `set -e` in an interactive shell doesn't exit the shell on failure.
