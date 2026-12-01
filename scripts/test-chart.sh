#!/usr/bin/env bash
# shellcheck disable=SC2015,SC2016 # pass never fails; a quoted $ is a literal placeholder
# Tests for the Helm chart deploy/chart (docs/GITOPS.md). Offline: helm
# lints and renders the chart locally; nothing talks to a cluster.
#   bash scripts/test-chart.sh
# Needs helm 3.16 or newer. Without helm the copy and version checks still
# run and the rest is skipped, except in CI (CI is set) or with REQUIRE_HELM=1,
# where it fails.
set -Eeuo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
SRC=$(cd "$HERE/.." && pwd)
CHART="$SRC/deploy/chart"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
FAILED=0
PASSED=0
fail() {
	printf 'FAIL: %s\n' "$*" >&2
	FAILED=$((FAILED + 1))
}
pass() { PASSED=$((PASSED + 1)); }
expect_eq() { if [ "$2" = "$3" ]; then pass; else fail "$1: want '$2', got '$3'"; fi; }
finish() {
	printf '%d passed, %d failed\n' "$PASSED" "$FAILED"
	[ "$FAILED" -eq 0 ]
}

# --- Without helm ---------------------------------------------------------------

# The chart reads a copy of the Template (Helm reads files inside the chart
# only); `make chart` writes it.
cmp -s "$SRC/deploy/template.yaml" "$CHART/files/template.yaml" && pass ||
	fail "deploy/chart/files/template.yaml differs from deploy/template.yaml; run 'make chart'"
cmp -s "$SRC/deploy/rbac-gitops.yaml" "$CHART/files/rbac-gitops.yaml" && pass ||
	fail "deploy/chart/files/rbac-gitops.yaml differs from deploy/rbac-gitops.yaml; run 'make chart'"

