#!/bin/sh
# shellcheck disable=SC2016 # backticks in single-quoted printf formats are Markdown
# Release tooling shared by `make release`, the GitLab release pipeline and
# the GitHub release workflow. POSIX sh: it runs under bash, dash and
# busybox ash. scripts/test-release.sh tests it.
#
# Versions are vMAJOR.MINOR.PATCH. MAJOR changes when the deploy contract
# changes (TEMPLATE_REVISION in deploy/template.yaml, RBAC, anything that
# needs the template re-applied), MINOR for features, PATCH for fixes.
# A pre-release of X.Y.Z is vX.Y.Z-alpha.N, vX.Y.Z-beta.N or vX.Y.Z-rc.N
# (N from 1, no leading zeros; SemVer 2.0.0 item 9), ordered alpha < beta <
# rc < vX.Y.Z (item 11). Pre-releases iterate a version before its one
# final release: they are tagged on main or an integ/* branch, publish only
# their own image tag, and never move :vMAJOR or :latest.
#
# Usage:
#   release.sh check VERSION [REF]     the release guard (default REF: HEAD)
#   release.sh notes VERSION [REF]     release notes from CHANGELOG.md (with
#                                      the installer's SHA-256 when INSTALLER
#                                      names it)
#   release.sh installer VERSION [REF] the install.sh release asset on stdout:
#                                      REF's scripts/install.sh with REF's
#                                      deploy/template.yaml embedded
#   release.sh tag VERSION             `make release`: guard, then an annotated
#                                      tag; prints (never runs) the push commands
#   release.sh publish VERSION         CI: push the image tarball as :VERSION,
#                                      then move :vMAJOR and :latest (not
#                                      for a pre-release)
#   release.sh promote-latest VERSION  CI, manual: move :latest to VERSION
#                                      (a release, never a pre-release)
#   release.sh publish-main            CI, main: push the image tarball as the
#                                      commit tag (written once) and as :main
#   release.sh wait-image VERSION      wait (bounded) until IMAGE:VERSION exists,
#                                      built from the commit of tag VERSION
#   release.sh gitlab-release VERSION  CI: create the GitLab Release
#   release.sh kind VERSION            print "release" or "prerelease"; fails
#                                      for anything else
#   release.sh should-move NAME NEW CURRENT
#                                      whether tag NAME (latest or vN) moves
#                                      from CURRENT ("-" = no such tag, other
#                                      non-release text = unlabelled) to NEW
#
# Environment for notes: IMAGE, INSTALLER (the generated install.sh) and
# INSTALLER_URL (where it is downloaded from). For installer: IMAGE.
# Environment for publish and promote-latest: IMAGE (repository, no tag),
# IMAGE_TARBALL (publish), CI_COMMIT_SHA, CI_COMMIT_SHORT_SHA, CRANE (the
# crane binary, default crane; it must be logged in to the registry).
# For tag: RELEASE_BRANCH (default main; a pre-release may also be tagged on
# an integ/* branch), RELEASE_REMOTE (default origin),
# RELEASE_REMOTES (remotes to print push commands for, default
# "origin github").
set -eu

# The canonical GitLab project and its public GitHub mirror (gitlab-release).
CANONICAL_PROJECT_URL=https://gitlab.com/redhat/ai/rhoai-dashboard-team/rhoai-nightly-updater
MIRROR_RELEASES_URL=https://github.com/DaoDaoNoCode/rhoai-nightly-updater/releases

info() { printf '%s\n' "$*" >&2; }
die() {
	printf 'ERROR: %s\n' "$*" >&2
	exit 1
}

# --- Versions ---------------------------------------------------------------

CORE_RE='v(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})'

# one_line TEXT: TEXT has no newline (grep would match any one line).
one_line() {
	case $1 in *'
'*) return 1 ;; esac
}

# is_final VERSION: a release, vX.Y.Z.
is_final() {
	one_line "$1" && printf '%s\n' "$1" | grep -Eq "^$CORE_RE\$"
}

# is_prerelease VERSION: vX.Y.Z-alpha.N, -beta.N or -rc.N, N >= 1 without
# leading zeros. Only these three identifiers: anything else is refused.
is_prerelease() {
	one_line "$1" && printf '%s\n' "$1" | grep -Eq "^$CORE_RE-(alpha|beta|rc)\\.[1-9][0-9]{0,8}\$"
}

# is_release VERSION: a release or a pre-release.
is_release() {
	is_final "$1" || is_prerelease "$1"
}

# require_version VERSION: stops with the expected format unless VERSION is
# a release or a pre-release.
require_version() {
	is_release "$1" && return 0
	case $1 in
	v[0-9]*-*) die "A pre-release version looks like v1.2.3-alpha.1, v1.2.3-beta.1 or v1.2.3-rc.1 (the number from 1, no leading zeros; no other identifiers), not '$1'." ;;
	esac
	die "A release version looks like v1.2.3 (or v1.2.3-alpha.1, -beta.1, -rc.1 for a pre-release), not '$1'."
}

# final_of VERSION: the release a pre-release leads to (v1.2.3-rc.1 → v1.2.3);
# a release itself.
final_of() {
	printf '%s\n' "${1%%-*}"
}

major() {
	v=${1#v}
	printf '%s\n' "${v%%.*}"
}

# pre_rank IDENTIFIER: alpha < beta < rc < no pre-release (the release).
pre_rank() {
	case $1 in
	alpha) echo 1 ;;
	beta) echo 2 ;;
	rc) echo 3 ;;
	*) echo 4 ;;
	esac
}

