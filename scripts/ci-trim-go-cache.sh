#!/bin/sh
# ci-trim-go-cache.sh: trims Go's build cache (GOCACHE) to what one CI job
# used, before the runner uploads it, by Go's own last-use rule. Go 1.27,
# cmd/go/internal/cache/cache.go: markUsed sets a cache entry's mtime to
# now when the entry is used and its mtime is an hour old or more
# (mtimeInterval), and Trim removes the entries (names ending in -a or -d:
# files, or directories for cached executables) in the 256 subdirectories
# 00..ff whose mtime is older than a cutoff (trimSubdir).
#   sh scripts/ci-trim-go-cache.sh mark          at the start of the job
#   sh scripts/ci-trim-go-cache.sh trim          after the job's work passed
#   sh scripts/ci-trim-go-cache.sh count DIR...  files and KiB of each DIR
# mark writes a marker file whose mtime is an hour and five minutes ago.
# An entry the job uses at time U ends with an mtime newer than that: it
# was refreshed to U, or it was not because its mtime was under an hour
# before U (and U is after mark). trim then removes the entries of the
# subdirectories 00..ff whose mtime is not newer than the marker: the job
# used none of them. The files at the top (README, trim.txt) and any other
# names stay. A subdirectory that is a symbolic link is skipped, and find
# runs with -P (links not followed) and removes only files and
# directories, so trim never removes anything outside GOCACHE. trim
# prints the cache's file count before and after (files only: each count
# is a walk of the whole cache).
# The cache comes from GOCACHE, else `go env GOCACHE`; a cache directory
# that does not exist (or GOCACHE=off) is not an error. The marker is
# GO_CACHE_TRIM_MARKER, default ${TMPDIR:-/tmp}/ci-trim-go-cache.marker,
# outside the cached paths. trim without a marker removes nothing and
# fails. With GO_CACHE_POLICY=pull (tag pipelines: the runner does not
# upload the cache) mark and trim do nothing.
set -eu
LC_ALL=C
export LC_ALL

marker=${GO_CACHE_TRIM_MARKER:-${TMPDIR:-/tmp}/ci-trim-go-cache.marker}
# Go's mtimeInterval (one hour) and a margin of five minutes.
marker_age=$((60 * 60 + 5 * 60))

usage() {
	echo "Usage: $0 mark | trim | count DIR..." >&2
	exit 2
}

# utc FORMAT SECONDS: the time SECONDS after the epoch in UTC, formatted
# (GNU and busybox date take -d @SECONDS, BSD date -r SECONDS).
utc() {
	TZ=UTC0 date -d "@$2" "+$1" 2>/dev/null || TZ=UTC0 date -r "$2" "+$1"
}

# files DIR: the number of files under DIR.
files() {
	find -P "$1" -type f | wc -l | tr -d ' '
}

# count DIR: "DIR: N files, M KiB", or that it does not exist.
count() {
	if [ -d "$1" ]; then
		kib=$(du -sk "$1" | cut -f1)
		echo "$1: $(files "$1") files, $kib KiB"
	else
		echo "$1: no such directory"
	fi
}

gocache() {
	if [ -n "${GOCACHE:-}" ]; then
		printf '%s\n' "$GOCACHE"
	else
		go env GOCACHE
	fi
}

[ "$#" -gt 0 ] || usage
cmd=$1
shift
case $cmd in
mark | trim)
	[ "$#" = 0 ] || usage
	if [ "${GO_CACHE_POLICY:-}" = pull ]; then
		echo "GO_CACHE_POLICY=pull: the cache is not uploaded; nothing to $cmd"
		exit 0
	fi
	dir=$(gocache)
	;;
count)
	[ "$#" -gt 0 ] || usage
	for d in "$@"; do
		count "$d"
	done
	exit 0
	;;
*) usage ;;
esac

if [ "$cmd" = mark ]; then
	since=$(($(date +%s) - marker_age))
	TZ=UTC0 touch -t "$(utc %Y%m%d%H%M.%S "$since")" "$marker"
	echo "Marked $(utc '%Y-%m-%d %H:%M:%S UTC' "$since") ($marker): trim keeps the entries of $dir used after it"
	exit 0
fi

if [ ! -f "$marker" ]; then
	echo "$0: no marker $marker (run mark at the start of the job); nothing removed" >&2
	exit 1
fi
if [ "$dir" = off ] || [ ! -d "$dir" ]; then
	echo "$dir: no build cache; nothing to trim"
	exit 0
fi
echo "Before trim: $dir: $(files "$dir") files"
for sub in "$dir"/[0-9a-f][0-9a-f]; do
	# A symbolic link could lead out of the cache.
	[ -L "$sub" ] && continue
	[ -d "$sub" ] || continue
	# The subdirectory's own entries (-prune: not the files inside a
	# cached executable's directory, whose mtime Go does not refresh).
	find -P "$sub/." ! -name . -prune \( -type f -o -type d \) \
		\( -name '*-a' -o -name '*-d' \) ! -newer "$marker" -exec rm -rf {} +
done
echo "After trim: $dir: $(files "$dir") files"