# The chart's version is the release it belongs to: the top CHANGELOG section
# (dated or not; scripts/release.sh check enforces it at the tag), or a
# pre-release of it (X.Y.Z-alpha.N, -beta.N, -rc.N) from that pre-release's
# commit until the next one or the release.
chart_field() { sed -n "s/^$1: *\"\{0,1\}\([^\"]*\)\"\{0,1\} *$/\1/p" "$CHART/Chart.yaml" | sed -n 1p; }
top=$(sed -n 's/^## \[\([0-9][0-9.]*\)\].*/\1/p' "$SRC/CHANGELOG.md" | sed -n 1p)
chart_version=$(chart_field version)
[[ $chart_version =~ ^${top//./\\.}(-(alpha|beta|rc)\.[1-9][0-9]*)?$ ]] && pass ||
	fail "Chart.yaml version is '$chart_version', not the top CHANGELOG section $top or a pre-release of it ($top-rc.1)"
expect_eq "Chart.yaml appVersion" "v$chart_version" "$(chart_field appVersion)"

if ! command -v helm >/dev/null 2>&1; then
	if [ -n "${CI:-}" ] || [ "${REQUIRE_HELM:-}" = 1 ]; then
		fail "helm is not installed; CI installs it (HELM_VERSION in .gitlab-ci.yml and .github/workflows/ci.yml)"
	else
		printf 'SKIP: helm is not installed, so the chart was not rendered (https://helm.sh/docs/intro/install/).\n' >&2
	fi
	finish
	exit
fi
helm_version=$(helm version --template '{{.Version}}')
[[ $helm_version =~ ^v3\.(1[6-9]|[2-9][0-9])\. ]] && pass || fail "helm $helm_version: these tests need helm 3.16 or newer (--skip-schema-validation)"

# --- The Template, read by Helm itself ------------------------------------------

# A throwaway chart lists what the Template and the schema hold, with Helm's
# own YAML and JSON parsers, so the expectations below do not depend on the
# chart under test.
INSPECT="$WORK/inspect"
mkdir -p "$INSPECT/templates"
printf 'apiVersion: v2\nname: inspect\nversion: 0.0.0\n' >"$INSPECT/Chart.yaml"
cp "$SRC/deploy/template.yaml" "$INSPECT/template.yaml"
cp "$SRC/deploy/rbac-gitops.yaml" "$INSPECT/rbac-gitops.yaml"
cp "$CHART/values.schema.json" "$INSPECT/schema.json"
cat >"$INSPECT/templates/list.yaml" <<'EOF'
{{- $t := .Files.Get "template.yaml" | fromYaml }}
{{- range $t.objects }}
# object {{ .kind }}/{{ .metadata.name }}/{{ .metadata.namespace | default "" }}
{{- end }}
{{- $g := .Files.Get "rbac-gitops.yaml" | fromYaml }}
{{- range $g.objects }}
# gitops-object {{ .kind }}/{{ .metadata.name }}/{{ .metadata.namespace | default "" }}
{{- end }}
{{- range $g.parameters }}
# gitops-parameter {{ .name }} {{ .value | default "" }}
{{- end }}
{{- range $t.parameters }}
# parameter {{ .name }} {{ if .required }}required{{ else }}optional{{ end }} {{ .value | default "" }}
{{- end }}
{{- $s := .Files.Get "schema.json" | fromJson }}
{{- range $k, $_ := $s.properties.parameters.properties }}
# schema {{ $k }}
{{- end }}
EOF
INFO=$(helm template inspect "$INSPECT" 2>&1) || fail "inspect: $INFO"
template_objects=$(sed -n 's/^# object //p' <<<"$INFO")
template_params=$(sed -n 's/^# parameter \([^ ]*\).*/\1/p' <<<"$INFO" | sort)
[ "$(wc -l <<<"$template_objects")" -ge 10 ] && pass || fail "inspect: the Template lists only: $template_objects"
expect_eq "values.schema.json lists exactly the Template's parameters" "$template_params" "$(sed -n 's/^# schema //p' <<<"$INFO" | sort)"
expect_eq "the Template's required parameters" "IMAGE" "$(sed -n 's/^# parameter \([^ ]*\) required.*/\1/p' <<<"$INFO")"
default_of() { sed -n "s/^# parameter $1 [a-z]* //p" <<<"$INFO"; }
gitops_objects=$(sed -n 's/^# gitops-object //p' <<<"$INFO")
grep -q '^ValidatingAdmissionPolicy/' <<<"$gitops_objects" && grep -q '^ValidatingAdmissionPolicyBinding/' <<<"$gitops_objects" && pass ||
	fail "inspect: deploy/rbac-gitops.yaml lists no admission policy: $gitops_objects"
expect_eq "rbac-gitops.yaml: OPERATOR_NAMESPACE" "redhat-ods-operator" "$(sed -n 's/^# gitops-parameter OPERATOR_NAMESPACE //p' <<<"$INFO")"
expect_eq "the Template's PROFILE defaults to full (empty)" "" "$(default_of PROFILE)"

# expected_objects NAMESPACE APP_NAME [SESSION CONSOLELINK [PROFILE [OAUTHCLIENT]]]:
# Kind/name/namespace of every object a render should have, sorted: the
# Template's with its placeholders replaced (without its RBAC objects in the
# gitops profile, the default, which adds deploy/rbac-gitops.yaml's), then
# the hooks that are on (1, the default). The OAuth client hooks exist in
# the full profile only: the gitops profile signs in through the
# ServiceAccount.
expected_objects() {
	local ns=$1 app=$2 session=${3:-1} link=${4:-1} profile=${5:-gitops} oauth=${6:-1} removal=${7:-1} objects=$template_objects
	if [ "$profile" = gitops ]; then
		objects=$(grep -vE '^(ClusterRole|ClusterRoleBinding|Role|RoleBinding)/' <<<"$template_objects"; printf '%s\n' "$gitops_objects")
	fi
	{
		sed -e "s/\${NAMESPACE}/$ns/g" -e "s/\${APP_NAME}/$app/g" \
			-e "s/\${PULL_SECRET_NAMESPACE}/$(default_of PULL_SECRET_NAMESPACE)/g" \
			-e "s/\${OPERATOR_NAMESPACE}/redhat-ods-operator/g" \
			-e "s/\${MARKETPLACE_NAMESPACE}/$(default_of MARKETPLACE_NAMESPACE)/g" \
			-e "s/\${INGRESS_NAMESPACE}/$(default_of INGRESS_NAMESPACE)/g" \
			-e "s/\${INGRESS_OPERATOR_NAMESPACE}/$(default_of INGRESS_OPERATOR_NAMESPACE)/g" <<<"$objects"
		if [ "$session" = 1 ]; then
			printf '%s\n' "ServiceAccount/$app-session-secret/$ns" "Role/$app-session-secret/$ns" \
				"RoleBinding/$app-session-secret/$ns" "Job/$app-session-secret/$ns"
		fi
		if [ "$oauth" = 1 ] && [ "$profile" = full ]; then
			printf '%s\n' "ServiceAccount/$app-oauth-secret/$ns" "Role/$app-oauth-secret/$ns" \
				"RoleBinding/$app-oauth-secret/$ns" "Job/$app-oauth-secret/$ns" \
				"ServiceAccount/$app-oauthclient/$ns" "Role/$app-oauthclient/$ns" "RoleBinding/$app-oauthclient/$ns" \
				"ClusterRole/$app-$ns-oauthclient/" "ClusterRoleBinding/$app-$ns-oauthclient/" "Job/$app-oauthclient/$ns"
			if [ "$removal" = 1 ]; then
				printf '%s\n' "ServiceAccount/$app-oauthclient-removal/$ns" "Role/$app-oauthclient-removal/$ns" \
					"RoleBinding/$app-oauthclient-removal/$ns" "ClusterRole/$app-$ns-oauthclient-removal/" \
					"ClusterRoleBinding/$app-$ns-oauthclient-removal/" "Job/$app-oauthclient-removal/$ns"
			fi
		fi
		if [ "$link" = 1 ]; then
			printf '%s\n' "ServiceAccount/$app-consolelink/$ns" "Role/$app-consolelink/$ns" \
				"RoleBinding/$app-consolelink/$ns" "ClusterRole/$app-$ns-consolelink/" \
				"ClusterRoleBinding/$app-$ns-consolelink/" "Job/$app-consolelink/$ns"
		fi
	} | sort
}

# --- Rendering ------------------------------------------------------------------

DIGEST="sha256:$(printf 'a%.0s' $(seq 64))"
VERSION=v$(chart_field version)
IMAGE="quay.io/example/app:$VERSION@$DIGEST"
PROXY="registry.redhat.io/openshift4/ose-oauth-proxy-rhel9:v4.19@sha256:$(printf 'b%.0s' $(seq 64))"
# The two required values: both images by digest.
BASE=(--set "parameters.IMAGE=$IMAGE" --set "parameters.OAUTH_PROXY_IMAGE=$PROXY")
OUT="$WORK/out.yaml"

# render ARGS...: helm template of the chart into $OUT (stdout and stderr).
render() { helm template rnu "$CHART" "$@" >"$OUT" 2>&1; }

# objects: Kind/name/namespace of every document in $OUT, sorted. The chart
# prints objects with toYaml (sorted keys, two-space indent), so the
# metadata keys are the two-space lines under "metadata:".
objects() {
	awk '
		function flush() { if (kind != "") print kind "/" name "/" ns; kind = name = ns = ""; meta = 0 }
		/^---/ { flush(); next }
		/^kind: / { kind = $2 }
		/^metadata:/ { meta = 1; next }
		/^[^ #]/ { meta = 0 }
		meta && /^  name: / { name = $2; gsub(/"/, "", name) }
		meta && /^  namespace: / { ns = $2; gsub(/"/, "", ns) }
		END { flush() }' "$OUT" | sort
}

# expect_render NAME ARGS...: the render succeeds.
expect_render() {
	local name=$1
	shift
	if render "$@"; then pass; else fail "$name: render failed: $(cat "$OUT")"; fi
}
# expect_render_fail NAME TEXT ARGS...: the render fails and prints TEXT.
expect_render_fail() {
	local name=$1 text=$2
	shift 2
	if render "$@"; then
		fail "$name: expected the render to fail"
	elif grep -qF -- "$text" "$OUT"; then
		pass
	else
		fail "$name: expected '$text' in: $(cat "$OUT")"
	fi
}

if helm lint --strict "$CHART" --namespace rhoai-nightly-updater "${BASE[@]}" >"$WORK/lint" 2>&1; then pass; else fail "helm lint: $(cat "$WORK/lint")"; fi

# Only the required values set (the two images): every Template object
# once, with the Template's other defaults, in the release namespace, and
# the two hooks.
expect_render "required values only" --namespace rhoai-nightly-updater "${BASE[@]}"
expect_eq "required values only: the objects" "$(expected_objects rhoai-nightly-updater rhoai-nightly-updater)" "$(objects)"
expect_eq "required values only: each object once" "" "$(objects | uniq -d)"
# (The hook Jobs' shell scripts use ${...} themselves.)
helm template rnu "$CHART" --namespace rhoai-nightly-updater "${BASE[@]}" --show-only templates/objects.yaml >"$WORK/objects.yaml" 2>&1 || true
grep -qF '${' "$WORK/objects.yaml" && fail "required values only: a placeholder is left: $(grep -F '${' "$WORK/objects.yaml")" || pass
grep -qx "        image: $IMAGE" "$OUT" && pass || fail "required values only: the app image is not IMAGE"
grep -qx "        image: $PROXY" "$OUT" && pass || fail "required values only: the oauth-proxy image is not OAUTH_PROXY_IMAGE"
grep -qx '          value: gitops' <<<"$(grep -A1 -x '        - name: INSTALL_METHOD' "$OUT")" && pass || fail "required values only: INSTALL_METHOD is not gitops"
grep -qx "          value: $(default_of IMAGE_REPOSITORY)" <<<"$(grep -A1 -x '        - name: IMAGE_REPOSITORY' "$OUT")" && pass || fail "required values only: IMAGE_REPOSITORY is not the Template's default"
# Every image of the render is pinned by digest, the hooks' included.
expect_eq "every image by digest" "" "$(grep -E '^ *image: ' "$OUT" | grep -vE '@sha256:[0-9a-f]{64}"?$' || true)"

# --- Profiles -------------------------------------------------------------------

# doc NAME: the rendered document of that kind/name from $OUT.
doc() { awk -v want="$1" '/^---/ { if (keep) exit; buf = ""; next } { buf = buf $0 "\n" } /^kind: / { k = $2 } /^  name: / && k "/" $2 == want { keep = 1 } END { if (keep) printf "%s", buf }' "$OUT"; } # safe-early-reader: reads the file $OUT, not a pipe
# The default, profile gitops: PROFILE=gitops, the gitops RBAC (reads only
# cluster-wide, no Secret writes), the admission policy before the
# Deployment, bound to the app's ServiceAccount.
expect_render "profile gitops (default)" --namespace ns1 "${BASE[@]}"
grep -qx '          value: gitops' <<<"$(grep -A1 -x '        - name: PROFILE' "$OUT")" && pass || fail "profile gitops: PROFILE is not gitops"
expect_eq "profile gitops: the objects" "$(expected_objects ns1 rhoai-nightly-updater)" "$(objects)"
cluster_role=$(doc ClusterRole/rhoai-nightly-updater-ns1)
[ -n "$cluster_role" ] && pass || fail "profile gitops: no ClusterRole"
expect_eq "profile gitops: cluster-wide verbs are reads" "" "$(grep -A3 'verbs:' <<<"$cluster_role" | grep -E '^ *- (create|patch|update|delete|deletecollection|"\*")$' || true)"
grep -qE '^ *- secrets$' <<<"$cluster_role" && fail "profile gitops: the ClusterRole names secrets" || pass
policy=$(doc ValidatingAdmissionPolicy/rhoai-nightly-updater-ns1-gitops)
grep -qx 'apiVersion: admissionregistration.k8s.io/v1' <<<"$policy" && pass || fail "profile gitops: the policy is not admissionregistration.k8s.io/v1"
grep -qF "request.userInfo.username == 'system:serviceaccount:ns1:rhoai-nightly-updater'" <<<"$policy" && pass || fail "profile gitops: the policy does not match the app's ServiceAccount: $policy"
grep -qx '  failurePolicy: Fail' <<<"$policy" && pass || fail "profile gitops: failurePolicy is not Fail"
grep -qF 'argocd.argoproj.io/sync-wave: "-1"' <<<"$policy" && pass || fail "profile gitops: the policy is not in wave -1"
# (toYaml folds long expressions; join the lines first.)
policy_text=$(tr '\n' ' ' <<<"$policy" | tr -s ' ')
grep -qF "request.namespace == 'redhat-ods-operator'" <<<"$policy_text" && grep -qF "object.spec.sourceNamespace == 'openshift-marketplace'" <<<"$policy_text" && pass ||
	fail "profile gitops: the namespaces were not substituted into the policy"
binding=$(doc ValidatingAdmissionPolicyBinding/rhoai-nightly-updater-ns1-gitops)
grep -qx '  policyName: rhoai-nightly-updater-ns1-gitops' <<<"$binding" && grep -qx '  - Deny' <<<"$(grep -A1 -x '  validationActions:' <<<"$binding")" && pass ||
	fail "profile gitops: the binding: $binding"
grep -qF 'argocd.argoproj.io/sync-wave: "-1"' <<<"$binding" && pass || fail "profile gitops: the binding is not in wave -1"

# The app checks the policy by the name the policy has, and the
# Subscription env allowlist reaches both the app and the policy.
grep -qx '          value: rhoai-nightly-updater-ns1-gitops' <<<"$(grep -A1 -x '        - name: GITOPS_ADMISSION_POLICY' "$OUT")" && pass || fail "profile gitops: GITOPS_ADMISSION_POLICY is not the policy's name"
grep -qx '          value: DISABLE_DSC_CONFIG' <<<"$(grep -A1 -x '        - name: SUBSCRIPTION_ENV_ALLOWLIST' "$OUT")" && pass || fail "profile gitops: the default allowlist is not DISABLE_DSC_CONFIG"
# (toYaml single-quotes the expression and doubles its own quotes.)
grep -qF "'''DISABLE_DSC_CONFIG''.split('','')'" <<<"$policy_text" && pass || fail "profile gitops: the policy does not read the allowlist: $policy_text"
grep -qF "request.resource.resource != 'catalogsources'" <<<"$policy_text" && pass || fail "profile gitops: the policy does not deny CatalogSource writes"
expect_eq "profile gitops: no CatalogSource write verb anywhere" "" "$(grep -B1 -A4 -E '^ *- catalogsources$' "$OUT" | grep -E '^ *- (create|patch|update|delete)$' || true)"
expect_render "profile gitops: two allowed variables" --namespace ns1 "${BASE[@]}" --set 'gitops.subscriptionEnvAllowlist={DISABLE_DSC_CONFIG,FOO_BAR}'
grep -qx '          value: DISABLE_DSC_CONFIG,FOO_BAR' <<<"$(grep -A1 -x '        - name: SUBSCRIPTION_ENV_ALLOWLIST' "$OUT")" && pass || fail "profile gitops: the allowlist is not joined with commas"
expect_render_fail "an allowlist entry that is not a name (schema)" "subscriptionEnvAllowlist" --namespace ns1 "${BASE[@]}" --set "gitops.subscriptionEnvAllowlist={A','B}"
expect_render_fail "an allowlist entry that is not a name (template)" "is not an environment variable name" --skip-schema-validation --namespace ns1 "${BASE[@]}" --set "gitops.subscriptionEnvAllowlist={x'y}"
expect_render_fail "parameters.SUBSCRIPTION_ENV_ALLOWLIST (template)" "parameters.SUBSCRIPTION_ENV_ALLOWLIST is set by the chart" --skip-schema-validation --namespace ns1 "${BASE[@]}" --set parameters.SUBSCRIPTION_ENV_ALLOWLIST=X

# sign_in: the oauth-proxy arguments that choose the OAuth client and scope,
# the OAuth client Secret's volume, and the ServiceAccount's redirect
# reference, of the render in $OUT.
sign_in() {
	grep -E -e '^ *- --(client-id|client-secret|client-secret-file|scope|openshift-service-account)=' \
		-e 'secretName: .*-oauth-client$' -e 'oauth-redirectreference' "$OUT" | sed 's/^ *//'
}
# The gitops profile signs in as 3.x did: the ServiceAccount is the OAuth
# client (its token the secret, the Route its redirect), with the scopes an
# OpenShift ServiceAccount client may have; nothing there acts with the
# user's token. No OAuthClient, no client Secret, no hook with a right on
# OAuthClients.
expect_render "profile gitops: sign-in" --namespace ns1 "${BASE[@]}" --set parameters.APP_NAME=upd
expect_eq "profile gitops: the ServiceAccount is the OAuth client" "$(printf '%s\n' \
	"serviceaccounts.openshift.io/oauth-redirectreference.primary: '{\"kind\":\"OAuthRedirectReference\",\"apiVersion\":\"v1\",\"reference\":{\"kind\":\"Route\",\"name\":\"upd\"}}'" \
	'- --openshift-service-account=upd' \
	'- --scope=user:info user:check-access')" "$(sign_in)"
grep -qE 'oauthclients|OAuthClient|user:full|oauth-client|/etc/proxy/oauth' "$OUT" && fail "profile gitops: something of the OAuthClient sign-in is left: $(grep -nE 'oauthclients|OAuthClient|user:full|oauth-client|/etc/proxy/oauth' "$OUT")" || pass
expect_eq "profile gitops: the OAuth client hooks" "" "$(objects | grep -E 'oauth' || true)"
expect_render "profile gitops: sign-in with gitops.oauthClient.enabled=false" --namespace ns1 "${BASE[@]}" --set parameters.APP_NAME=upd --set gitops.oauthClient.enabled=false
grep -qF -- '- --openshift-service-account=upd' "$OUT" && pass || fail "profile gitops, oauthClient off: not the ServiceAccount sign-in"

# profile full: the Template as install.sh applies it, RBAC included, no
# admission policy.
expect_render "profile full" --namespace ns1 "${BASE[@]}" --set profile=full
expect_eq "profile full: the objects" "$(expected_objects ns1 rhoai-nightly-updater 1 1 full)" "$(objects)"
grep -qx '          value: full' <<<"$(grep -A1 -x '        - name: PROFILE' "$OUT")" && pass || fail "profile full: PROFILE is not full"
grep -q 'ValidatingAdmissionPolicy' "$OUT" && fail "profile full: an admission policy is rendered" || pass
grep -qE '^ *- secrets$' <<<"$(doc ClusterRole/rhoai-nightly-updater-ns1)" && pass || fail "profile full: not the Template's ClusterRole"
# The full profile renders the Template's objects exactly as before.
helm template rnu "$CHART" --namespace ns1 "${BASE[@]}" --set profile=full --show-only templates/objects.yaml >"$WORK/full.yaml" 2>&1 || true
expect_eq "profile full: the Template's RBAC objects" "$(grep -cE '^kind: (ClusterRole|ClusterRoleBinding|Role|RoleBinding)$' "$WORK/full.yaml")" \
	"$(grep -cE '^(ClusterRole|ClusterRoleBinding|Role|RoleBinding)/' <<<"$template_objects")"
# The full profile signs in through the install's OAuthClient with user:full,
# as install.sh's: the Template's arguments, unchanged.
expect_render "profile full: sign-in" --namespace ns1 "${BASE[@]}" --set parameters.APP_NAME=upd --set profile=full
expect_eq "profile full: the OAuthClient upd-ns1 with user:full" "$(printf '%s\n' \
	'- --client-id=upd-ns1' '- --client-secret-file=/etc/proxy/oauth/client-secret' '- --scope=user:full' 'secretName: upd-oauth-client')" "$(sign_in)"

expect_render_fail "an unknown profile (schema)" "profile" --namespace ns1 "${BASE[@]}" --set profile=readonly
expect_render_fail "an unknown profile (template)" "profile must be gitops or full" --skip-schema-validation --namespace ns1 "${BASE[@]}" --set profile=readonly
expect_render_fail "parameters.PROFILE (template)" "parameters.PROFILE is set by the chart" --namespace ns1 "${BASE[@]}" --set parameters.PROFILE=full
expect_render_fail "parameters.PROFILE outside the enum (schema)" "PROFILE" --namespace ns1 "${BASE[@]}" --set parameters.PROFILE=x
expect_render_fail "INGRESS_NAMESPACE other than openshift-ingress (schema: the code uses that name)" "INGRESS_NAMESPACE" --namespace ns1 "${BASE[@]}" --set parameters.INGRESS_NAMESPACE=my-ingress
expect_render_fail "INGRESS_OPERATOR_NAMESPACE other than openshift-ingress-operator (schema)" "INGRESS_OPERATOR_NAMESPACE" --namespace ns1 "${BASE[@]}" --set parameters.INGRESS_OPERATOR_NAMESPACE=x

# NAMESPACE follows the release namespace (the Argo CD destination);
# APP_NAME renames every object.
expect_render "another namespace and app name" --namespace team-a "${BASE[@]}" --set parameters.APP_NAME=upd
expect_eq "another namespace and app name: the objects" "$(expected_objects team-a upd)" "$(objects)"
grep -qF 'up{job="upd", namespace="team-a"}' "$OUT" && pass || fail "the PrometheusRule expression was not substituted"
expect_render "NAMESPACE set explicitly" --namespace team-a "${BASE[@]}" --set parameters.NAMESPACE=team-a
expect_eq "NAMESPACE set explicitly: the objects" "$(expected_objects team-a rhoai-nightly-updater)" "$(objects)"

# Each GitOps extra can be turned off.
expect_render "no session Secret hook" --namespace ns1 "${BASE[@]}" --set gitops.sessionSecret.enabled=false
expect_eq "no session Secret hook: the objects" "$(expected_objects ns1 rhoai-nightly-updater 0 1)" "$(objects)"
expect_render "no ConsoleLink hook" --namespace ns1 "${BASE[@]}" --set gitops.consoleLink.enabled=false
expect_eq "no ConsoleLink hook: the objects" "$(expected_objects ns1 rhoai-nightly-updater 1 0)" "$(objects)"
expect_render "no OAuthClient hooks" --namespace ns1 "${BASE[@]}" --set profile=full --set gitops.oauthClient.enabled=false
expect_eq "no OAuthClient hooks: the objects" "$(expected_objects ns1 rhoai-nightly-updater 1 1 full 0)" "$(objects)"
expect_render "no hooks" --namespace ns1 "${BASE[@]}" --set gitops.sessionSecret.enabled=false --set gitops.consoleLink.enabled=false --set gitops.oauthClient.enabled=false
expect_eq "no hooks: only the Template's objects" "$(expected_objects ns1 rhoai-nightly-updater 0 0 gitops 0)" "$(objects)"
grep -q 'argocd.argoproj.io/hook' "$OUT" && fail "no hooks: a hook annotation is left" || pass

# A value is placed into its string only: quotes, a backslash, a newline
# and YAML syntax stay part of the value. Helm reads the rendered
# Deployment back and prints the env value as JSON.
printf 'parameters:\n  IMAGE: "%s"\n  OAUTH_PROXY_IMAGE: "%s"\n  RELEASES_URL: "https://example.com/a\\"b\\\\c\\nd: e}"\n' "$IMAGE" "$PROXY" >"$WORK/odd.yaml"
expect_render "a value with quotes and a newline" --namespace ns1 -f "$WORK/odd.yaml"
expect_eq "a value with quotes and a newline: the objects" "$(expected_objects ns1 rhoai-nightly-updater)" "$(objects)"
READBACK="$WORK/readback"
mkdir -p "$READBACK/templates"
printf 'apiVersion: v2\nname: readback\nversion: 0.0.0\n' >"$READBACK/Chart.yaml"
awk '/^---/ { keep = 0 } /^kind: Deployment/ { keep = 1 } keep' "$OUT" >"$READBACK/deployment.yaml"
cat >"$READBACK/templates/env.yaml" <<'EOF'
{{- $d := .Files.Get "deployment.yaml" | fromYaml }}
{{- range (index $d.spec.template.spec.containers 0).env }}
# {{ .name }}={{ .value | toJson }}
{{- end }}
EOF
expect_eq "a value with quotes and a newline: read back" '# RELEASES_URL="https://example.com/a\"b\\c\nd: e}"' \
	"$(helm template readback "$READBACK" | grep '^# RELEASES_URL=')"

# Names that YAML would read as a number or a boolean stay strings
# everywhere: Kubernetes refuses a label, annotation or env value that is
# not a string. Helm parses every rendered document back and lists each
# leaf as "kind path type"; with such names, the leaves that are not strings
# must be exactly those of a default render (ports, replicas, ...), and no
# name, namespace, label, annotation, selector, env value, image, command
# or resource name may be one of them.
LEAVES="$WORK/leaves"
mkdir -p "$LEAVES/templates"
printf 'apiVersion: v2\nname: leaves\nversion: 0.0.0\n' >"$LEAVES/Chart.yaml"
cat >"$LEAVES/templates/leaves.yaml" <<'EOF'
{{- define "walk" }}
{{- $kind := index . 0 }}{{- $path := index . 1 }}{{- $v := index . 2 }}
{{- if kindIs "map" $v }}
{{- range $key, $val := $v }}{{ include "walk" (list $kind (printf "%s.%s" $path $key) $val) }}{{ end }}
{{- else if kindIs "slice" $v }}
{{- range $i, $val := $v }}{{ include "walk" (list $kind (printf "%s.%d" $path $i) $val) }}{{ end }}
{{- else }}
# {{ $kind }} {{ $path }} {{ kindOf $v }}
{{- end }}
{{- end }}
{{- range $file, $_ := .Files.Glob "docs/*" }}
{{- $d := $.Files.Get $file | fromYaml }}
{{- include "walk" (list $d.kind "" $d) }}
{{- end }}
EOF
# leaves NAMESPACE APP_NAME: the non-string leaves of a render, counted.
leaves() {
	rm -rf "$LEAVES/docs"
	mkdir -p "$LEAVES/docs"
	helm template rnu "$CHART" --namespace "$1" "${BASE[@]}" --set-string "parameters.APP_NAME=$2" >"$OUT" 2>&1 ||
		{ fail "leaves $1 $2: render failed: $(cat "$OUT")"; return 0; }
	awk -v dir="$LEAVES/docs" '/^---/ { n++; next } { print > (dir "/" sprintf("%03d", n) ".yaml") }' "$OUT"
	helm template leaves "$LEAVES" | sed -n 's/^# //p' | grep -v ' string$' | sort | uniq -c
}
baseline=$(leaves rhoai-nightly-updater rhoai-nightly-updater)
grep -q 'containerPort' <<<"$baseline" && pass || fail "leaves: the walk found no ports: $baseline"
for pair in "0x1 123" "456 true" "true 0x1" "1e3 12"; do
	read -r ns app <<<"$pair"
	got=$(leaves "$ns" "$app")
	expect_eq "namespace $ns, app name $app: the same non-string fields as a default render" "$baseline" "$got"
	expect_eq "namespace $ns, app name $app: names, labels, annotations, env values are strings" "" \
		"$(grep -E '\.(name|namespace|serviceAccountName|image)$|labels\.|annotations\.|matchLabels\.|selector\.|\.env\.[0-9]+\.value|command\.|args\.|resourceNames\.|subjects\.' <<<"$got" || true)"
done

# --- What fails -----------------------------------------------------------------

P=(--set "parameters.OAUTH_PROXY_IMAGE=$PROXY")
expect_render_fail "IMAGE is required (schema)" "IMAGE" --namespace ns1 "${P[@]}"
expect_render_fail "IMAGE is required (template)" "parameters.IMAGE is required" --skip-schema-validation --namespace ns1 "${P[@]}"
expect_render_fail "an empty IMAGE (schema)" "IMAGE" --namespace ns1 "${P[@]}" --set-string parameters.IMAGE=
expect_render_fail "an empty IMAGE (template)" "parameters.IMAGE is required" --skip-schema-validation --namespace ns1 "${P[@]}" --set-string parameters.IMAGE=
# OAUTH_PROXY_IMAGE has a tag default in the Template (install.sh replaces
# it with the cluster's version); the chart needs it set, by digest.
expect_render_fail "OAUTH_PROXY_IMAGE is required (schema)" "OAUTH_PROXY_IMAGE" --namespace ns1 --set "parameters.IMAGE=$IMAGE"
expect_render_fail "OAUTH_PROXY_IMAGE is required (template)" "parameters.OAUTH_PROXY_IMAGE is required" \
	--skip-schema-validation --namespace ns1 --set "parameters.IMAGE=$IMAGE"
expect_render_fail "an unknown parameter (schema)" "COOKIE_SECRET" --namespace ns1 "${BASE[@]}" --set parameters.COOKIE_SECRET=x
expect_render_fail "an unknown parameter (template)" "parameters.COOKIE_SECRET is not a parameter of deploy/template.yaml" \
	--skip-schema-validation --namespace ns1 "${BASE[@]}" --set parameters.COOKIE_SECRET=x
expect_render_fail "a misspelled values key" "consoleLinks" --namespace ns1 "${BASE[@]}" --set gitops.consoleLinks.enabled=false
expect_render_fail "a misspelled top-level key" "paramters" --namespace ns1 "${BASE[@]}" --set paramters.APP_NAME=x
expect_render_fail "a non-boolean switch" "enabled" --namespace ns1 "${BASE[@]}" --set-string gitops.consoleLink.enabled=no
# A tag-only image fails to render: the schema refuses it, and so does the
# chart itself when schema validation is skipped.
for skip in "" --skip-schema-validation; do
	expect_render_fail "IMAGE by tag ${skip:-(schema)}" "IMAGE" $skip --namespace ns1 "${P[@]}" --set "parameters.IMAGE=quay.io/example/app:$VERSION"
	expect_render_fail "OAUTH_PROXY_IMAGE by tag ${skip:-(schema)}" "OAUTH_PROXY_IMAGE" $skip --namespace ns1 "${BASE[@]}" \
		--set "parameters.OAUTH_PROXY_IMAGE=$(default_of OAUTH_PROXY_IMAGE)"
	expect_render_fail "gitops.cliImage by tag ${skip:-(schema)}" "cliImage" $skip --namespace ns1 "${BASE[@]}" \
		--set gitops.cliImage=registry.redhat.io/openshift4/ose-cli-rhel9:v4.17
	expect_render_fail "a digest that is not sha256 ${skip:-(schema)}" "IMAGE" $skip --namespace ns1 "${P[@]}" \
		--set "parameters.IMAGE=quay.io/example/app@sha256:abc"
done
expect_render_fail "IMAGE by tag (message)" "parameters.IMAGE must be pinned by digest" --skip-schema-validation --namespace ns1 "${P[@]}" \
	--set "parameters.IMAGE=quay.io/example/app:$VERSION"
expect_render_fail "IMAGE of another release" "holds the template of $VERSION" --namespace ns1 "${P[@]}" --set "parameters.IMAGE=quay.io/example/app:v0.0.1@$DIGEST"
expect_render "IMAGE of another release with allowTemplateMismatch" --namespace ns1 "${P[@]}" --set "parameters.IMAGE=quay.io/example/app:v0.0.1@$DIGEST" --set allowTemplateMismatch=true
# The tag-consistency check reads the tag only: without a release tag there
# is nothing to compare, so these render (docs/GITOPS.md says how to check
# a digest's commit).
expect_render "IMAGE by digest only" --namespace ns1 "${P[@]}" --set "parameters.IMAGE=quay.io/example/app@$DIGEST"
expect_render "IMAGE of a main build" --namespace ns1 "${P[@]}" --set "parameters.IMAGE=quay.io/example/app:main@$DIGEST"
# Pre-releases (vX.Y.Z-rc.N) name their exact version: a chart takes the
# image of its own version only. A copy of the chart named as a pre-release
# shows that Helm takes the SemVer 2 pre-release version (helm lint --strict)
# and that it refuses the images of its release and its other pre-releases.
# CORE: this chart's release (X.Y.Z), also while Chart.yaml names a
# pre-release of it.
CORE=${VERSION#v}
CORE=${CORE%%-*}
if [ "$VERSION" = "v$CORE" ]; then other="v$CORE-rc.1"; else other="v$CORE"; fi
expect_render_fail "IMAGE of another version of this release ($other)" "names release $other, but this chart (targetRevision) holds the template of $VERSION" \
	--namespace ns1 "${P[@]}" --set "parameters.IMAGE=quay.io/example/app:$other@$DIGEST"
PRECHART="$WORK/prechart"
cp -R "$CHART" "$PRECHART"
sed -i.bak -e "s/^version: .*/version: $CORE-alpha.1/" -e "s/^appVersion: .*/appVersion: \"v$CORE-alpha.1\"/" "$PRECHART/Chart.yaml"
rm "$PRECHART/Chart.yaml.bak"
PRE_IMAGE="quay.io/example/app:v$CORE-alpha.1@$DIGEST"
if helm lint --strict "$PRECHART" --namespace ns1 "${P[@]}" --set "parameters.IMAGE=$PRE_IMAGE" >"$WORK/lint" 2>&1; then pass; else fail "helm lint, pre-release chart: $(cat "$WORK/lint")"; fi
grep -qx "version: $CORE-alpha.1" <<<"$(helm show chart "$PRECHART")" && pass || fail "helm show chart: $(helm show chart "$PRECHART")"
prerender() { helm template rnu "$PRECHART" "$@" >"$OUT" 2>&1; }
prerender --namespace ns1 "${P[@]}" --set "parameters.IMAGE=$PRE_IMAGE" && pass || fail "pre-release chart, its own image: $(cat "$OUT")"
for other in "v$CORE-alpha.2" "v$CORE-alpha.10" "v$CORE-beta.1" "v$CORE"; do
	if prerender --namespace ns1 "${P[@]}" --set "parameters.IMAGE=quay.io/example/app:$other@$DIGEST"; then
		fail "pre-release chart took the image of $other"
	else
		grep -qF "names release $other, but this chart (targetRevision) holds the template of v$CORE-alpha.1" "$OUT" && pass || fail "pre-release chart, image of $other: $(cat "$OUT")"
	fi
done
prerender --namespace ns1 "${P[@]}" --set "parameters.IMAGE=quay.io/example/app:v$CORE-alpha.2@$DIGEST" --set allowTemplateMismatch=true && pass ||
	fail "pre-release chart, allowTemplateMismatch: $(cat "$OUT")"
prerender --namespace ns1 "${P[@]}" --set "parameters.IMAGE=quay.io/example/app@$DIGEST" && pass || fail "pre-release chart, digest only: $(cat "$OUT")"
expect_render_fail "allowMutableTag is gone" "allowMutableTag" --namespace ns1 "${BASE[@]}" --set allowMutableTag=true
expect_render_fail "a value with a placeholder" 'must not contain "${"' --namespace ns1 "${BASE[@]}" --set 'parameters.RELEASES_URL=${APP_NAME}'

# A Template the chart cannot substitute fully fails instead of applying a
# literal placeholder.
cp -R "$CHART" "$WORK/chart"
sed 's/value: 127.0.0.1$/value: ${BIND}/' "$SRC/deploy/template.yaml" >"$WORK/chart/files/template.yaml"
if helm template rnu "$WORK/chart" --namespace ns1 "${BASE[@]}" >"$OUT" 2>&1; then
	fail "an undeclared placeholder: the render succeeded"
else
	grep -qF 'placeholders that are not parameters: ${BIND}' "$OUT" && pass || fail "an undeclared placeholder: $(cat "$OUT")"
fi
sed 's/value: 127.0.0.1$/value: ${{APP_NAME}}/' "$SRC/deploy/template.yaml" >"$WORK/chart/files/template.yaml"
if helm template rnu "$WORK/chart" --namespace ns1 "${BASE[@]}" >"$OUT" 2>&1; then
	fail "a \${{NAME}} parameter: the render succeeded"
else
	grep -qF 'non-string' "$OUT" && pass || fail "a \${{NAME}} parameter: $(cat "$OUT")"
fi
# The gitops profile's sign-in replaces exactly the Template's OAuthClient
# arguments, mount and volume; a Template without one of them fails that
# render instead of signing in half one way, half the other. The full
# profile renders such a Template as it is.
for change in 's/--scope=user:full$/--scope=user:info/' 's/--client-secret-file=\/etc\/proxy\/oauth\/client-secret$/--client-secret-file=\/x/' \
	's/^\(                - name: \)oauth-client$/\1oauth-x/' \
	's/secretName: ${APP_NAME}-oauth-client$/secretName: other/'; do
	sed "$change" "$SRC/deploy/template.yaml" >"$WORK/chart/files/template.yaml"
	cmp -s "$SRC/deploy/template.yaml" "$WORK/chart/files/template.yaml" && fail "gitops sign-in: '$change' changed nothing"
	if helm template rnu "$WORK/chart" --namespace ns1 "${BASE[@]}" >"$OUT" 2>&1; then
		fail "gitops sign-in, $change: the render succeeded"
	else
		grep -qF 'update rnu.gitopsSignIn' "$OUT" && pass || fail "gitops sign-in, $change: $(cat "$OUT")"
	fi
done
rm "$WORK/chart/files/template.yaml"
if helm template rnu "$WORK/chart" --namespace ns1 "${BASE[@]}" >"$OUT" 2>&1; then
	fail "no files/template.yaml: the render succeeded"
else
	grep -qF 'run `make chart`' "$OUT" && pass || fail "no files/template.yaml: $(cat "$OUT")"
fi

# --- The hooks ------------------------------------------------------------------

expect_render "session Secret hook" --namespace ns1 "${BASE[@]}" --show-only templates/session-secret.yaml
expect_eq "session Secret: four Sync hooks" 4 "$(grep -c 'argocd.argoproj.io/hook: "Sync"' "$OUT" || true)"
expect_eq "session Secret: the RBAC is wave -2" 3 "$(grep -B1 -A1 'argocd.argoproj.io/hook: "Sync"' "$OUT" | grep -c 'sync-wave: "-2"' || true)"
grep -qF 'argocd.argoproj.io/sync-wave: "-1"' "$OUT" && pass || fail "session Secret: the Job is not wave -1"
expect_eq "session Secret: delete policy" 4 "$(grep -c 'hook-delete-policy: BeforeHookCreation,HookSucceeded' "$OUT")"
grep -qF 'resourceNames: ["rhoai-nightly-updater-proxy"]' "$OUT" && pass || fail "session Secret: the Role is not limited to the Secret's name"
grep -qF 'value: "rhoai-nightly-updater-proxy"' "$OUT" && pass || fail "session Secret: the Job does not name the Secret"
grep -qF -- '--from-file=session_secret=' "$OUT" && pass || fail "session Secret: the key is not session_secret"
# The value is never printed: only the length check and the write to the
# memory-backed file use it, and nothing reads the file back.
expect_eq "session Secret: uses of the value" "$(printf '%s\n' 'if [ ${#secret} -ne 32 ]; then' "printf '%s' \"\$secret\" >/secret/session_secret")" \
	"$(grep -F 'secret' "$OUT" | grep -F -e '$secret' -e '${#secret}' | sed 's/^ *//')"
grep -qE 'cat .*/secret/|< */secret/' "$OUT" && fail "session Secret: the file is read back" || pass
grep -qF 'medium: Memory' "$OUT" && pass || fail "session Secret: the value is not kept in memory"
for want in 'runAsNonRoot: true' 'allowPrivilegeEscalation: false' 'drop: ["ALL"]' 'type: RuntimeDefault' 'activeDeadlineSeconds:' 'backoffLimit:' 'limits:'; do
	grep -qF -- "$want" "$OUT" && pass || fail "session Secret Job: no '$want'"
done
grep -q '^ *app: ' "$OUT" && fail "session Secret: the Job pod has the app label the Service selects" || pass

expect_render "ConsoleLink hook" --namespace ns1 "${BASE[@]}" --set parameters.APP_NAME=upd --show-only templates/consolelink.yaml
expect_eq "ConsoleLink: six PostSync hooks" 6 "$(grep -c 'argocd.argoproj.io/hook: "PostSync"' "$OUT")"
grep -qF 'resourceNames: ["upd-ns1"]' "$OUT" && pass || fail "ConsoleLink: the ClusterRole is not limited to the link's name"
grep -qF 'resourceNames: ["upd"]' "$OUT" && pass || fail "ConsoleLink: the Role is not limited to the Route's name"
grep -qF 'app.kubernetes.io/instance: "upd-ns1"' "$OUT" && pass || fail "ConsoleLink: the RBAC lacks install.sh's instance label"
grep -qF 'value: "upd-ns1"' "$OUT" && pass || fail "ConsoleLink: the link is not named <APP_NAME>-<NAMESPACE>"
grep -qF 'oc apply --server-side' "$OUT" && pass || fail "ConsoleLink: not server-side apply"
# The link is install.sh's: the same printf lines, from apiVersion to text.
link_lines() { sed -n "/'apiVersion: console.openshift.io\/v1'/,/'  text: /p" "$1" | sed -e 's/^[[:space:]]*//' -e 's/ |.*$//'; }
install_link=$(link_lines "$SRC/scripts/install.sh")
[ "$(wc -l <<<"$install_link")" -ge 10 ] && pass || fail "ConsoleLink: cannot find install.sh's ConsoleLink"
expect_eq "ConsoleLink: the same object as install.sh's" "$install_link" "$(link_lines "$CHART/templates/consolelink.yaml")"

# The OAuth client: a Sync hook for its Secret, a PostSync hook for the
# OAuthClient. Only the hooks' own ServiceAccounts get OAuthClient rights:
# get and patch of this instance's client, and create; never delete.
expect_render "OAuthClient hooks" --namespace ns1 "${BASE[@]}" --set profile=full --set parameters.APP_NAME=upd --show-only templates/oauth-client.yaml
expect_eq "OAuthClient: four Sync hooks" 4 "$(grep -c 'argocd.argoproj.io/hook: "Sync"' "$OUT")"
expect_eq "OAuthClient: six PostSync hooks" 6 "$(grep -c 'argocd.argoproj.io/hook: "PostSync"' "$OUT")"
# The PostSync RBAC that grants OAuthClient create is deleted when the sync
# fails too (HookFailed); the Jobs stay after a failure for their logs.
expect_eq "OAuthClient: delete policy, kept after a failure" 5 "$(grep -c 'hook-delete-policy: BeforeHookCreation,HookSucceeded$' "$OUT")"
expect_eq "OAuthClient: delete policy, deleted after a failure" 5 "$(grep -c 'hook-delete-policy: BeforeHookCreation,HookSucceeded,HookFailed$' "$OUT")"
for d in ServiceAccount/'"upd-oauthclient"' Role/'"upd-oauthclient"' RoleBinding/'"upd-oauthclient"' ClusterRole/'"upd-ns1-oauthclient"' ClusterRoleBinding/'"upd-ns1-oauthclient"'; do
	grep -qx '    argocd.argoproj.io/hook-delete-policy: BeforeHookCreation,HookSucceeded,HookFailed' <<<"$(doc "$d")" && pass || fail "OAuthClient: $d is not deleted after a failed sync"
done
grep -qx '    argocd.argoproj.io/hook-delete-policy: BeforeHookCreation,HookSucceeded' <<<"$(doc Job/'"upd-oauthclient"')" && pass || fail "OAuthClient: the PostSync Job's delete policy"
grep -qF 'resourceNames: ["upd-oauth-client"]' "$OUT" && pass || fail "OAuthClient: the Roles are not limited to the Secret's name"
grep -qF 'resourceNames: ["upd-ns1"]' "$OUT" && pass || fail "OAuthClient: the ClusterRole is not limited to the client's name"
grep -qF 'resourceNames: ["upd"]' "$OUT" && pass || fail "OAuthClient: the Role is not limited to the Route's name"
oauth_role=$(doc ClusterRole/'"upd-ns1-oauthclient"')
[ -n "$oauth_role" ] || oauth_role=$(awk '/^---/ { if (keep) exit; buf = ""; next } { buf = buf $0 "\n" } /name: "upd-ns1-oauthclient"/ { keep = 1 } END { if (keep) printf "%s", buf }' "$OUT") # safe-early-reader: reads the file $OUT, not a pipe
grep -qF 'resources: ["oauthclients"]' <<<"$oauth_role" && pass || fail "OAuthClient: no ClusterRole on oauthclients: $oauth_role"
expect_eq "OAuthClient: the hook's verbs (OAuthClients only)" '["get", "patch"] ["create"]' \
	"$(grep -oE 'verbs: \[[^]]*\]' <<<"$oauth_role" | sed 's/^verbs: //' | tr '\n' ' ' | sed 's/ $//')"
grep -qF 'resources: ["namespaces"]' <<<"$oauth_role" && fail "OAuthClient: the hook may read namespaces (no ownerReference needs it)" || pass
grep -qE 'oauthaccesstokens|"delete"|impersonate|escalate|bind' <<<"$(grep -E '^ *(resources|verbs): ' "$OUT")" && fail "OAuthClient: a hook gets more than it needs" || pass
grep -qF 'app.kubernetes.io/instance: "upd-ns1"' <<<"$oauth_role" && pass || fail "OAuthClient: the ClusterRole lacks install.sh's instance label"
grep -qF -- '--from-file=client-secret=' "$OUT" && pass || fail "OAuthClient: the Secret's key is not client-secret"
grep -qF 'medium: Memory' "$OUT" && pass || fail "OAuthClient: the generated value is not kept in memory"
grep -q '^ *app: ' "$OUT" && fail "OAuthClient: a Job pod has the app label the Service selects" || pass
# The OAuthClient is install.sh's: the same printf lines, from apiVersion
# to the secret.
client_lines() { sed -n "/'apiVersion: oauth.openshift.io\/v1'/,/printf 'secret: /p" "$1" | sed -e 's/^[[:space:]]*//' -e 's/ |.*$//'; }
install_client=$(client_lines "$SRC/scripts/install.sh")
[ "$(wc -l <<<"$install_client")" -ge 10 ] && pass || fail "OAuthClient: cannot find install.sh's OAuthClient"
expect_eq "OAuthClient: the same object as install.sh's" "$install_client" "$(client_lines "$CHART/templates/oauth-client.yaml")"
# The Deployment reads the Secret the hook creates, under the key it writes.
expect_render "OAuthClient: the Deployment" --namespace ns1 "${BASE[@]}" --set profile=full --set parameters.APP_NAME=upd --show-only templates/objects.yaml
grep -qF -- '- --client-id=upd-ns1' "$OUT" && grep -qF -- '- --client-secret-file=/etc/proxy/oauth/client-secret' "$OUT" && grep -qx '          secretName: upd-oauth-client' "$OUT" && pass ||
	fail "OAuthClient: the Deployment does not use the client upd-ns1 and Secret upd-oauth-client"

# --- The hook scripts, run against a fake oc --------------------------------------

# hook_script TEMPLATE: the shell script of that hook Job, as rendered. The
# session Secret's memory volume (/secret) becomes a directory of the test.
hook_script() {
	helm template rnu "$CHART" --namespace ns1 "${BASE[@]}" --show-only "templates/$1" 2>&1 |
		awk '!d && /^            - \|$/ { f = 1; next } f && /^          [a-z]/ { f = 0; d = 1 } f' | sed -e 's/^              //' -e "s|/secret/|$WORK/secretvol/|g"
}
SESSION_SH="$WORK/session-secret.sh"
LINK_SH="$WORK/consolelink.sh"
hook_script session-secret.yaml >"$SESSION_SH"
hook_script consolelink.yaml >"$LINK_SH"
bash -n "$SESSION_SH" && bash -n "$LINK_SH" && pass || fail "hook scripts: not valid bash"
grep -q 'oc create secret' "$SESSION_SH" && grep -q 'oc apply --server-side' "$LINK_SH" && pass || fail "hook scripts: not extracted"

FAKEBIN="$WORK/fakebin"
mkdir -p "$FAKEBIN" "$WORK/secretvol"
cat >"$FAKEBIN/oc" <<'FAKE'
#!/usr/bin/env bash
# Fake oc: FAKE_* choose the answers; every call is logged.
printf 'oc %s\n' "$*" >>"$FAKE_LOG"
case "$1 $2" in
"get secret")
	case "${FAKE_SECRET:-missing}" in
	exists) echo "secret/$3" ;;
	forbidden) echo "Error from server (Forbidden): secrets \"$3\" is forbidden" >&2; exit 1 ;;
	*) echo "Error from server (NotFound): secrets \"$3\" not found" >&2; exit 1 ;;
	esac ;;
"create secret")
	for a in "$@"; do case "$a" in --from-file=session_secret=*) cp "${a#--from-file=session_secret=}" "$FAKE_LOG.value" ;; esac; done
	case "${FAKE_CREATE:-ok}" in
	ok) echo "secret/$4" ;;
	exists) echo "Error from server (AlreadyExists): secrets \"$4\" already exists" >&2; exit 1 ;;
	*) echo "Error from server (Forbidden): secrets is forbidden" >&2; exit 1 ;;
	esac ;;