# version_gt A B: A has higher precedence than B (both releases or
# pre-releases): MAJOR, MINOR and PATCH numerically, then a release above
# its pre-releases, then alpha < beta < rc, then N numerically (SemVer 2.0.0
# item 11: v1.0.0-alpha.2 < v1.0.0-alpha.10 < v1.0.0-beta.1 < v1.0.0).
# Its variables are prefixed: sh has no local variables, and callers loop.
version_gt() {
	vg_a=${1#v} vg_b=${2#v}
	vg_ac=${vg_a%%-*} vg_bc=${vg_b%%-*}
	vg_ap=${vg_a#"$vg_ac"} vg_bp=${vg_b#"$vg_bc"}
	vg_a1=${vg_ac%%.*} vg_ac=${vg_ac#*.}
	vg_b1=${vg_bc%%.*} vg_bc=${vg_bc#*.}
	vg_a2=${vg_ac%%.*} vg_a3=${vg_ac#*.}
	vg_b2=${vg_bc%%.*} vg_b3=${vg_bc#*.}
	if [ "$vg_a1" -ne "$vg_b1" ]; then [ "$vg_a1" -gt "$vg_b1" ]; return; fi
	if [ "$vg_a2" -ne "$vg_b2" ]; then [ "$vg_a2" -gt "$vg_b2" ]; return; fi
	if [ "$vg_a3" -ne "$vg_b3" ]; then [ "$vg_a3" -gt "$vg_b3" ]; return; fi
	vg_ap=${vg_ap#-} vg_bp=${vg_bp#-}
	vg_ar=$(pre_rank "${vg_ap%%.*}") vg_br=$(pre_rank "${vg_bp%%.*}")
	if [ "$vg_ar" -ne "$vg_br" ]; then [ "$vg_ar" -gt "$vg_br" ]; return; fi
	[ -n "$vg_ap" ] || return 1
	[ "${vg_ap#*.}" -gt "${vg_bp#*.}" ]
}

# previous_release VERSION: the highest release (vX.Y.Z) tag lower than
# VERSION. Pre-release tags are never a previous release: the template rule
# compares with releases only.
previous_release() {
	best=""
	for t in $(git tag -l 'v*'); do
		is_final "$t" || continue
		version_gt "$1" "$t" || continue
		if [ -z "$best" ] || version_gt "$t" "$best"; then best=$t; fi
	done
	printf '%s\n' "$best"
}

# last_release: the highest release (vX.Y.Z) tag, empty when there is none.
last_release() {
	best=""
	for t in $(git tag -l 'v*'); do
		is_final "$t" || continue
		if [ -z "$best" ] || version_gt "$t" "$best"; then best=$t; fi
	done
	printf '%s\n' "$best"
}

# --- Repository contents ------------------------------------------------------

# template_revision REF: TEMPLATE_REVISION of deploy/template.yaml at REF;
# "none" when the template has no such variable, empty when there is no
# template.
template_revision() {
	git cat-file -e "$1:deploy/template.yaml" 2>/dev/null || return 0
	r=$(git show "$1:deploy/template.yaml" |
		sed -n '/name: TEMPLATE_REVISION/{n;s/^ *value: *"\{0,1\}\([^"]*\)"\{0,1\}.*/\1/p;}' | head -1)
	printf '%s\n' "${r:-none}"
}

# changelog_top REF: "VERSION DATE" of the first "## [X.Y.Z] - DATE" heading
# of CHANGELOG.md at REF, skipping "## [Unreleased]".
changelog_top() {
	git cat-file -e "$1:CHANGELOG.md" 2>/dev/null || return 0
	git show "$1:CHANGELOG.md" | awk '
		/^## \[/ {
			h = $0
			sub(/^## \[/, "", h)
			ver = h
			sub(/\].*/, "", ver)
			if (tolower(ver) == "unreleased") next
			d = h
			sub(/^[^]]*\]/, "", d)
			sub(/^[ \t]*-[ \t]*/, "", d)
			sub(/[ \t\r]+$/, "", d)
			print ver, d
			exit
		}'
}

# changelog_section REF X.Y.Z: the body of that version's section, without
# leading and trailing blank lines.
changelog_section() {
	git cat-file -e "$1:CHANGELOG.md" 2>/dev/null || return 0
	git show "$1:CHANGELOG.md" | tr -d '\r' | awk -v ver="$2" '
		/^## \[/ {
			if (found) exit
			h = $0
			sub(/^## \[/, "", h)
			sub(/\].*/, "", h)
			if (h == ver) found = 1
			next
		}
		found { lines[++n] = $0 }
		END {
			first = 1
			while (first <= n && lines[first] ~ /^[ \t]*$/) first++
			last = n
			while (last >= first && lines[last] ~ /^[ \t]*$/) last--
			for (i = first; i <= last; i++) print lines[i]
		}'
}

# chart_check REF X.Y.Z: when REF has the Helm chart (deploy/chart, from
# v2.2.0 on), its copy of the template is REF's deploy/template.yaml and
# Chart.yaml names this release (version X.Y.Z, appVersion vX.Y.Z), so the
# chart at a release tag deploys exactly that release's objects. A
# pre-release names itself (X.Y.Z-rc.1, vX.Y.Z-rc.1): its template may
# differ from its other pre-releases', so the chart's tag check must refuse
# their images too.
chart_field() {
	git show "$1:deploy/chart/Chart.yaml" | sed -n "s/^$2: *\"\{0,1\}\([^\"]*\)\"\{0,1\} *\$/\1/p" | head -1
}

chart_check() {
	git cat-file -e "$1:deploy/chart/Chart.yaml" 2>/dev/null || return 0
	[ "$(git rev-parse --verify --quiet "$1:deploy/chart/files/template.yaml" || true)" = "$(git rev-parse --verify --quiet "$1:deploy/template.yaml")" ] ||
		die "deploy/chart/files/template.yaml at $1 is not a copy of deploy/template.yaml. Run 'make chart' and commit the copy."
	# The gitops profile's RBAC and admission policy (from v2.2.0 on).
	if git cat-file -e "$1:deploy/rbac-gitops.yaml" 2>/dev/null; then
		[ "$(git rev-parse --verify --quiet "$1:deploy/chart/files/rbac-gitops.yaml" || true)" = "$(git rev-parse --verify --quiet "$1:deploy/rbac-gitops.yaml")" ] ||
			die "deploy/chart/files/rbac-gitops.yaml at $1 is not a copy of deploy/rbac-gitops.yaml. Run 'make chart' and commit the copy."
	fi
	cv=$(chart_field "$1" version)
	av=$(chart_field "$1" appVersion)
	[ "$cv" = "$2" ] && [ "$av" = "v$2" ] ||
		die "deploy/chart/Chart.yaml at $1 has version '$cv' and appVersion '$av'; set them to $2 and v$2 in a commit before tagging."
}

# --- check --------------------------------------------------------------------

# cmd_check VERSION [REF]: the release guard. A release vX.Y.Z needs the top
# CHANGELOG.md section [X.Y.Z] dated; a pre-release of X.Y.Z needs it
# undated ("- unreleased": the release commit dates it) and X.Y.Z above
# every release tag. Both need Chart.yaml to name VERSION itself, and a
# TEMPLATE_REVISION change since the previous RELEASE tag (pre-releases do
# not count) needs a higher MAJOR: pre-releases of one version may change
# the template among themselves, their final is checked as any release.
cmd_check() {
	version=$1
	ref=${2:-HEAD}
	require_version "$version"
	git rev-parse --verify --quiet "$ref^{commit}" >/dev/null || die "$ref is not a commit of this repository."
	plain=${version#v}
	final=$(final_of "$version")
	section=${final#v}

	top=$(changelog_top "$ref")
	if is_prerelease "$version"; then
		[ -n "$top" ] || die "CHANGELOG.md at $ref has no release section ('## [$section] - unreleased')."
		top_version=${top%% *}
		top_date=${top#* }
		[ "$top_version" = "$section" ] ||
			die "The top release section of CHANGELOG.md is [$top_version], not [$section]. A pre-release of $section needs '## [$section] - unreleased' at the top."
		[ "$top_date" = unreleased ] ||
			die "CHANGELOG.md section [$section] is dated '$top_date', but $version is a pre-release: its section reads '## [$section] - unreleased' until the release commit of $final dates it."
		# A new pre-release comes before its release. The tag pipeline of an
		# existing one (its tag already names $ref) is a re-run, which must
		# keep passing once the release exists.
		last=$(last_release)
		tagged=$(git rev-parse --verify --quiet "refs/tags/$version^{commit}" || true)
		if [ "$tagged" != "$(git rev-parse "$ref^{commit}")" ] && [ -n "$last" ] && ! version_gt "$final" "$last"; then
			die "$version is a pre-release of $final, but release $last is not lower than $final: a pre-release comes before its release. Pre-release a version above $last."
		fi
	else
		[ -n "$top" ] || die "CHANGELOG.md at $ref has no release section ('## [$plain] - YYYY-MM-DD')."
		top_version=${top%% *}
		top_date=${top#* }
		[ "$top_version" = "$plain" ] ||
			die "The top release section of CHANGELOG.md is [$top_version], not [$plain]. Add '## [$plain] - YYYY-MM-DD' above it."
		printf '%s\n' "$top_date" | grep -Eq '^[0-9]{4}-[0-9]{2}-[0-9]{2}$' ||
			die "CHANGELOG.md section [$plain] is dated '$top_date'. Replace it with the release date (YYYY-MM-DD) in a commit on main before tagging."
	fi
	[ -n "$(changelog_section "$ref" "$section")" ] || die "CHANGELOG.md section [$section] is empty."
	chart_check "$ref" "$plain"

	rev=$(template_revision "$ref")
	[ -n "$rev" ] || die "$ref has no deploy/template.yaml."
	prev=$(previous_release "$version")
	if [ -z "$prev" ]; then
		info "OK: $version, CHANGELOG.md [$section] - $top_date; no earlier release tag, so no template check (template revision $rev)."
		return 0
	fi
	prev_rev=$(template_revision "$prev")
	[ -n "$prev_rev" ] || prev_rev=none
	if [ "$rev" != "$prev_rev" ] && [ "$(major "$version")" -le "$(major "$prev")" ]; then
		next_major=v$(($(major "$prev") + 1)).0.0
		if is_prerelease "$version"; then
			die "deploy/template.yaml changed TEMPLATE_REVISION from $prev_rev ($prev, the last release) to $rev, which needs a full redeploy, so the MAJOR version must be higher than $prev's: pre-release $next_major (for example $next_major-alpha.1), not $version."
		fi
		die "deploy/template.yaml changed TEMPLATE_REVISION from $prev_rev ($prev) to $rev, which needs a full redeploy, so the MAJOR version must be higher than $prev's: release $next_major, not $version."
	fi
	info "OK: $version, CHANGELOG.md [$section] - $top_date; template revision $rev (previous release $prev: $prev_rev)."
}

# --- notes ------------------------------------------------------------------

# GitHub refuses a release body over 125000 characters ("body is too long",
# HTTP 422; v5.0.0-alpha.4, when the [5.0.0] section had grown to 144k).
# A byte is never fewer than a character, so a byte budget below that limit
# holds; the margin leaves room for the line the GitHub workflow may append
# (a draft's note). NOTES_MAX_BYTES overrides it, within NOTES_MIN_BYTES and
# NOTES_MAX_BYTES_CAP (the tests use a small one).
NOTES_MAX_BYTES_DEFAULT=120000
NOTES_MIN_BYTES=2000
NOTES_MAX_BYTES_CAP=124000

# bytes TEXT: the bytes TEXT takes when printed with its final newline
# (what cmd_notes prints; $(...) drops that newline).
bytes() { printf '%s\n' "$1" | wc -c | tr -d ' '; }

cmd_notes() {
	version=$1
	ref=${2:-HEAD}
	require_version "$version"
	final=$(final_of "$version")
	body=$(changelog_section "$ref" "${final#v}")
	[ -n "$body" ] || die "CHANGELOG.md at $ref has no section [${final#v}]."
	max=${NOTES_MAX_BYTES:-$NOTES_MAX_BYTES_DEFAULT}
	case $max in '' | *[!0-9]*) die "NOTES_MAX_BYTES must be a number of bytes (got '$max')." ;; esac
	# Decimal, whatever its leading zeros (dash reads 08 as bad octal).
	max=$(printf '%s' "$max" | sed 's/^0*//')
	max=${max:-0}
	[ "$max" -ge "$NOTES_MIN_BYTES" ] && [ "$max" -le "$NOTES_MAX_BYTES_CAP" ] ||
		die "NOTES_MAX_BYTES must be between $NOTES_MIN_BYTES and $NOTES_MAX_BYTES_CAP (got $max)."
	# The head ends with the --- separator; $(...) drops its trailing
	# newlines, put back when it is printed.
	head=$(notes_head "$version" "$ref" "$final") || exit 1
	notes=$(printf '%s\n\n%s\n' "$head" "$body")
	if [ "$(bytes "$notes")" -gt "$max" ]; then
		# Too long for a release page: keep the head whole, the sections a
		# reader must not miss (Security, Known issues), and link the full
		# section.
		url=${NOTES_CHANGELOG_URL:-${MIRROR_RELEASES_URL%/releases}/blob/$version/CHANGELOG.md}
		kept=$(printf '%s\n' "$body" | awk '
			/^### / { keep = ($0 == "### Security" || $0 == "### Known issues") }
			keep { print }')
		intro=$(notes_intro "${final#v}" "$url" "$kept")
		footer="(The rest is cut here; it is in [CHANGELOG.md of this tag]($url).)"
		notes=$(printf '%s\n\n%s\n' "$head" "$intro")
		[ -z "$kept" ] || notes=$(printf '%s\n\n%s\n' "$notes" "$kept")
		if [ "$(bytes "$notes")" -gt "$max" ]; then
			# Still too long: cut the kept sections (never the head) at the
			# last whole line outside a code block that fits, then the link.
			room=$((max - $(bytes "$head") - $(bytes "$intro") - $(bytes "$footer") - 16))
			[ "$room" -gt 0 ] || die "The notes' head alone exceeds NOTES_MAX_BYTES ($max)."
			# A code block opens with 3+ backticks or tildes and closes
			# with the same character, at least as many, and nothing else
			# (CommonMark fenced code blocks); a cut inside one would show
			# the closing link as code.
			kept=$(printf '%s\n' "$kept" | LC_ALL=C awk -v room="$room" '
				{ used += length($0) + 1; if (used > room) exit; lines[++n] = $0
				  # A fence has at most 3 leading spaces; more (or a tab) is code.
				  ind = match($0, /[^ ]/) - 1; line = (ind >= 0 && ind <= 3) ? substr($0, ind + 1) : ""
				  if (open == "") {
					if (match(line, /^(```+|~~~+)/)) { open = substr(line, 1, 1); olen = RLENGTH }
				  } else if (match(line, /^(```+|~~~+)[ \t]*$/) && substr(line, 1, 1) == open) {
					f = line; sub(/[ \t]*$/, "", f)
					if (length(f) >= olen) open = ""
				  }
				  if (open == "") safe = n }
				END { for (i = 1; i <= safe; i++) print lines[i] }')
			intro=$(notes_intro "${final#v}" "$url" "$kept")
			notes=$(printf '%s\n\n%s\n' "$head" "$intro")
			[ -z "$kept" ] || notes=$(printf '%s\n\n%s\n' "$notes" "$kept")
			notes=$(printf '%s\n\n%s\n' "$notes" "$footer")
		fi
	fi
	[ "$(bytes "$notes")" -le "$max" ] || die "The release notes are $(bytes "$notes") bytes, over NOTES_MAX_BYTES ($max)."
	printf '%s\n' "$notes"
}

# notes_intro X.Y.Z URL KEPT: the line that replaces the section, naming the
# kept sections that are printed.
notes_intro() {
	names=$(printf '%s\n' "$3" | sed -n 's/^### //p' | awk 'NR > 1 { printf " and " } { printf "%s", $0 }')
	printf 'The notes of %s so far are longer than a release page allows: the whole section is in [CHANGELOG.md of this tag](%s).' "$1" "$2"
	[ -z "$names" ] || printf ' %s follow.' "$names"
	printf '\n'
}

# notes_head VERSION REF FINAL: the notes up to the CHANGELOG section: the
# pre-release line, the install block, the clone, template, chart and image
# lines, and the --- separator.
notes_head() {
	version=$1
	ref=$2
	final=$3
	rev=$(template_revision "$ref")
	# A pre-release says so first: its notes are its release's section so far.
	if is_prerelease "$version"; then
		printf '**Pre-release of %s, not for general use.** It is for testing %s before its release; the notes below are those of %s so far. `:latest` and `:v%s` do not move to it, and the app'"'"'s update check never offers it.\n\n' \
			"${final#v}" "${final#v}" "${final#v}" "$(major "$version")"
	fi
	# The copy-paste install and upgrade block comes first, then the
	# CHANGELOG section: a long section must not bury it.
	if [ -n "${INSTALLER:-}" ]; then
		[ -f "$INSTALLER" ] || die "No installer at $INSTALLER."
		sum=$(sha256 "$INSTALLER")
		printf '**Install or upgrade without a clone** (needs `oc`, logged in as cluster-admin, and `curl`):\n\n'
		printf '```sh\ncurl -fsSLO %s\n' "${INSTALLER_URL:-<the install.sh asset of this release>}"
		printf 'echo "%s  install.sh" | sha256sum -c -   # macOS: shasum -a 256 -c\n' "$sum"
		printf 'bash install.sh --dry-run\nbash install.sh\n```\n\n'
		printf 'install.sh SHA-256: `%s`\n\n' "$sum"
	fi
	printf 'From a clone: `git checkout %s && make deploy` (first install) or `make upgrade`.\n' "$version"
	printf 'Deployment template: `deploy/template.yaml` of this tag (template revision %s).\n' "$rev"
	if git cat-file -e "$ref:deploy/chart/Chart.yaml" 2>/dev/null; then
		printf 'Argo CD: the Helm chart `deploy/chart` of this tag, with `parameters.IMAGE` set to this image by digest (`docs/GITOPS.md`).\n'
	fi
	if [ -n "${IMAGE:-}" ]; then
		printf 'Image: `%s:%s`\n' "$IMAGE" "$version"
	fi
	printf '\n---\n\n'
}

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d' ' -f1
	else
		shasum -a 256 "$1" | cut -d' ' -f1
	fi
}

# --- installer ------------------------------------------------------------------

EMBED_EOF=RHOAI_NIGHTLY_UPDATER_TEMPLATE_EOF

# cmd_installer VERSION [REF]: REF's scripts/install.sh with REF's
# deploy/template.yaml, commit, VERSION and IMAGE embedded, on stdout.
cmd_installer() {
	version=$1
	ref=${2:-HEAD}
	require_version "$version"
	commit=$(git rev-parse --verify --quiet "$ref^{commit}") || die "$ref is not a commit of this repository."
	image=${IMAGE:-}
	printf '%s\n' "$image" | grep -Eq '^[a-z0-9][a-z0-9._:/-]*$' || die "IMAGE must be set to the image repository (got '$image')."
	git cat-file -e "$commit:scripts/install.sh" 2>/dev/null || die "$ref has no scripts/install.sh."
	git cat-file -e "$commit:deploy/template.yaml" 2>/dev/null || die "$ref has no deploy/template.yaml."
	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	git show "$commit:scripts/install.sh" >"$tmp/install.sh"
	git show "$commit:deploy/template.yaml" >"$tmp/template.yaml"
	[ "$(tail -c 1 "$tmp/template.yaml" | od -An -c | tr -d ' ')" = '\n' ] || die "deploy/template.yaml must end with a newline."
	! grep -qx "$EMBED_EOF" "$tmp/template.yaml" || die "deploy/template.yaml contains the line $EMBED_EOF."
	begin=$(grep -n '^# @@EMBEDDED-RELEASE-BEGIN@@$' "$tmp/install.sh" | cut -d: -f1)
	end=$(grep -n '^# @@EMBEDDED-RELEASE-END@@$' "$tmp/install.sh" | cut -d: -f1)
	[ -n "$begin" ] && [ -n "$end" ] && [ "$begin" -lt "$end" ] || die "scripts/install.sh has no embedded-release block."
	head -n "$begin" "$tmp/install.sh"
	printf "EMBEDDED_VERSION='%s'\n" "$version"
	printf "EMBEDDED_COMMIT='%s'\n" "$commit"
	printf "EMBEDDED_IMAGE='%s'\n" "$image"
	printf 'embedded_template() {\n'
	printf "\tcat <<'%s'\n" "$EMBED_EOF"
	cat "$tmp/template.yaml"
	printf '%s\n}\n' "$EMBED_EOF"
	tail -n "+$end" "$tmp/install.sh"
}

# --- tag (make release) -------------------------------------------------------

# cmd_tag VERSION: a release is tagged on RELEASE_BRANCH (main); a
# pre-release on main or on an integ/* branch, where a major is iterated.
cmd_tag() {
	version=$1
	branch=${RELEASE_BRANCH:-main}
	remote=${RELEASE_REMOTE:-origin}
	is_release "$version" || die "Usage: make release VERSION=vX.Y.Z, or VERSION=vX.Y.Z-alpha.N (-beta.N, -rc.N) for a pre-release (got '$version')."
	[ -z "$(git status --porcelain)" ] || die "The working tree has changes; commit or stash them first."
	current=$(git symbolic-ref --quiet --short HEAD || true)
	if is_prerelease "$version"; then
		case $current in
		"$branch" | integ/?*) branch=$current ;;
		*) die "Pre-releases are tagged on $branch or an integ/* branch; this checkout is on ${current:-a detached HEAD}." ;;
		esac
	else
		[ "$current" = "$branch" ] || die "Releases are tagged on $branch; this checkout is on ${current:-a detached HEAD}."
	fi
	git fetch --quiet --tags "$remote" "$branch" || die "Cannot fetch $branch from $remote."
	[ "$(git rev-parse HEAD)" = "$(git rev-parse "$remote/$branch")" ] ||
		die "$branch is not the same commit as $remote/$branch; pull (or push) first."
	! git rev-parse --verify --quiet "refs/tags/$version" >/dev/null || die "Tag $version already exists."
	[ -z "$(git ls-remote --tags "$remote" "refs/tags/$version")" ] || die "Tag $version already exists on $remote."
	cmd_check "$version" HEAD
	if is_prerelease "$version"; then
		git tag -a "$version" -m "Pre-release $version"
	else
		git tag -a "$version" -m "Release $version"
	fi
	info "Created the annotated tag $version on $(git rev-parse --short=8 HEAD). Nothing was pushed."
	info "Push it to start the release pipeline (GitLab) and the GitHub release:"
	for r in ${RELEASE_REMOTES-origin github}; do
		if git remote get-url "$r" >/dev/null 2>&1; then
			printf '  git push %s %s\n' "$r" "$version"
		else
			printf '  git push %s %s   # no remote named %s in this clone\n' "$r" "$version" "$r"
		fi
	done
	info "To undo before pushing: git tag -d $version"
}

# --- Registry (crane) ---------------------------------------------------------

crane_cmd() {
	${CRANE:-crane} "$@"
}

# list_tags: every tag of IMAGE, one per line. A repository that does not
# exist yet has none; any other error stops the release.
list_tags() {
	if out=$(crane_cmd ls "$IMAGE" 2>&1); then
		printf '%s\n' "$out"
		return 0
	fi
	case "$out" in
	*NAME_UNKNOWN*) return 0 ;;
	esac
	die "Cannot list the tags of $IMAGE: $out"
}

has_tag() {
	printf '%s\n' "$TAGS" | grep -Fqx -- "$1"
}

# image_label REF KEY: a label of the image's config, empty when missing.
image_label() {
	config=$(crane_cmd config "$1") || die "Cannot read the configuration of $1."
	printf '%s\n' "$config" | sed -n "s/.*\"$2\": *\"\([^\"]*\)\".*/\1/p" | head -1
}

version_label() {
	image_label "$1" 'org\.opencontainers\.image\.version'
}

# decide NAME NEW CURRENT: prints "move: <why>" or "keep: <why>".
#   NAME     latest or vN
#   NEW      the version being released
#   CURRENT  the version label of the image NAME points at; "-" when the tag
#            does not exist. Images from before releases carry a commit, not
#            a version: for :latest they count as v1, and any release of the
#            same major line is newer.
# A pre-release NEW never moves either tag.
decide() {
	name=$1 new=$2 current=$3
	if is_prerelease "$new"; then
		echo "keep: $new is a pre-release; :$name moves to releases only"
		return
	fi
	if [ "$current" = "-" ]; then
		echo "move: :$name does not exist yet"
		return
	fi
	if [ "$name" = latest ]; then
		if is_release "$current"; then cur_major=$(major "$current"); else cur_major=1; fi
		if [ "$(major "$new")" != "$cur_major" ]; then
			echo "keep: :latest is on major version $cur_major; moving it to v$(major "$new") is the manual promote-latest job"
			return
		fi
	fi
	if ! is_release "$current"; then
		echo "move: :$name is a build from before releases (${current:-no version label})"
	elif version_gt "$new" "$current"; then
		echo "move: $new is newer than $current"
	else
		echo "keep: :$name is already $current, not older than $new"
	fi
}

cmd_should_move() {
	is_release "$2" || die "NEW must be a release version, not '$2'."
	decide "$1" "$2" "$3"
}

require_publish_env() {
	: "${IMAGE:?IMAGE (the repository, without a tag) is not set}"
	case "$IMAGE" in *@* | */*:*) die "IMAGE must be a repository without a tag or digest, not $IMAGE." ;; esac
}

# move_tag NAME VERSION REF: point NAME at REF when decide says so.
move_tag() {
	name=$1 version=$2 ref=$3
	if has_tag "$name"; then current=$(version_label "$IMAGE:$name"); else current=-; fi
	verdict=$(decide "$name" "$version" "$current")
	case "$verdict" in
	move:*)
		crane_cmd tag "$ref" "$name" >/dev/null
		info ":$name -> $version (${verdict#move: })"
		;;
	*) info ":$name unchanged (${verdict#keep: })" ;;
	esac
}

# cmd_publish VERSION: pushes :VERSION (written once) and the commit tag;
# for a release also :vMAJOR and :latest (decide), never for a pre-release.
cmd_publish() {
	version=$1
	require_version "$version"
	require_publish_env
	: "${CI_COMMIT_SHA:?CI_COMMIT_SHA is not set}"
	TAGS=$(list_tags)
	if has_tag "$version"; then
		built_from=$(image_label "$IMAGE:$version" 'org\.opencontainers\.image\.revision')
		[ "$built_from" = "$CI_COMMIT_SHA" ] ||
			die "$IMAGE:$version already exists (built from ${built_from:-an unknown commit}); release tags are immutable. Release a new version instead."
		info "$IMAGE:$version was already published from $CI_COMMIT_SHA (a retried job); it is kept as it is."
	else
		: "${IMAGE_TARBALL:?IMAGE_TARBALL is not set}"
		[ -f "$IMAGE_TARBALL" ] || die "No image tarball at $IMAGE_TARBALL."
		crane_cmd push "$IMAGE_TARBALL" "$IMAGE:$version" >/dev/null
		info "Pushed $IMAGE:$version."
	fi
	digest=$(crane_cmd digest "$IMAGE:$version") || die "Cannot read the digest of $IMAGE:$version."
	ref="$IMAGE@$digest"
	[ -z "${CI_COMMIT_SHORT_SHA:-}" ] || commit_tag "$ref" "$digest"
	if is_prerelease "$version"; then
		info ":v$(major "$version") and :latest unchanged ($version is a pre-release; they move to releases only)"
	else
		move_tag "v$(major "$version")" "$version" "$ref"
		move_tag latest "$version" "$ref"
	fi
	info "Published $ref as :$version."
}

# commit_tag REF DIGEST (release pipeline): the 8-character commit tag is
# written once, by whichever pipeline (main or release) publishes first. An
# existing tag is kept when it is the same image or another build of the
# same commit (normally main's: its VERSION differs, so its digest does);
# one from another commit stops the job. Nothing is moved to it here: the
# release tags point at this pipeline's own image.
commit_tag() {
	ref=$1 digest=$2 short=$CI_COMMIT_SHORT_SHA
	if ! has_tag "$short"; then
		crane_cmd tag "$ref" "$short" >/dev/null
		info ":$short -> $digest"
		return 0
	fi
	existing=$(crane_cmd digest "$IMAGE:$short") || die "Cannot read the digest of $IMAGE:$short."
	if [ "$existing" = "$digest" ]; then
		info ":$short unchanged (already this image)"
		return 0
	fi
	built_from=$(image_label "$IMAGE:$short" 'org\.opencontainers\.image\.revision')
	[ "$built_from" = "$CI_COMMIT_SHA" ] ||
		die "$IMAGE:$short exists from ${built_from:-an unknown commit}, not $CI_COMMIT_SHA; commit tags are written once."
	info ":$short unchanged (an earlier build of this commit; commit tags are written once)"
}

# The tip of the default branch, from the Git smart HTTP ref advertisement
# (MAIN_TIP overrides it in tests).
default_branch_tip() {
	if [ -n "${MAIN_TIP:-}" ]; then
		printf '%s\n' "$MAIN_TIP"
		return 0
	fi
	curl -sSf --max-time 30 -u "gitlab-ci-token:$CI_JOB_TOKEN" \
		"$CI_SERVER_URL/$CI_PROJECT_PATH.git/info/refs?service=git-upload-pack" |
		sed -n "s|^[0-9a-f]\{4\}\([0-9a-f]\{40\}\) refs/heads/$CI_DEFAULT_BRANCH\$|\1|p"
}

# push_tarball TAG DIGEST: push IMAGE_TARBALL as IMAGE:TAG and check that the
# registry holds DIGEST under it.
push_tarball() {
	crane_cmd push "$IMAGE_TARBALL" "$IMAGE:$1" >/dev/null
	pushed=$(crane_cmd digest "$IMAGE:$1") || die "Cannot read the digest of $IMAGE:$1."
	[ "$pushed" = "$2" ] || die "$IMAGE:$1 is $pushed after the push, not $2 (the image this pipeline built)."
}

# main_commit_tag DIGEST (main pipeline): the commit tag is this pipeline's
# image (DIGEST), pushed when the tag does not exist. An existing tag is kept
# only when it is that same image, or the release image of this commit that
# a tag pipeline published first (its :vX.Y.Z has the same digest; release
# tags are written by CI only). Anything else, such as a workstation push or
# an earlier build of this commit, stops the job: publish-main adopts no
# image it did not build.
main_commit_tag() {
	digest=$1 short=$CI_COMMIT_SHORT_SHA
	if ! has_tag "$short"; then
		push_tarball "$short" "$digest"
		info "Pushed $IMAGE:$short ($digest)."
		return 0
	fi
	existing=$(crane_cmd digest "$IMAGE:$short") || die "Cannot read the digest of $IMAGE:$short."
	if [ "$existing" = "$digest" ]; then
		info ":$short unchanged (already this image)"
		return 0
	fi
	built_from=$(image_label "$IMAGE:$short" 'org\.opencontainers\.image\.revision')
	[ "$built_from" = "$CI_COMMIT_SHA" ] ||
		die "$IMAGE:$short exists from ${built_from:-an unknown commit}, not $CI_COMMIT_SHA; commit tags are written once."
	release=$(version_label "$IMAGE:$short")
	if is_release "$release" && has_tag "$release" &&
		[ "$(crane_cmd digest "$IMAGE:$release" || true)" = "$existing" ]; then
		info ":$short unchanged (the $release image of this commit, published first by its tag pipeline)"
		return 0
	fi
	die "$IMAGE:$short exists ($existing, version label '${release:-none}') but is not the image this pipeline built ($digest) nor a release image of this commit. publish-main adopts no image it did not build: if it is a workstation push or an earlier build of this commit, check it, delete the tag in the registry and retry this job. :main was not moved."
}

# cmd_publish_main: a main pipeline publishes its image tarball as the
# write-once commit tag (main_commit_tag), and pushes the same image as :main
# only while the commit is still the tip of the default branch, so a late or
# retried pipeline of an older commit cannot move :main back. :main is always
# this pipeline's own image, never one found in the registry. Never :latest.
cmd_publish_main() {
	require_publish_env
	: "${CI_COMMIT_SHA:?}" "${CI_COMMIT_SHORT_SHA:?}" "${IMAGE_TARBALL:?IMAGE_TARBALL is not set}"
	[ -f "$IMAGE_TARBALL" ] || die "No image tarball at $IMAGE_TARBALL."
	TAGS=$(list_tags)
	built=$(crane_cmd digest --tarball "$IMAGE_TARBALL") || die "Cannot read the digest of $IMAGE_TARBALL."
	main_commit_tag "$built"
	tip=$(default_branch_tip) || true
	[ -n "$tip" ] || die "Cannot read the tip of ${CI_DEFAULT_BRANCH:-the default branch}; :main was not moved (a retry checks again)."
	if [ "$tip" = "$CI_COMMIT_SHA" ]; then
		push_tarball main "$built"
		info ":main -> $CI_COMMIT_SHORT_SHA ($built)"
	else
		info "$CI_COMMIT_SHA is no longer the tip ($tip); :main unchanged."
	fi
}

# cmd_wait_image VERSION: waits until IMAGE:VERSION exists and was built from
# the commit of tag VERSION (its revision label), reading anonymously.
# Gives up after WAIT_SECONDS (default 1800), checking every WAIT_INTERVAL
# (default 30) seconds. The GitHub release uses it, so it never publishes
# an installer for an image GitLab has not published.
cmd_wait_image() {
	version=$1
	require_version "$version"
	require_publish_env
	commit=$(git rev-parse --verify --quiet "$version^{commit}") || die "Tag $version is not in this repository."
	deadline=$(($(date +%s) + ${WAIT_SECONDS:-1800}))
	while :; do
		if config=$(crane_cmd config "$IMAGE:$version" 2>/dev/null); then
			built_from=$(printf '%s\n' "$config" | sed -n 's/.*"org\.opencontainers\.image\.revision": *"\([^"]*\)".*/\1/p' | head -1)
			if [ "$built_from" = "$commit" ]; then
				info "$IMAGE:$version is published, built from $commit."
				return 0
			fi
			[ -z "$built_from" ] || die "$IMAGE:$version was built from $built_from, not $commit."
		fi
		[ "$(date +%s)" -lt "$deadline" ] || die "$IMAGE:$version did not appear within ${WAIT_SECONDS:-1800} seconds."
		info "Waiting for $IMAGE:$version..."
		sleep "${WAIT_INTERVAL:-30}"
	done
}

cmd_promote_latest() {
	version=$1
	require_version "$version"
	is_final "$version" || die "$version is a pre-release; :latest moves to releases (vX.Y.Z) only. Nothing was changed."
	require_publish_env
	TAGS=$(list_tags)
	has_tag "$version" || die "$IMAGE:$version does not exist; the release job publishes it first."
	if has_tag latest; then previous=$(version_label "$IMAGE:latest"); else previous=""; fi
	digest=$(crane_cmd digest "$IMAGE:$version") || die "Cannot read the digest of $IMAGE:$version."
	crane_cmd tag "$IMAGE@$digest" latest >/dev/null
	info "Moved $IMAGE:latest from ${previous:-nothing} to $version ($digest)."
	info "Deployments that pull :latest get $version on their next restart; they need the template of $version (make upgrade from a $version checkout)."
}

# --- GitLab Release -------------------------------------------------------------

# json_string TEXT: TEXT as a JSON string.
json_string() {
	printf '%s\n' "$1" | tr -d '\r' |
		sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' -e 's/	/\\t/g' |
		awk 'BEGIN { printf "%s", "\"" } NR > 1 { printf "%s", "\\n" } { printf "%s", $0 } END { printf "%s", "\"" }'
}

# cmd_gitlab_release VERSION: the GitLab Release of a release tag. GitLab
# Releases have no pre-release flag (Releases API, "Create a release":
# tag_name, name, description, ..., released_at), so a pre-release says so
# in its name ("v1.2.3-rc.1 (pre-release)") and in the first line of its
# notes.
cmd_gitlab_release() {
	version=$1
	require_version "$version"
	title=$version
	! is_prerelease "$version" || title="$version (pre-release)"
	: "${CI_API_V4_URL:?}" "${CI_PROJECT_ID:?}" "${CI_JOB_TOKEN:?}" "${CI_PROJECT_URL:?}"
	api="$CI_API_V4_URL/projects/$CI_PROJECT_ID/releases"
	code=$(curl -sS -o /dev/null -w '%{http_code}' --header "JOB-TOKEN: $CI_JOB_TOKEN" "$api/$version") || code=000
	case "$code" in
	200)
		info "The GitLab Release $version exists already; leaving it."
		return 0
		;;
	404) ;;
	*) die "Cannot check for the GitLab Release $version (HTTP $code)." ;;
	esac
	: "${INSTALLER:?INSTALLER (the generated install.sh) is not set}"
	: "${INSTALLER_JOB_ID:?INSTALLER_JOB_ID (the job that built install.sh) is not set}"
	# The link names the job that built this install.sh (its artifact is kept
	# forever), not "the latest job of this ref", which a retry would change;
	# the checksum in the notes is of this same file. The Release also serves
	# it under a permanent URL: <project>/-/releases/<tag>/downloads/install.sh
	artifact_url="$CI_PROJECT_URL/-/jobs/$INSTALLER_JOB_ID/artifacts/raw/$INSTALLER"
	# The notes' curl command needs an anonymous download. The canonical
	# project is not public (its release assets redirect to the sign-in
	# page), so its notes point at the public GitHub mirror's asset: the
	# installer is generated from the tag alone, so it is the same file and
	# the checksum below holds (v2.0.0: b08dd37d… from both CI systems).
	if [ -z "${INSTALLER_URL:-}" ] && [ "$CI_PROJECT_URL" = "$CANONICAL_PROJECT_URL" ]; then
		INSTALLER_URL=$MIRROR_RELEASES_URL/download/$version/install.sh
	fi
	INSTALLER_URL=${INSTALLER_URL:-$CI_PROJECT_URL/-/releases/$version/downloads/install.sh}
	notes=$(cmd_notes "$version" HEAD)
	rev=$(template_revision HEAD)
	tmp=$(mktemp)
	trap 'rm -f "$tmp"' EXIT
	printf '{"tag_name":%s,"name":%s,"description":%s,"assets":{"links":[{"name":%s,"url":%s,"direct_asset_path":"/install.sh","link_type":"package"},{"name":%s,"url":%s,"link_type":"other"}]}}\n' \
		"$(json_string "$version")" "$(json_string "$title")" "$(json_string "$notes")" \
		"$(json_string "install.sh (SHA-256 $(sha256 "$INSTALLER"))")" "$(json_string "$artifact_url")" \
		"$(json_string "deploy/template.yaml (template revision $rev)")" \
		"$(json_string "$CI_PROJECT_URL/-/raw/$version/deploy/template.yaml")" >"$tmp"
	curl -sS --fail-with-body -o /dev/null --header "JOB-TOKEN: $CI_JOB_TOKEN" \
		--header "Content-Type: application/json" --data "@$tmp" "$api" ||
		die "Creating the GitLab Release $version failed."
	info "Created the GitLab Release $title."
}

# --- kind -----------------------------------------------------------------------

# cmd_kind VERSION: "release" or "prerelease" (the GitHub release workflow
# marks a pre-release); anything else stops.
cmd_kind() {
	require_version "$1"
	if is_prerelease "$1"; then echo prerelease; else echo release; fi
}

# --- main -----------------------------------------------------------------------

usage() {
	sed -n '3,/^set -eu/p' "$0" | sed -e '$d' -e 's/^# \{0,1\}//' >&2
	exit 2
}

[ $# -ge 1 ] || usage
cmd=$1
shift
case "$cmd" in
check) [ $# -ge 1 ] || usage; cmd_check "$@" ;;
notes) [ $# -ge 1 ] || usage; cmd_notes "$@" ;;
installer) [ $# -ge 1 ] || usage; cmd_installer "$@" ;;
tag) [ $# -eq 1 ] || usage; cmd_tag "$1" ;;
publish) [ $# -eq 1 ] || usage; cmd_publish "$1" ;;
promote-latest) [ $# -eq 1 ] || usage; cmd_promote_latest "$1" ;;
publish-main) [ $# -eq 0 ] || usage; cmd_publish_main ;;
wait-image) [ $# -eq 1 ] || usage; cmd_wait_image "$1" ;;
gitlab-release) [ $# -eq 1 ] || usage; cmd_gitlab_release "$1" ;;
kind) [ $# -eq 1 ] || usage; cmd_kind "$1" ;;
should-move) [ $# -eq 3 ] || usage; cmd_should_move "$@" ;;
*) usage ;;
esac
