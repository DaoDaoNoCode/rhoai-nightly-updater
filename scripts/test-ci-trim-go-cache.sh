#!/bin/sh
# shellcheck disable=SC2015,SC2086 # pass never fails; $SH may be "busybox sh"
# Tests for scripts/ci-trim-go-cache.sh, on a fake build cache whose files
# get set mtimes (touch -t, which GNU, BSD and busybox touch take): what
# trim removes and keeps after mark, a missing cache, GOCACHE=off, the
# fallback to `go env GOCACHE` (a stand-in go), trim without a marker,
# GO_CACHE_POLICY=pull, count. No go, no network, no waiting.
#   sh scripts/test-ci-trim-go-cache.sh
set -eu
LC_ALL=C
export LC_ALL

HERE=$(cd "$(dirname "$0")" && pwd)
# The shell that runs ci-trim-go-cache.sh: SH=dash, SH="busybox sh"...
SH=${SH:-sh}
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
FAILED=0
PASSED=0
fail() {
	printf 'FAIL: %s\n' "$*" >&2
	FAILED=$((FAILED + 1))
}
pass() { PASSED=$((PASSED + 1)); }
expect_eq() {
	if [ "$2" = "$3" ]; then pass; else fail "$1: want '$2', got '$3'"; fi
}
# expect_in NAME TEXT OUTPUT
expect_in() {
	if printf '%s' "$3" | grep -qF -- "$2"; then pass; else fail "$1: expected '$2' in: $3"; fi
}

unset GO_CACHE_POLICY GOCACHE
export GO_CACHE_TRIM_MARKER="$WORK/marker"

# run ARG...: runs the script; $out is its output, $rc its exit status.
run() {
	rc=0
	out=$($SH "$HERE/ci-trim-go-cache.sh" "$@" 2>&1) || rc=$?
}

# aged SECONDS PATH...: sets the mtime of each PATH to SECONDS ago (from
# $now) in UTC.
aged() {
	age=$1
	shift
	t=$((now - age))
	stamp=$(TZ=UTC0 date -d "@$t" +%Y%m%d%H%M.%S 2>/dev/null || TZ=UTC0 date -r "$t" +%Y%m%d%H%M.%S)
	TZ=UTC0 touch -t "$stamp" "$@"
}

# files DIR: the files under DIR, relative to it, sorted.
files() {
	(cd "$1" && find . -type f | sed 's|^\./||' | sort)
}

HOUR=3600
DAYS10=$((10 * 24 * HOUR))

# new_cache DIR: a build cache after mark ran (the marker is an hour and
# five minutes old):
#   README, trim.txt, fuzz/x/corpus  at the top, 10 days old: kept
#   00/old-a      2 hours old: removed
#   00/stale-d    10 days old: removed
#   00/over-a     66 minutes old, just older than the marker: removed
#   ab/used-a     now (Go refreshed it): kept
#   ab/recent-d   59 minutes old (used without a refresh): kept
#   ab/edge-a     64 minutes old, just newer than the marker: kept
#   ff/exe-d/     a cached executable's directory, 2 hours old, and its
#                 file prog: removed together
#   ff/run-d/     one used now, its executable tool-a 10 days old (Go
#                 refreshes the directory only; the name ends in -a as an
#                 entry's does): kept, tool-a too
#   ff/tmp-1      10 days old, not an entry name: kept
#   0g/old-a      10 days old, not in a subdirectory 00..ff: kept
new_cache() {
	c=$1
	rm -rf "$c"
	mkdir -p "$c/fuzz/x" "$c/00" "$c/ab" "$c/ff/exe-d" "$c/ff/run-d" "$c/0g"
	for f in README trim.txt fuzz/x/corpus 00/old-a 00/stale-d 00/over-a ab/used-a ab/recent-d ab/edge-a \
		ff/exe-d/prog ff/run-d/tool-a ff/tmp-1 0g/old-a; do
		echo "$f" >"$c/$f"
	done
	now=$(date +%s)
	aged "$DAYS10" "$c/README" "$c/trim.txt" "$c/fuzz/x/corpus" "$c/00/stale-d" "$c/ff/run-d/tool-a" "$c/ff/tmp-1" "$c/0g/old-a"
	aged $((2 * HOUR)) "$c/00/old-a" "$c/ff/exe-d/prog" "$c/ff/exe-d"
	aged $((66 * 60)) "$c/00/over-a"
	aged $((59 * 60)) "$c/ab/recent-d"
	aged $((64 * 60)) "$c/ab/edge-a"
	aged 0 "$c/ab/used-a" "$c/ff/run-d"
}

KEPT='0g/old-a
README
ab/edge-a
ab/recent-d
ab/used-a
ff/run-d/tool-a
ff/tmp-1
fuzz/x/corpus
trim.txt'