"get route")
	n=$(($(cat "$FAKE_LOG.routes" 2>/dev/null || echo 0) + 1))
	echo "$n" >"$FAKE_LOG.routes"
	if [ "${FAKE_HOST_AFTER:-1}" != never ] && [ "$n" -ge "${FAKE_HOST_AFTER:-1}" ]; then printf 'app.example.com'; fi ;;
"apply --server-side")
	cat >"$FAKE_LOG.applied"
	[ "${FAKE_APPLY:-ok}" = ok ] || { echo "Error from server (Forbidden): consolelinks is forbidden" >&2; exit 1; } ;;
*) echo "fake oc: unexpected: $*" >&2; exit 2 ;;
esac
FAKE
printf '#!/bin/sh\nexit 0\n' >"$FAKEBIN/sleep"
chmod +x "$FAKEBIN/oc" "$FAKEBIN/sleep"
HOOKLOG="$WORK/hook.log"
HOOKOUT="$WORK/hook.out"

# run_hook SCRIPT [VAR=value ...]: the script with the fake oc and a no-op
# sleep; stdout and stderr in $HOOKOUT, its exit status in $HOOK_RC.
run_hook() {
	local script=$1
	shift
	rm -f "$HOOKLOG" "$HOOKLOG".* "$WORK/secretvol/"*
	HOOK_RC=0
	env PATH="$FAKEBIN:$PATH" FAKE_LOG="$HOOKLOG" NAMESPACE=ns1 SECRET=app-proxy APP_NAME=app INSTANCE=app-ns1 "$@" \
		bash "$script" >"$HOOKOUT" 2>&1 || HOOK_RC=$?
	touch "$HOOKLOG"
}
# no_value NAME: the generated value, if any, appears in no output.
no_value() {
	if [ -s "$HOOKLOG.value" ] && grep -qF -- "$(cat "$HOOKLOG.value")" "$HOOKOUT"; then
		fail "$1: the secret value was printed"
	else
		pass
	fi
}

