# Small versions of bash-completion's helpers, for completion scripts
# written for it. bsh defines them before loading the first script, unless
# they exist already (from bash-completion itself, say). bsh fills
# COMP_WORDS with whole shell words, and replaces the whole word when
# completing, so nothing has to be split or trimmed at COMP_WORDBREAKS.

declare -F _get_comp_words_by_ref >/dev/null ||
_get_comp_words_by_ref() {
	local OPTIND=1 _flag
	while getopts "n:c:p:w:i:" _flag "$@"; do
		case $_flag in
		c) printf -v "$OPTARG" %s "${COMP_WORDS[COMP_CWORD]}" ;;
		p) printf -v "$OPTARG" %s "${COMP_WORDS[COMP_CWORD-1]}" ;;
		w) eval "$OPTARG"'=("${COMP_WORDS[@]}")' ;;
		i) printf -v "$OPTARG" %s "$COMP_CWORD" ;;
		esac
	done
	shift $((OPTIND - 1))
	for _flag; do
		case $_flag in
		cur) cur=${COMP_WORDS[COMP_CWORD]} ;;
		prev) prev=${COMP_WORDS[COMP_CWORD-1]} ;;
		words) words=("${COMP_WORDS[@]}") ;;
		cword) cword=$COMP_CWORD ;;
		esac
	done
}

declare -F _init_completion >/dev/null ||
_init_completion() {
	local OPTIND=1 _flag _split=
	while getopts "n:e:o:i:s" _flag "$@"; do
		[[ $_flag == s ]] && _split=1
	done
	COMPREPLY=()
	_get_comp_words_by_ref cur prev words cword
	case $prev in
	'<' | '>' | '>>' | [0-9]'>' | [0-9]'>>' | '&>' | '<>')
		_filedir
		return 1
		;;
	esac
	if [[ $_split ]]; then
		split=false
		if [[ $cur == --?*=* ]]; then
			prev=${cur%%=*} cur=${cur#*=} split=true
		fi
	fi
	return 0
}

declare -F _filedir >/dev/null ||
_filedir() {
	local IFS=$'\n' _f
	if [[ $1 == -d ]]; then
		COMPREPLY+=($(compgen -d -- "$cur"))
	elif [[ $1 ]]; then
		# Directories, and files with one of the extensions in $1, like
		# "@(tar|tgz)" or "pdf".
		for _f in $(compgen -f -- "$cur"); do
			[[ -d $_f || $_f == *.@($1|${1^^}) ]] && COMPREPLY+=("$_f")
		done
	else
		COMPREPLY+=($(compgen -f -- "$cur"))
	fi
	compopt -o filenames 2>/dev/null
	return 0
}

declare -F _split_longopt >/dev/null ||
_split_longopt() {
	if [[ $cur == --?*=* ]]; then
		prev=${cur%%=*} cur=${cur#*=}
		return 0
	fi
	return 1
}

declare -F __ltrim_colon_completions >/dev/null ||
__ltrim_colon_completions() { :; }

declare -F _have >/dev/null ||
_have() { command -v "$1" >/dev/null 2>&1; }