CACHE="$WORK/go-build"

# mark, then trim: only the entries not newer than the marker go. The
# cache is built right after mark, so "now" there is at most seconds
# later than mark's.
export GOCACHE="$CACHE"
export GO_CACHE_POLICY=pull-push
run mark
expect_eq "mark: exit status" 0 "$rc"
expect_in "mark: says what it keeps" "trim keeps the entries of $CACHE used after it" "$out"
[ -f "$GO_CACHE_TRIM_MARKER" ] && pass || fail "mark: no marker file"
new_cache "$CACHE"
run trim
expect_eq "trim: exit status" 0 "$rc"
[ "$rc" = 0 ] || printf '%s\n' "$out" >&2
expect_eq "trim: the files kept" "$KEPT" "$(files "$CACHE")"
[ -d "$CACHE/ff/exe-d" ] && fail "trim: the old executable directory is still there" || pass
expect_in "trim: the count before" "Before trim: $CACHE: 13 files" "$out"
expect_in "trim: the count after" "After trim: $CACHE: 9 files" "$out"

# A second trim removes nothing more.
run trim
expect_eq "trim again: exit status" 0 "$rc"
expect_eq "trim again: the files kept" "$KEPT" "$(files "$CACHE")"
expect_in "trim again: the count after" "After trim: $CACHE: 9 files" "$out"

# A cache directory that does not exist is not an error, and trim does
# not create it.
GOCACHE="$WORK/none" run trim
expect_eq "missing cache: exit status" 0 "$rc"
expect_in "missing cache: says so" "$WORK/none: no build cache; nothing to trim" "$out"
[ -e "$WORK/none" ] && fail "missing cache: trim created it" || pass

# GOCACHE=off: no cache either.
GOCACHE=off run trim
expect_eq "GOCACHE=off: exit status" 0 "$rc"
expect_in "GOCACHE=off: says so" "off: no build cache; nothing to trim" "$out"

# Without GOCACHE, the cache is the one go env names.
unset GOCACHE
mkdir "$WORK/bin"
# shellcheck disable=SC2016 # the stand-in's own variables
printf '#!/bin/sh\n[ "$*" = "env GOCACHE" ] || exit 1\nprintf "%%s\\n" "$FAKE_GOCACHE"\n' >"$WORK/bin/go"
chmod +x "$WORK/bin/go"
oldpath=$PATH
PATH="$WORK/bin:$PATH"
export FAKE_GOCACHE="$WORK/from-go-env"
run mark
new_cache "$FAKE_GOCACHE"
run trim
PATH=$oldpath
expect_eq "go env GOCACHE: exit status" 0 "$rc"
expect_eq "go env GOCACHE: the files kept" "$KEPT" "$(files "$FAKE_GOCACHE")"
export GOCACHE="$CACHE"

# trim without a marker removes nothing and fails.
new_cache "$CACHE"
rm -f "$GO_CACHE_TRIM_MARKER"
run trim
expect_eq "no marker: exit status" 1 "$rc"
expect_in "no marker: says so" "no marker $GO_CACHE_TRIM_MARKER" "$out"
expect_eq "no marker: every file kept" 13 "$(files "$CACHE" | wc -l | tr -d ' ')"

# GO_CACHE_POLICY=pull: mark writes no marker, trim removes nothing even
# with one.
GO_CACHE_POLICY=pull run mark
expect_eq "pull mark: exit status" 0 "$rc"
expect_in "pull mark: says so" "GO_CACHE_POLICY=pull: the cache is not uploaded; nothing to mark" "$out"
[ -e "$GO_CACHE_TRIM_MARKER" ] && fail "pull mark: wrote a marker" || pass
run mark
new_cache "$CACHE"
GO_CACHE_POLICY=pull run trim
expect_eq "pull trim: exit status" 0 "$rc"
expect_in "pull trim: says so" "GO_CACHE_POLICY=pull: the cache is not uploaded; nothing to trim" "$out"
expect_eq "pull trim: every file kept" 13 "$(files "$CACHE" | wc -l | tr -d ' ')"

# count: files and KiB of each directory, and one that does not exist.
run count "$CACHE" "$WORK/none"
expect_eq "count: exit status" 0 "$rc"
expect_in "count: the cache" "$CACHE: 13 files, " "$out"
expect_in "count: a missing directory" "$WORK/none: no such directory" "$out"

# Usage errors.
run
expect_eq "no command: exit status" 2 "$rc"
run sweep
expect_eq "unknown command: exit status" 2 "$rc"
run trim extra
expect_eq "trim with an argument: exit status" 2 "$rc"
run count
expect_eq "count without a directory: exit status" 2 "$rc"

echo "test-ci-trim-go-cache.sh: $PASSED passed, $FAILED failed ($SH)"
[ "$FAILED" = 0 ]