run_hook "$SESSION_SH" FAKE_SECRET=exists
expect_eq "session Secret exists: success" 0 "$HOOK_RC"
expect_eq "session Secret exists: no create" "" "$(grep '^oc create' "$HOOKLOG" || true)"
grep -qF 'exists; keeping it' "$HOOKOUT" && pass || fail "session Secret exists: $(cat "$HOOKOUT")"

run_hook "$SESSION_SH"
expect_eq "session Secret created: success" 0 "$HOOK_RC"
expect_eq "session Secret created: one create with the key session_secret" 1 "$(grep -c '^oc create secret generic app-proxy -n ns1 --from-file=session_secret=' "$HOOKLOG")"
grep -Eqx '[a-zA-Z0-9]{32}' "$HOOKLOG.value" && pass || fail "session Secret created: not 32 alphanumerics: $(wc -c <"$HOOKLOG.value")"
no_value "session Secret created"
grep -qF 'Created Secret app-proxy.' "$HOOKOUT" && pass || fail "session Secret created: $(cat "$HOOKOUT")"

run_hook "$SESSION_SH" FAKE_CREATE=exists
expect_eq "session Secret created meanwhile: success" 0 "$HOOK_RC"
grep -qF 'created meanwhile; keeping it' "$HOOKOUT" && pass || fail "session Secret created meanwhile: $(cat "$HOOKOUT")"
no_value "session Secret created meanwhile"

