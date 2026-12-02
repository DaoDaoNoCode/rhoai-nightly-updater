#!/usr/bin/env bash
# Lists the pipeline readers that stop reading before their input ends, in
# shell scripts that run under pipefail. Such a reader (head, grep -q/-m/-l,
# sed q, an awk exit) kills the command writing into it with SIGPIPE once
# that command has more to write than the pipe holds, and pipefail then
# fails the pipeline although the reader found what it wanted: install.sh
# 3.0.2 to 5.0.0-rc.2 stopped without a word on Fedora 45 that way.
#   check-pipe-readers.sh FILE...    FILE:LINE: TEXT for each; exit 1 when any
#   check-pipe-readers.sh --self-test
# It reads logical lines: a line ending in | or \ is joined with the next,
# and comment lines are skipped. Crude: an awk program over several lines is
# seen only where its exit shares a line with "awk"; but it names each new
# one. A reader of a file argument (nothing pipes into it) may stop early:
# end its line with "# safe-early-reader: <why>". A pipe meant to kill its
# writer (a test of exactly that) ends with "# sigpipe-probe: <why>".
# No pipefail here: the self-test's examples are data, not pipelines.
set -eu

# After a pipe (not ||): head; grep with -q, -m or -l in its options, also
# after the pattern; sed whose script is q, an address and q, or ends a
# block with q; and awk with an exit before any END.
PIPE='(^|[^|])[|][[:space:]]*'
HEAD_RE="${PIPE}head([[:space:]]|[);]|\$)"
GREP_RE="${PIPE}grep([[:space:]]+[^|;&)]*)?[[:space:]](-[a-zA-Z]*[qml]|--(quiet|silent|max-count|files-with-matches))"
SED_RE="${PIPE}sed(([[:space:]]+-[a-zA-Z]+)*[[:space:]]+['\"]?([0-9]+|[\$]|/[^/]*/)?q[0-9]*(['\"[:space:];|)]|\$)|[[:space:]][^|]*[;{][[:space:]]*q[0-9]*([;}'\"[:space:]]|\$))"
AWK_RE='awk[[:space:]].*[{;[:space:]]exit([[:space:]]*[0-9]+)?[[:space:]]*[};]'
PIPED_AWK_RE="${PIPE}awk[[:space:]]"
CONT_RE='[|\][[:space:]]*$'
COMMENT_RE='^[[:space:]]*#'
SAFE_RE='# safe-early-reader: [^ ]'
PROBE_RE='# sigpipe-probe: [^ ]'

# early LINE: whether LINE has a pipeline reader that stops early. With
# "piped", an awk exit counts only when a pipe feeds the awk.
early() {
	local line=$1 pre=${1%%END*}
	[[ $line =~ $HEAD_RE || $line =~ $GREP_RE || $line =~ $SED_RE ]] && return 0
	[[ $pre =~ $AWK_RE ]] || return 1
	[ "${2:-}" != piped ] || [[ $line =~ $PIPED_AWK_RE ]]
}

# check FILE: prints FILE:LINE: TEXT for each logical line with such a
# reader; returns 1 when there is one.
check() {
	local file=$1 n=0 start=0 line="" text found=0
	while IFS= read -r text || [ -n "$text" ]; do
		n=$((n + 1))
		if [ -z "$line" ]; then
			[[ ! $text =~ $COMMENT_RE ]] || continue
			start=$n line=$text
		else
			line+=" ${text#"${text%%[![:space:]]*}"}"
		fi
		[[ ! $line =~ $CONT_RE ]] || continue
		if [[ $line =~ $PROBE_RE ]]; then
			:
		elif [[ $line =~ $SAFE_RE ]]; then
			if early "$line" piped; then printf '%s:%d: %s\n' "$file" "$start" "$line"; found=1; fi
		elif early "$line"; then
			printf '%s:%d: %s\n' "$file" "$start" "$line"
			found=1
		fi
		line=""
	done <"$file"
	[ -z "$line" ] || ! early "$line" || { printf '%s:%d: %s\n' "$file" "$start" "$line"; found=1; }
	return "$found"
}

self_test() {
	local tmp f t bad=0
	# shellcheck disable=SC2016 # shell text, not expanded
	local -a stop=(
		'x=$(a | head -1)' 'x=$(a | head)' 'a | head -n 1 >f' 'a | grep -q x' 'a | grep -qx x'
		'a | grep -m1 x' 'a | grep -l x' 'a | grep -e x -q' 'a | grep -F -- x -q' 'a | grep --quiet x'
		'a | sed q' 'a | sed 1q' 'a | sed -n 1q' "a | sed '1q'" "a | sed '/x/q'" "a | sed -n '/x/{p;q;}'"
		"a | awk '{print; exit}'" "a | awk -F'\\t' '\$1 == k {print \$2; exit}'" "a |"$'\n\t'"awk '/x/ { exit }'"
		"a \\"$'\n\t''| grep -q x' "a | awk '{exit}' # safe-early-reader: wrong, a pipe feeds it" 'if a | grep -q x; then b; fi'
	)
	# shellcheck disable=SC2016
	local -a read_all=(
		'a | sed -n 1p' "a | sed 's/q/x/'" "a | sed -n 's/^quay//p'" "a | awk '!f && \$1 == k {print \$2; f = 1}'"
		"a | awk 'NR > 1 && \$1 == \"X\" {f = 1} END {exit !f}'" "a | awk '{n++} END { if (n) exit 1 }'" 'a | grep -c x'
		'a | grep -v x' "a | grep -vE 'a|b'" 'grep -q x file' 'grep -qx x <<<"$out"' 'head -c 64 /dev/urandom | base64'
		"awk '/^---/ { if (keep) exit }' \"\$OUT\" # safe-early-reader: reads the file \$OUT" 'a | cmp -s - f' 'a | tail -n 1'
		'a || head -1 f' "a | awk '{exit}' # sigpipe-probe: kills its writer on purpose" '# a | head -1, in a comment'
		"grep -A1 -x '        - name: X' f" "a | grep -c 'sync-wave: \"-2\"'"
	)
	tmp=$(mktemp -d)
	f=$tmp/t.sh
	for t in "${stop[@]}"; do
		printf '%s\n' "$t" >"$f"
		check "$f" >/dev/null && { printf 'self-test: not flagged: %s\n' "$t" >&2; bad=1; }
	done
	for t in "${read_all[@]}"; do
		printf '%s\n' "$t" >"$f"
		check "$f" >/dev/null || { printf 'self-test: flagged: %s\n' "$t" >&2; bad=1; }
	done
	rm -rf "$tmp"
	return "$bad"
}

[ $# -gt 0 ] || { echo "Usage: $0 FILE... | --self-test" >&2; exit 2; }
if [ "$1" = --self-test ]; then
	self_test
	exit
fi
status=0
for file in "$@"; do check "$file" || status=1; done
exit "$status"