run_hook "$SESSION_SH" FAKE_CREATE=forbidden
[ "$HOOK_RC" -ne 0 ] && pass || fail "session Secret create forbidden: the Job succeeded"
grep -qF 'Cannot create Secret app-proxy' "$HOOKOUT" && pass || fail "session Secret create forbidden: $(cat "$HOOKOUT")"
no_value "session Secret create forbidden"

run_hook "$SESSION_SH" FAKE_SECRET=forbidden
[ "$HOOK_RC" -ne 0 ] && pass || fail "session Secret unreadable: the Job succeeded"
expect_eq "session Secret unreadable: no create" "" "$(grep '^oc create' "$HOOKLOG" || true)"

run_hook "$LINK_SH" FAKE_HOST_AFTER=3
expect_eq "ConsoleLink, host on the third read: success" 0 "$HOOK_RC"
expect_eq "ConsoleLink, host on the third read: three reads" 3 "$(grep -c '^oc get route app -n ns1' "$HOOKLOG")"
grep -qx 'oc apply --server-side --field-manager=rhoai-nightly-updater-gitops --force-conflicts -f -' "$HOOKLOG" && pass || fail "ConsoleLink: not applied: $(cat "$HOOKLOG")"
grep -qx '  href: https://app.example.com' "$HOOKLOG.applied" && grep -qx '  name: app-ns1' "$HOOKLOG.applied" && pass ||
	fail "ConsoleLink: applied $(cat "$HOOKLOG.applied" 2>/dev/null)"

run_hook "$LINK_SH" FAKE_HOST_AFTER=never
[ "$HOOK_RC" -ne 0 ] && pass || fail "ConsoleLink, no host: the Job succeeded"
expect_eq "ConsoleLink, no host: 30 reads, no apply" "30 0" "$(grep -c '^oc get route' "$HOOKLOG") $(grep -c '^oc apply' "$HOOKLOG" || true)"
grep -qF 'has no host yet' "$HOOKOUT" && pass || fail "ConsoleLink, no host: $(cat "$HOOKOUT")"

run_hook "$LINK_SH" FAKE_APPLY=forbidden
[ "$HOOK_RC" -ne 0 ] && pass || fail "ConsoleLink, apply fails: the Job succeeded"
grep -qF 'consolelinks is forbidden' "$HOOKOUT" && pass || fail "ConsoleLink, apply fails: $(cat "$HOOKOUT")"


# The two OAuth client hook scripts (the Sync one first), with their own
# fake oc: the Secret's value comes back base64-encoded as oc prints it.
oauth_script() {
	helm template rnu "$CHART" --namespace ns1 "${BASE[@]}" --set profile=full --show-only templates/oauth-client.yaml 2>&1 |
		awk -v want="$1" '/^            - \|$/ { n++; f = (n == want); next } f && /^          [a-z]/ { f = 0 } f' |
		sed -e 's/^              //' -e "s|/secret/|$WORK/secretvol/|g"
}
OSECRET_SH="$WORK/oauth-secret.sh"
OCLIENT_SH="$WORK/oauthclient.sh"
oauth_script 1 >"$OSECRET_SH"
oauth_script 2 >"$OCLIENT_SH"
bash -n "$OSECRET_SH" && bash -n "$OCLIENT_SH" && pass || fail "OAuth hook scripts: not valid bash"
grep -q 'oc create secret' "$OSECRET_SH" && grep -q 'OAuthClient' "$OCLIENT_SH" && pass || fail "OAuth hook scripts: not extracted"
OAUTHBIN="$WORK/oauthbin"
mkdir -p "$OAUTHBIN"
cat >"$OAUTHBIN/oc" <<'FAKE'
#!/usr/bin/env bash
printf 'oc %s\n' "$*" >>"$FAKE_LOG"
case "$1 $2" in
"get secret")
	if [[ " $* " == *"{.data.client-secret}"* ]]; then printf '%s' "${FAKE_DATA-Y2xpZW50LXNlY3JldC12YWx1ZQ==}"; exit 0; fi
	case "${FAKE_SECRET:-missing}" in
	exists) echo "secret/$3" ;;
	unreadable) echo "Error from server: secrets \"$3\" cannot be read" >&2; exit 1 ;;
	*) echo "Error from server (NotFound): secrets \"$3\" not found" >&2; exit 1 ;;
	esac ;;
"create secret")
	for a in "$@"; do case "$a" in --from-file=client-secret=*) cp "${a#--from-file=client-secret=}" "$FAKE_LOG.value" ;; esac; done
	case "${FAKE_CREATE:-ok}" in
	ok) echo "secret/$4" ;;
	exists) echo "Error from server (AlreadyExists): secrets \"$4\" already exists" >&2; exit 1 ;;
	*) echo "Error from server: cannot create secrets" >&2; exit 1 ;;
	esac ;;
"get route")
	# -o name: the PostDelete hook asks whether the Route exists
	# (FAKE_ROUTE: absent, the default, present or error).
	if [[ " $* " == *" -o name "* ]]; then
		case "${FAKE_ROUTE:-absent}" in
		present) echo "route.route.openshift.io/$3" ;;
		error) echo "Error from server (Forbidden): routes.route.openshift.io \"$3\" is forbidden" >&2; exit 1 ;;
		*) echo "Error from server (NotFound): routes.route.openshift.io \"$3\" not found" >&2; exit 1 ;;
		esac
		exit 0
	fi
	[ -n "${FAKE_NO_HOST:-}" ] || printf 'app.example.com' ;;
"delete oauthclient") [ -z "${FAKE_DELETE_FAIL:-}" ] || { echo "Error from server: cannot delete oauthclients" >&2; exit 1; } ;;
"delete oauthaccesstokens") [ -z "${FAKE_REVOKE_FAIL:-}" ] || { echo "Error from server: cannot delete oauthaccesstokens" >&2; exit 1; } ;;
"patch oauthclient") [ -z "${FAKE_PATCH_FAIL:-}" ] || { echo "Error from server: cannot patch oauthclients" >&2; exit 1; } ;;
"get oauthclient")
	# After the apply: the UIDs of its ownerReferences (FAKE_OWNERS, as a
	# 4.0.0 test build left them), or FAKE_OWNERS_READ_FAIL.
	if [[ " $* " == *"ownerReferences"* ]]; then
		[ -z "${FAKE_OWNERS_READ_FAIL:-}" ] || { echo "Error from server: cannot get oauthclients" >&2; exit 1; }
		printf '%s' "${FAKE_OWNERS:-}"
		exit 0
	fi
	# FAKE_CLIENT: absent (default), ours, theirs (another install's labels),
	# unlabelled-ours (no labels, this Route's callback), unlabelled-theirs,
	# error. Printed as the hook's jsonpath asks: app, namespace, URIs.
	case "${FAKE_CLIENT:-absent}" in
	ours) printf 'app|ns1|https://app.example.com/oauth/callback\n' ;;
	theirs) printf 'app-x|ns1|https://app.example.com/oauth/callback\n' ;;
	unlabelled-ours) printf '||https://app.example.com/oauth/callback\n' ;;
	unlabelled-theirs) printf '||https://old.example.com/oauth/callback\n' ;;
	error) echo "Error from server (Forbidden): oauthclients.oauth.openshift.io \"$3\" is forbidden" >&2; exit 1 ;;
	*) echo "Error from server (NotFound): oauthclients.oauth.openshift.io \"$3\" not found" >&2; exit 1 ;;
	esac ;;
"apply --server-side")
	cat >"$FAKE_LOG.applied"
	[ "${FAKE_APPLY:-ok}" = ok ] || { echo "Error from server: cannot apply oauthclients" >&2; exit 1; } ;;
*) echo "fake oc: unexpected: $*" >&2; exit 2 ;;
esac
FAKE
chmod +x "$OAUTHBIN/oc"
# run_oauth SCRIPT [VAR=value ...]: like run_hook, with this fake oc (and
# the no-op sleep).
run_oauth() {
	local script=$1
	shift
	rm -f "$HOOKLOG" "$HOOKLOG".* "$WORK/secretvol/"*
	HOOK_RC=0
	env PATH="$OAUTHBIN:$FAKEBIN:$PATH" FAKE_LOG="$HOOKLOG" NAMESPACE=ns1 SECRET=app-oauth-client APP_NAME=app INSTANCE=app-ns1 "$@" \
		bash "$script" >"$HOOKOUT" 2>&1 || HOOK_RC=$?
	touch "$HOOKLOG"
}

run_oauth "$OSECRET_SH" FAKE_SECRET=exists
expect_eq "OAuth client Secret exists: kept" "0 0" "$HOOK_RC $(grep -c '^oc create' "$HOOKLOG" || true)"
run_oauth "$OSECRET_SH"
expect_eq "OAuth client Secret created: success" 0 "$HOOK_RC"
[[ $(cat "$HOOKLOG.value") =~ ^[a-zA-Z0-9]{32}$ ]] && [ "$(wc -c <"$HOOKLOG.value" | tr -d ' ')" = 32 ] && pass ||
	fail "OAuth client Secret created: not 32 alphanumerics without a newline"
no_value "OAuth client Secret created"
run_oauth "$OSECRET_SH" FAKE_SECRET=unreadable
[ "$HOOK_RC" -ne 0 ] && [ "$(grep -c '^oc create' "$HOOKLOG" || true)" = 0 ] && pass || fail "OAuth client Secret unreadable: the Job went on"
run_oauth "$OSECRET_SH" FAKE_CREATE=exists
expect_eq "OAuth client Secret created meanwhile: success" 0 "$HOOK_RC"

run_oauth "$OCLIENT_SH"
expect_eq "OAuthClient applied: success" 0 "$HOOK_RC"
expect_eq "OAuthClient applied: the object" "$(printf '%s\n' 'apiVersion: oauth.openshift.io/v1' 'kind: OAuthClient' 'metadata:' \
	'  name: app-ns1' '  labels:' '    app.kubernetes.io/instance: app-ns1' '    app.kubernetes.io/name: "app"' \
	'    rhoai-nightly-updater/namespace: "ns1"' 'grantMethod: auto' 'redirectURIs:' \
	'  - https://app.example.com/oauth/callback' 'scopeRestrictions:' '  - literals:' '      - user:full' \
	'secret: client-secret-value')" "$(cat "$HOOKLOG.applied")"
grep -qx 'oc apply --server-side --field-manager=rhoai-nightly-updater-gitops --force-conflicts -f -' "$HOOKLOG" && pass || fail "OAuthClient: not server-side applied: $(cat "$HOOKLOG")"
expect_eq "OAuthClient applied: no ownerReference to drop, no patch" "" "$(grep -E '^oc (get namespace|patch)' "$HOOKLOG" || true)"
# A client a 4.0.0 test build gave an ownerReference (the garbage collector
# did not act on it, live-checked) loses it after the apply.
run_oauth "$OCLIENT_SH" FAKE_CLIENT=ours FAKE_OWNERS=ns-uid-1
expect_eq "OAuthClient with a test build's ownerReference: removed after the apply" "0 $(printf '%s\n' \
	'oc apply --server-side --field-manager=rhoai-nightly-updater-gitops --force-conflicts -f -' \
	'oc get oauthclient app-ns1 -o jsonpath={.metadata.ownerReferences[*].uid}' \
	'oc patch oauthclient app-ns1 --type=merge -p {"metadata":{"ownerReferences":null}}')" \
	"$HOOK_RC $(grep -E '^oc (apply|get oauthclient .*ownerReferences|patch)' "$HOOKLOG")"
for f in FAKE_OWNERS_READ_FAIL=1 FAKE_PATCH_FAIL=1; do
	run_oauth "$OCLIENT_SH" FAKE_CLIENT=ours FAKE_OWNERS=ns-uid-1 "$f"
	[ "$HOOK_RC" -ne 0 ] && pass || fail "OAuthClient, $f: the Job succeeded"
done
grep -qF 'client-secret-value' "$HOOKOUT" "$HOOKLOG" && fail "OAuthClient: the secret was printed or passed as an argument" || pass
# Only this install's client is applied over: its labels, or without labels
# this Route's callback. Another install's (the name <APP_NAME>-<NAMESPACE>
# is ambiguous) or an unreadable one fails the hook before anything is
# applied.
for client in ours unlabelled-ours; do
	run_oauth "$OCLIENT_SH" FAKE_CLIENT=$client
	expect_eq "OAuthClient $client: applied" "0 1" "$HOOK_RC $(grep -c '^oc apply' "$HOOKLOG")"
done
for client in theirs unlabelled-theirs error; do
	run_oauth "$OCLIENT_SH" FAKE_CLIENT=$client
	[ "$HOOK_RC" -ne 0 ] && [ ! -e "$HOOKLOG.applied" ] && [ "$(grep -c '^oc get secret' "$HOOKLOG" || true)" = 0 ] && pass ||
		fail "OAuthClient $client: applied, or the secret read: $HOOK_RC $(cat "$HOOKLOG")"
done
run_oauth "$OCLIENT_SH" FAKE_CLIENT=theirs
grep -qF 'OAuthClient app-ns1 belongs to app app-x in namespace ns1, not to this install; it was not changed' "$HOOKOUT" && pass || fail "OAuthClient theirs: $(cat "$HOOKOUT")"
run_oauth "$OCLIENT_SH" FAKE_CLIENT=unlabelled-theirs
grep -qF 'redirects to https://old.example.com/oauth/callback, not to https://app.example.com/oauth/callback; it was not changed' "$HOOKOUT" && pass || fail "OAuthClient unlabelled-theirs: $(cat "$HOOKOUT")"
run_oauth "$OCLIENT_SH" FAKE_DATA=""
[ "$HOOK_RC" -ne 0 ] && [ ! -e "$HOOKLOG.applied" ] && pass || fail "OAuthClient, empty secret: applied anyway"
grep -qF 'has no client-secret' "$HOOKOUT" && pass || fail "OAuthClient, empty secret: $(cat "$HOOKOUT")"
run_oauth "$OCLIENT_SH" FAKE_NO_HOST=1
[ "$HOOK_RC" -ne 0 ] && [ ! -e "$HOOKLOG.applied" ] && pass || fail "OAuthClient, no host: applied anyway"
run_oauth "$OCLIENT_SH" FAKE_APPLY=fail
[ "$HOOK_RC" -ne 0 ] && pass || fail "OAuthClient, apply fails: the Job succeeded"

# The PostDelete hook: deleting the Application removes this install's
# OAuthClient and revokes its sign-ins (an orphaned client with
# grantMethod auto hands a user's token to whoever later serves its host).
# Profile full with the OAuth client hooks only; never run during a sync.
expect_render "OAuthClient removal hook" --namespace ns1 "${BASE[@]}" --set profile=full --set parameters.APP_NAME=upd --show-only templates/oauth-client-removal.yaml
expect_eq "OAuthClient removal: six PostDelete hooks" 6 "$(grep -c 'argocd.argoproj.io/hook: "PostDelete"' "$OUT")"
expect_eq "OAuthClient removal: no other hook phase" "" "$(grep 'argocd.argoproj.io/hook: ' "$OUT" | grep -v PostDelete || true)"
# Argo CD creates PostDelete hooks in one pass (controller/hook.go): a
# sync-wave would order nothing, so there is none.
expect_eq "OAuthClient removal: no sync-wave" "" "$(grep 'sync-wave' "$OUT" || true)"
# Its RBAC goes after a failed run too (Argo CD 2.12-3.1 delete the hooks
# whose policy matches the hooks' health); the Job stays for its log.
for d in ServiceAccount/'"upd-oauthclient-removal"' Role/'"upd-oauthclient-removal"' RoleBinding/'"upd-oauthclient-removal"' \
	ClusterRole/'"upd-ns1-oauthclient-removal"' ClusterRoleBinding/'"upd-ns1-oauthclient-removal"'; do
	grep -qx '    argocd.argoproj.io/hook-delete-policy: BeforeHookCreation,HookSucceeded,HookFailed' <<<"$(doc "$d")" && pass || fail "OAuthClient removal: $d is not deleted after a failed run"
done
grep -qx '    argocd.argoproj.io/hook-delete-policy: BeforeHookCreation,HookSucceeded' <<<"$(doc Job/'"upd-oauthclient-removal"')" && pass || fail "OAuthClient removal: the Job's delete policy"
# Whether the app still runs (a non-cascading deletion): get on its Route only.
expect_eq "OAuthClient removal: the Role's rules" "$(printf '%s\n' 'resources: ["routes"]' 'resourceNames: ["upd"]' 'verbs: ["get"]')" \
	"$(doc Role/'"upd-oauthclient-removal"' | grep -E '^ *(resources|resourceNames|verbs): ' | sed 's/^ *//; s/^- //')"
removal_role=$(awk '/^---/ { if (keep) exit; buf = ""; next } { buf = buf $0 "\n" } /name: "upd-ns1-oauthclient-removal"/ && /^  name/ { keep = 1 } END { if (keep) printf "%s", buf }' "$OUT") # safe-early-reader: reads the file $OUT, not a pipe
expect_eq "OAuthClient removal: the rules" "$(printf '%s\n' 'resources: ["oauthclients"]' 'resourceNames: ["upd-ns1"]' 'verbs: ["get", "delete"]' \
	'resources: ["oauthaccesstokens"]' 'verbs: ["list", "delete"]')" "$(grep -E '^ *(resources|resourceNames|verbs): ' <<<"$removal_role" | sed 's/^ *//; s/^- //')"
for off in "--set profile=gitops" "--set profile=full --set gitops.oauthClient.enabled=false"; do
	# shellcheck disable=SC2086 # two flags
	expect_render "OAuthClient removal hook: $off" --namespace ns1 "${BASE[@]}" $off
	grep -q 'PostDelete' "$OUT" && fail "OAuthClient removal hook rendered with $off" || pass
done
# gitops.oauthClient.removeOnDelete=false (Argo CD 2.10/2.11): only the
# PostDelete hook goes; the Sync and PostSync hooks stay.
expect_render "OAuthClient removal hook off" --namespace ns1 "${BASE[@]}" --set profile=full --set gitops.oauthClient.removeOnDelete=false
expect_eq "OAuthClient removal hook off: the objects" "$(expected_objects ns1 rhoai-nightly-updater 1 1 full 1 0)" "$(objects)"
grep -q 'PostDelete' "$OUT" && fail "OAuthClient removal hook off: a PostDelete hook rendered" || pass
grep -q 'hook: "PostSync"' "$OUT" && pass || fail "OAuthClient removal hook off: the PostSync hook went too"
if helm template rnu "$CHART" --namespace ns1 "${BASE[@]}" --set profile=full --set gitops.oauthClient.removeOnDelete=yes >/dev/null 2>&1; then
	fail "gitops.oauthClient.removeOnDelete accepts a non-boolean"
else
	pass
fi
REMOVAL_SH="$WORK/oauthclient-removal.sh"
helm template rnu "$CHART" --namespace ns1 "${BASE[@]}" --set profile=full --show-only templates/oauth-client-removal.yaml 2>&1 |
	awk '!d && /^            - \|$/ { f = 1; next } f && /^          [a-z]/ { f = 0; d = 1 } f' | sed -e 's/^              //' >"$REMOVAL_SH"
bash -n "$REMOVAL_SH" && grep -q 'oc delete oauthaccesstokens' "$REMOVAL_SH" && pass || fail "OAuthClient removal: script not extracted"
# The hook scripts run under pipefail: their pipeline readers read to the
# end (scripts/check-pipe-readers.sh, as scripts/test-install.sh checks the
# scripts).
for f in "$SESSION_SH" "$LINK_SH" "$OSECRET_SH" "$OCLIENT_SH" "$REMOVAL_SH"; do
	expect_eq "hook script ${f##*/}: every pipeline reader reads its input to the end" "" \
		"$(bash "$SRC/scripts/check-pipe-readers.sh" "$f" 2>&1 || true)"
done
deletes() { grep '^oc delete' "$HOOKLOG" || true; }
# Argo CD runs the hook on every deletion of the Application, also without
# its resources (appcontroller.go finalizeApplicationDeletion). The Route
# is read first: still there means a non-cascading deletion and a running
# app, so nothing is deleted; a read that fails is not a NotFound.
run_oauth "$REMOVAL_SH" FAKE_CLIENT=ours FAKE_ROUTE=present
expect_eq "OAuthClient removal, Route still there: kept with its sign-ins" "0 " "$HOOK_RC $(deletes)"
expect_eq "OAuthClient removal, Route still there: only the Route read" "oc get route app -n ns1 -o name" "$(cat "$HOOKLOG")"
grep -qF 'Keeping OAuthClient app-ns1 and its sign-ins: Route app still exists in ns1' "$HOOKOUT" && pass || fail "OAuthClient removal, Route still there: $(cat "$HOOKOUT")"
run_oauth "$REMOVAL_SH" FAKE_CLIENT=ours FAKE_ROUTE=error
[ "$HOOK_RC" -ne 0 ] && [ -z "$(deletes)" ] && pass || fail "OAuthClient removal, Route unreadable: $HOOK_RC $(deletes)"
grep -qF 'Cannot read Route app in ns1' "$HOOKOUT" && pass || fail "OAuthClient removal, Route unreadable: $(cat "$HOOKOUT")"
run_oauth "$REMOVAL_SH" FAKE_CLIENT=ours
expect_eq "OAuthClient removal, Route gone: read first" "oc get route app -n ns1 -o name" "$(head -1 "$HOOKLOG")"
run_oauth "$REMOVAL_SH" FAKE_CLIENT=ours
expect_eq "OAuthClient removal, ours: deleted, then its sign-ins revoked" "0 $(printf '%s\n' 'oc delete oauthclient app-ns1 --ignore-not-found' \
	'oc delete oauthaccesstokens --field-selector clientName=app-ns1')" "$HOOK_RC $(deletes)"
run_oauth "$REMOVAL_SH"
expect_eq "OAuthClient removal, no client: its sign-ins revoked" "0 oc delete oauthaccesstokens --field-selector clientName=app-ns1" "$HOOK_RC $(deletes)"
for client in theirs unlabelled-ours; do
	run_oauth "$REMOVAL_SH" FAKE_CLIENT=$client
	expect_eq "OAuthClient removal, $client: kept with its sign-ins" "0 " "$HOOK_RC $(deletes)"
	grep -qF 'Keeping OAuthClient app-ns1' "$HOOKOUT" && pass || fail "OAuthClient removal, $client: $(cat "$HOOKOUT")"
done
for f in FAKE_CLIENT=error "FAKE_CLIENT=ours FAKE_DELETE_FAIL=1" "FAKE_CLIENT=ours FAKE_REVOKE_FAIL=1"; do
	# shellcheck disable=SC2086 # one or two assignments
	run_oauth "$REMOVAL_SH" $f
	[ "$HOOK_RC" -ne 0 ] && pass || fail "OAuthClient removal, $f: the Job succeeded"
done

finish
