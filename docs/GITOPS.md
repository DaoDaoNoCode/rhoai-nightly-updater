# Deploying the updater with Argo CD (GitOps)

For clusters whose configuration lives in Git and is applied by Argo CD
(OpenShift GitOps). Argo CD cannot run `install.sh` or process an OpenShift
Template, so the repository has a Helm chart, `deploy/chart`, that Argo CD
renders from a release tag. Everything else (manual installs, upgrades,
rollbacks) stays with `install.sh` ([QUICKSTART](QUICKSTART.md),
[UPGRADING](UPGRADING.md)). Use one of the two per install, not both: Argo CD
undoes what `install.sh` changes, and `install.sh` would change what Git says.

The chart exists from v2.2.0 on. By default it deploys the updater with the
**gitops profile**, which only installs the build the managed catalog (Argo CD
or an ACM policy applies it from Git) serves and gets only the RBAC that needs; `profile: full` deploys every
feature with the Template's RBAC ([section 11](#11-profiles)).

## 1. What the chart is

`deploy/template.yaml`, the OpenShift Template `install.sh` applies, stays the
only definition of the app's objects. The chart carries a byte-identical copy
(`deploy/chart/files/template.yaml`; Helm reads only files inside the chart)
and one chart template, `templates/objects.yaml`, renders every object of it:
it takes the Template's parameter defaults, overlays `parameters` from the
values, and replaces each `${NAME}` the way `oc process` does. Nothing in the
chart names one of those objects, so a template change cannot be forgotten in
the chart. With `profile: gitops` the Template's RBAC objects are left out
and the objects of a second copied file, `deploy/rbac-gitops.yaml`
(`files/rbac-gitops.yaml`), are rendered instead ([section 11](#11-profiles)).
`make chart` writes both copies; `make check-chart`,
`scripts/test-chart.sh`, CI and the release guard fail when it differs.

The chart is not for clusters that sign users in directly through an
external OIDC provider (`authentications.config.openshift.io/cluster`
`spec.type: OIDC`): both profiles sign in through OpenShift's built-in OAuth
server, which such clusters turn off. `install.sh` refuses them; the chart
cannot check (Argo CD renders it without cluster lookups), so there the
OAuthClient of the full profile does not sync and sign-in fails
([SECURITY.md](../SECURITY.md#residual-risk)).

The render fails, instead of applying something half-done, when:
- a key of `parameters` is not a parameter of the Template, or any other
  values key is misspelled (`values.schema.json` allows only known keys);
- `IMAGE` or `OAUTH_PROXY_IMAGE` is missing, or an image is not pinned by
  digest ([section 3](#3-images-by-digest));
- the tag of `IMAGE` names another release than the chart's
  (`:vX.Y.Z@sha256:...`; a pre-release such as `:vX.Y.Z-rc.1` is another
  release than `vX.Y.Z` and than `vX.Y.Z-rc.2`, so install a pre-release's
  chart from its own tag with its own image). This is a tag-consistency check only: it catches a
  tag that names another release, but it does not verify the digest, and a
  digest without a release tag passes it
  ([section 3](#checking-that-the-image-matches-the-chart));
- a `${...}` placeholder is left after substitution, or the Template uses the
  non-string `${{NAME}}` form (it does not today).

What `install.sh` does, and what replaces it here:

| `install.sh` | With the chart |
|---|---|
| Checks that you are cluster-admin | Argo CD's credentials for the destination cluster need the same ([section 8](#8-what-argo-cd-needs)) |
| Detects the oauth-proxy tag from the cluster version | `parameters.OAUTH_PROXY_IMAGE`, set per cluster, by digest |
| Resolves the image tag to a digest and checks the image's commit against the template | `parameters.IMAGE` by digest in Git; the chart refuses a tag without a digest, and a tag that names another release. Nothing checks the digest's commit: do it yourself when you change it ([section 3](#checking-that-the-image-matches-the-chart)) |
| `oc new-project` | The Application's `CreateNamespace=true` sync option |
| Creates the cookie Secret `<APP_NAME>-proxy` once | The session Secret hook ([section 4](#4-the-hook-jobs)) |
| Creates Secret `<APP_NAME>-oauth-client` once and applies OAuthClient `<APP_NAME>-<NAMESPACE>` (4.0.0) | The OAuth client hooks ([section 4](#4-the-hook-jobs)) |
| `oc process \| oc apply`, then waits for the rollout | Argo CD syncs the rendered objects and waits for them to be healthy |
| Adds ConsoleLink `<APP_NAME>-<NAMESPACE>` | The ConsoleLink hook ([section 4](#4-the-hook-jobs)) |
| Removes objects of installs from before v1.0.0 (`cleanup-legacy`) and prunes old ReplicaSets | Not done: they matter only when upgrading such an install. Upgrade it with `install.sh` first ([section 10](#10-moving-an-install-from-installsh-to-argo-cd)) |
| `make rollback` | Revert the commit in Git ([section 6](#6-upgrading-and-rolling-back)) |
| `install.sh uninstall` | Delete the Application, then the few objects it leaves ([section 7](#7-removing-it)) |

The chart sets the Template parameter `INSTALL_METHOD=gitops`. The app then
words its notices for Git: "vX.Y.Z is available" says to change the chart's
`targetRevision` and `parameters.IMAGE` instead of showing an `install.sh`
command, and so do the "deployment is out of date" notice and the help
dialog.

## 2. Values

`values.schema.json` refuses any key not listed here, at every level.

| Value | Default | Meaning |
|---|---|---|
| `parameters.IMAGE` | none, required | The updater image by digest: `quay.io/juntao_wang/rhoai-nightly-updater:vX.Y.Z@sha256:<digest>` (or without the tag). It must be the chart's release; the chart checks only that a release tag, if there is one, is the chart's |
| `parameters.OAUTH_PROXY_IMAGE` | none, required | The oauth-proxy image by digest; its tag is the cluster's OCP minor version: `registry.redhat.io/openshift4/ose-oauth-proxy-rhel9:v4.<minor>@sha256:<digest>`. The Template's own default (a tag) is for `install.sh` and is not used |
| `parameters.NAMESPACE` | the release namespace | Must be the Application's destination namespace ([section 5](#5-the-namespace)) |
| `parameters.APP_NAME` | `rhoai-nightly-updater` | The name of the app's objects; cluster-scoped names are `<APP_NAME>-<NAMESPACE>` |
| `parameters.PULL_SECRET_NAMESPACE`, `parameters.MARKETPLACE_NAMESPACE` | `kube-system`, `openshift-marketplace` | Where the app gets a Role for the pull secret (full profile only) and the CatalogSources |
| `parameters.INGRESS_NAMESPACE`, `parameters.INGRESS_OPERATOR_NAMESPACE` | `openshift-ingress`, `openshift-ingress-operator` | Full profile only: where the app gets a Role for the Models feature's inference gateway, and reads the default IngressController. Fixed: the code uses these names, so the chart schema accepts no other value |
| `parameters.IMAGE_REPOSITORY`, `parameters.RELEASES_URL` | the Template's | The update check and its release-notes link ([README: Configuration](../README.md#configuration)) |
| `parameters.INSTALL_METHOD` | `gitops` | Leave it: it words the app's notices for Git |
| `gitops.subscriptionEnvAllowlist` | `["DISABLE_DSC_CONFIG"]` | `profile: gitops` only: the environment variables the RHOAI Subscription's `spec.config.env` may set; any other `spec.config` field is refused ([section 11](#the-admission-policy)). `parameters.SUBSCRIPTION_ENV_ALLOWLIST` itself fails the render |
| `profile` | `gitops` | What the updater may do and the RBAC it gets: `gitops` or `full` ([section 11](#11-profiles)). The chart sets the Template parameter `PROFILE` from it; `parameters.PROFILE` itself fails the render |
| `allowTemplateMismatch` | `false` | Turn off the tag-consistency check, so an `IMAGE` whose tag names another release renders (like `install.sh`'s `ALLOW_TEMPLATE_MISMATCH=1`). With it on, the digest is still not verified |
| `gitops.cliImage` | `registry.redhat.io/openshift4/ose-cli-rhel9:v4.17@sha256:b39fdb5a...` | The image of both hook Jobs, by digest. They only get, create and apply single objects, so any recent `oc` works; the tag follows the oauth-proxy convention. The rhel9 repository starts at v4.16; on OCP 4.15 use `registry.redhat.io/openshift4/ose-cli:v4.15@sha256:<digest>` |
| `gitops.sessionSecret.enabled` | `true` | The session Secret hook. With `false`, create Secret `<APP_NAME>-proxy` (key `session_secret`) before the first sync: the Deployment mounts it and does not start without it |
| `gitops.consoleLink.enabled` | `true` | The ConsoleLink hook |

The Template has no parameter for other container settings, such as
`GITHUB_TOKEN` ([README: Configuration](../README.md#configuration)), so the
chart has none either. Set with `oc set env`, such a setting is not in Git,
and Argo CD may report the Deployment as OutOfSync or, with `selfHeal`,
remove it.

## 3. Images by digest

`install.sh` resolves a tag to a digest right before it applies, so the image
it checked is the image that runs. Argo CD applies what Git says, so the
digest has to be in Git: the chart refuses `parameters.IMAGE`,
`parameters.OAUTH_PROXY_IMAGE` and `gitops.cliImage` unless each matches
`<repository>[:<tag>]@sha256:<64 hex digits>`, both in the schema and in the
chart itself (when schema validation is skipped). Keep the tag next to the
digest: it says what the digest is, and Renovate uses it.

Finding a digest:

```bash
# The updater (public on quay.io). install.sh reads it the same way.
oc image info quay.io/juntao_wang/rhoai-nightly-updater:v3.0.0 --filter-by-os=linux/amd64 -o json | jq -r '.listDigest // .digest'

# The oauth-proxy and CLI images (registry.redhat.io needs a login: podman
# login registry.redhat.io, or the cluster's pull secret in
# ~/.docker/config.json). For an image built for several architectures this
# is the manifest list's digest, which every node can pull.
oc image info registry.redhat.io/openshift4/ose-oauth-proxy-rhel9:v4.17 --filter-by-os=linux/amd64 -o json | jq -r '.listDigest // .digest'
skopeo inspect --raw docker://registry.redhat.io/openshift4/ose-cli-rhel9:v4.17 | sha256sum   # the same, with skopeo
```

The Red Hat Ecosystem Catalog (catalog.redhat.com, the image's "Get this
image" tab) also shows the manifest list digest of each tag.

**Renovate keeps the images current.** Its `helm-values` manager, which is on
by default, already reads them: it takes any string under a key that ends in
`image` (in any case) as an image reference (`matchesHelmValuesInlineImage`
in Renovate's
[`lib/modules/manager/helm-values/util.ts`](https://github.com/renovatebot/renovate/blob/ec10d676db3337626244323caed7835ef72fcdc1/lib/modules/manager/helm-values/util.ts)).
So `parameters.IMAGE`, `parameters.OAUTH_PROXY_IMAGE` and `gitops.cliImage` in
a values file are dependencies with their tag and digest, and an update
changes both. Do not add a regex manager for them: Renovate would track each
image twice. The manager's default file pattern, `(^|/)values\.ya?ml$`,
matches `values.yaml` but not `values-<cluster>.yaml`; a pattern for those
adds to the default, it does not replace it.

What no manager reads by default is the chart's `targetRevision`. A regex
manager reads it from the ApplicationSet and looks it up in this repository's
GitHub releases. A GitHub release is published only once its image is on
quay.io (until then it is a draft, and Renovate skips drafts), so Renovate
does not offer a chart whose image is missing. Renovate's `argocd` manager
would look it up in the git tags instead, which exist before the image does,
and it reads only the files you give it a pattern for. The configuration for
a repository laid out as in [section 9](#9-examples), as in ai-grid-tenant's
`renovate.json` (kahowell/ai-grid-tenant#67) with two additions: the pattern
for `values-<cluster>.yaml` and the CLI image in the digests-only rule:

```json
{
  "helm-values": {
    "managerFilePatterns": ["/(^|/)values-[^/]+\\.ya?ml$/"]
  },
  "customManagers": [
    {
      "customType": "regex",
      "description": "The rhoai-nightly-updater chart's release tag",
      "managerFilePatterns": ["/(^|/)apps/rhoai-nightly-updater/hub/[^/]+\\.ya?ml$/"],
      "matchStrings": [
        "repoURL: https://github\\.com/(?<depName>DaoDaoNoCode/rhoai-nightly-updater)\\.git\\s+targetRevision: (?<currentValue>v\\d+\\.\\d+\\.\\d+)"
      ],
      "datasourceTemplate": "github-releases"
    }
  ],
  "packageRules": [
    {
      "description": "The updater chart only renders its own release's image: update both together",
      "matchDepNames": ["DaoDaoNoCode/rhoai-nightly-updater", "quay.io/juntao_wang/rhoai-nightly-updater"],
      "groupName": "rhoai-nightly-updater"
    },
    {
      "description": "The oauth-proxy and CLI tags follow the cluster's OCP minor version: digests only",
      "matchDepNames": ["registry.redhat.io/openshift4/ose-oauth-proxy-rhel9", "registry.redhat.io/openshift4/ose-cli-rhel9"],
      "matchUpdateTypes": ["major", "minor", "patch"],
      "enabled": false
    }
  ]
}
```

- The regex needs `targetRevision` on the line after `repoURL`, as in both
  examples of section 9. If the Application or ApplicationSet lives
  somewhere else, change the regex manager's `managerFilePatterns`.
- The first rule puts the chart and its image in one pull request. The chart
  renders only its own release's image
  ([below](#checking-that-the-image-matches-the-chart)), so a pull request
  that changes only one of them fails the render. One can appear when
  Renovate runs after the image is pushed but before the release is
  published; Renovate adds the chart on its next run. Merge the pull request
  only once it changes both.
- The oauth-proxy tag is the cluster's OCP minor version, so the second rule
  keeps it and lets only the digest change; a `values-<cluster>.yaml` keeps
  its own minor version. The CLI image is in the rule for when you set
  `gitops.cliImage`; the chart's default is not in your repository.
- `registry.redhat.io` needs a login: give Renovate credentials for it (a
  `hostRules` entry with a Red Hat registry service account), or its lookups
  for the oauth-proxy and CLI images fail. The updater's image is public on
  quay.io. The chart's lookup goes to GitHub's API, which Renovate on GitHub
  reaches with its own token; elsewhere it needs a github.com token
  (`RENOVATE_GITHUB_COM_TOKEN`).

### Checking that the image matches the chart

An image only works with the template of its own release (ports, probes,
environment, RBAC). `install.sh` checks this by the commit the image was
built from; the chart cannot read the image, so its tag-consistency check
compares only the tag text: `:v2.3.3@sha256:...` with the v3.0.0 chart
fails, but a digest of another release behind the `:v3.0.0` tag, a digest
without a tag, or a `:main@sha256:...` build all render. When you change
`parameters.IMAGE` by hand, check the digest against the chart's release:

```bash
# The commit the image was built from: its revision label (the Containerfile
# sets it; org.opencontainers.image.version is the release).
skopeo inspect docker://quay.io/juntao_wang/rhoai-nightly-updater@sha256:<digest> \
  | jq -r '.Labels["org.opencontainers.image.revision"], .Labels["org.opencontainers.image.version"]'
# The commit of the chart's release (targetRevision), in a clone:
git rev-parse 'v3.0.0^{commit}'
```

The two commits must be the same. `oc image info <image> --filter-by-os=linux/amd64`
shows the same labels.

At run time the app checks part of this itself: it compares the
`TEMPLATE_REVISION` its Deployment was created with against the revision it
was built for (`api.ExpectedTemplateRevision` in `pkg/api/version.go`) and,
when they differ, shows admins "this updater's deployment is out of date".
That catches an image and a chart of different template revisions (different
MAJOR versions). Two releases with the same revision are not reported, even
if other details of their templates differ.

## 4. The hook Jobs

Both are Argo CD hooks, so Argo CD does not track them as part of the
application. Each has its own ServiceAccount and RBAC, created as hooks one
wave earlier, with `hook-delete-policy: BeforeHookCreation,HookSucceeded`:
Argo CD deletes them once the whole sync operation has succeeded (not when
their Job ends), and keeps them after a failure so you can read the Job's
log; the next sync replaces them. The OAuth client hooks' RBAC also has
`HookFailed`, so a failed sync removes it at once (below). The
Jobs run `gitops.cliImage` with a non-root user (assigned by the
`restricted-v2` SCC), no privilege escalation, all capabilities dropped, the
`RuntimeDefault` seccomp profile, a read-only root filesystem, small
requests and limits, `backoffLimit: 2` and `activeDeadlineSeconds: 300`.
Their pods do not carry the app's `app` label, so the app's Service and
NetworkPolicy do not select them.

**Session Secret** (`Sync` hook; RBAC in wave -2, Job `<APP_NAME>-session-secret`
in wave -1, before the Template's objects in wave 0). The oauth-proxy cookie
secret must stay the same across upgrades, or everyone is signed out; Helm
cannot keep a random value under Argo CD (`helm template` has no `lookup`,
and a random value would change on every render). The Job creates Secret
`<APP_NAME>-proxy` with key `session_secret`, 32 random letters and digits
as `install.sh` makes them, only when the Secret does not exist; an existing
Secret is never replaced, and a Secret created meanwhile by another run is
kept. The value is written to a memory-backed volume and never printed.
Its Role allows `get` on that one Secret and `create` on Secrets (Kubernetes
cannot limit `create` to a name).

**ConsoleLink** (`PostSync` hook: it runs once the sync succeeded and the
app is healthy). The console's application-menu entry needs the Route's
host, which the router assigns. The Job reads `spec.host` of Route
`<APP_NAME>` and server-side-applies ConsoleLink `<APP_NAME>-<NAMESPACE>`,
the same object as `install.sh`'s (same name, label
`app.kubernetes.io/instance=<APP_NAME>-<NAMESPACE>`, text, section, icon and
`href: https://<host>`; `scripts/test-chart.sh` compares the two). It takes
over a link that `install.sh` created (`--force-conflicts`). RBAC: `get` on
that one Route (a Role), and `get`/`patch` on that one ConsoleLink plus
`create` on ConsoleLinks (a ClusterRole `<APP_NAME>-<NAMESPACE>-consolelink`
with the same instance label, so `install.sh uninstall` also removes it if a
failed run left it). Argo CD does not prune the ConsoleLink, because a Job
created it ([section 7](#7-removing-it)).

**OAuth client** (4.0.0, **`profile: full` only**;
`gitops.oauthClient.enabled`, on by default). In the full profile every
change runs with the user's own token, so users sign in through OAuthClient
`<APP_NAME>-<NAMESPACE>` (oauth-proxy `--client-id`, `--scope=user:full`),
whose secret oauth-proxy reads from Secret `<APP_NAME>-oauth-client`.
Neither can be in Git: the secret is random, and the client's redirect URI
is the Route's host. With `profile: gitops` (the default) nothing here is
rendered: that profile makes no change with the user's token, so users sign
in through the app's ServiceAccount as with 3.x
([section 11](#sign-in-in-the-gitops-profile)).

- A `Sync` hook (Job `<APP_NAME>-oauth-secret`, wave -1) creates the Secret
  with key `client-secret`, 32 random letters and digits without a trailing
  newline, only when it does not exist, like the session Secret. Role: `get`
  on that Secret, `create` on Secrets.
- A `PostSync` hook (Job `<APP_NAME>-oauthclient`) reads Route
  `<APP_NAME>`'s host and the Secret, and server-side-applies the OAuthClient
  (`grantMethod: auto`, one redirect URI `https://<host>/oauth/callback`, the
  secret, `scopeRestrictions` of exactly `user:full`, labels naming the
  install's app and namespace), the same object as `install.sh`'s
  (`scripts/test-chart.sh` compares them), then removes an ownerReference a
  4.0.0 test build left on it. It
  fails without changing anything when a client of that name belongs to
  another install (the name `<APP_NAME>-<NAMESPACE>` is ambiguous;
  [SECURITY.md](../SECURITY.md#the-oauthclient-400)). The secret goes to
  `oc` on stdin and is never printed. RBAC: `get` on that Route and Secret (a
  Role), and `get`/`patch` on that one OAuthClient plus `create` on
  OAuthClients (ClusterRole
  `<APP_NAME>-<NAMESPACE>-oauthclient`). `create`
  cannot be limited to a name, so while the binding exists the hook's
  ServiceAccount could register any OAuth client. The binding lives from
  the hook's creation until the sync operation ends (Argo CD deletes
  `HookSucceeded` hooks only once the whole operation succeeded); with
  `HookFailed` on the ServiceAccount, Role, ClusterRole and bindings, a
  failed sync removes them too, while the failed Job stays for its log
  ([SECURITY.md](../SECURITY.md#the-oauthclient-400)). The app's own
  ServiceAccount gets no right on OAuthClients.
- A `PostDelete` hook (Job `<APP_NAME>-oauthclient-removal`,
  `gitops.oauthClient.removeOnDelete`, on by default) runs when the
  Application is deleted. Argo CD runs PostDelete hooks on **every**
  deletion of the Application, with or without its resources
  (`finalizeApplicationDeletion` in Argo CD's `controller/appcontroller.go`;
  an ApplicationSet with `preserveResourcesOnDeletion` keeps the hook's
  finalizer too, `applicationset_controller.go` from 2.12). So the hook
  first reads Route `<APP_NAME>`: a cascading deletion has deleted it and
  waited for it to be gone before the hook runs, so a Route that still
  exists means a non-cascading deletion and an app that still runs, and the
  hook keeps the client and its sign-ins and says so (remove them later as
  in [section 7](#7-removing-it)). Otherwise it deletes the OAuthClient
  when its labels name this install, then revokes the sign-ins issued under
  its name (`oc delete oauthaccesstokens --field-selector clientName=...`),
  as `install.sh uninstall` does. A Route it cannot read fails the hook.
  RBAC: Role `<APP_NAME>-oauthclient-removal`, `get` on that Route; ClusterRole
  `<APP_NAME>-<NAMESPACE>-oauthclient-removal`, `get`/`delete` on that
  OAuthClient and `list`/`delete` on OAuthAccessTokens. Argo CD creates
  every PostDelete hook in one pass (no sync waves), so the Job's first
  attempts may be refused until the bindings exist; it retries.
  **It needs OpenShift GitOps 1.14 or later (Argo CD 2.12).** Argo CD 2.10
  and 2.11 (OpenShift GitOps 1.12 and 1.13) panic on PostDelete hooks
  without a health check, such as this hook's ServiceAccount and RBAC
  (`controller/hook.go`; [argo-cd#18270](https://github.com/argoproj/argo-cd/issues/18270),
  fixed in 2.12), and deleting the Application hangs. There, set
  `gitops.oauthClient.removeOnDelete: false` and remove the client by hand
  after deleting the Application ([section 7](#7-removing-it)). What a
  failed run leaves depends on the version (section 7).

Until the PostSync hook ran, signing in fails with `unauthorized_client`.
Argo CD never prunes the OAuthClient; the PostDelete hook removes it, and
deleting the namespace does not (live-checked; [section 7](#7-removing-it)).
With
`gitops.oauthClient.enabled: false`, create both before the first sync
(the secret never in Git):

```bash
secret=$(head -c 64 /dev/urandom | base64 | tr -dc 'a-zA-Z0-9' | head -c 32)
printf '%s' "$secret" >client-secret && oc create secret generic <APP_NAME>-oauth-client -n <NAMESPACE> --from-file=client-secret=client-secret && rm client-secret
# after the first sync, when the Route has its host:
host=$(oc get route <APP_NAME> -n <NAMESPACE> -o jsonpath='{.spec.host}')
printf '%s\n' 'apiVersion: oauth.openshift.io/v1' 'kind: OAuthClient' 'metadata:' '  name: <APP_NAME>-<NAMESPACE>' \
  '  labels:' '    app.kubernetes.io/instance: <APP_NAME>-<NAMESPACE>' '    app.kubernetes.io/name: "<APP_NAME>"' \
  '    rhoai-nightly-updater/namespace: "<NAMESPACE>"' 'grantMethod: auto' 'redirectURIs:' \
  "  - https://$host/oauth/callback" 'scopeRestrictions:' '  - literals:' '      - user:full' \
  "secret: $secret" | oc apply --server-side -f -
```

## 5. The namespace

Every namespaced object of the app goes to `parameters.NAMESPACE`, which
defaults to the release namespace: the Application's destination namespace.
Leave `NAMESPACE` unset, or set it to the destination namespace; any other
value would put the app in one namespace while Argo CD creates and watches
another. The chart does not create the namespace (`install.sh` used
`oc new-project`): set `CreateNamespace=true` in the Application's
`syncOptions`, as in [section 9](#9-examples).

The Roles in `kube-system` and `openshift-marketplace` (the pull secret and
the CatalogSources) are in those namespaces, as with `install.sh`; with
`profile: gitops` the Role in `kube-system` has no rules (that profile reads
no Secret), and there is one more Role, in `redhat-ods-operator` (the
operator's namespace): it must exist when Argo CD applies it. Sync the
updater after RHOAI, or give the Application a `retry` policy as in
[section 9](#9-examples): Argo CD does not retry a failed automated sync for
the same commit unless `retry` is set
([Argo CD: Automated Sync Policy](https://argo-cd.readthedocs.io/en/stable/user-guide/auto_sync/)).

So the chart deploys only on a cluster that runs RHOAI: with
`profile: gitops` it needs RHOAI's operator namespace. On a cluster without
RHOAI, for example an ACM hub that does not run it, the Role cannot be
created and every retry of the sync fails. Do not target such a cluster;
an ApplicationSet for a fleet must select only the clusters that run RHOAI
([section 9](#an-applicationset-for-every-cluster)).

## 6. Upgrading and rolling back

An upgrade is one commit: the chart's `targetRevision` to the new release
tag and `parameters.IMAGE` to that release's image by digest. Argo CD
re-applies the release's template with its image, so a new MAJOR version
(a template change, [CHANGELOG](../CHANGELOG.md)) needs nothing more than a
minor one. The cookie Secret is kept, so everyone stays signed in. As with
`install.sh`, a running cluster operation delays the restart until it
finishes (`Recreate`, up to ~17 minutes); the ConsoleLink hook runs once the
new pod is ready.

To roll back, revert that commit. Only releases from v2.2.0 on have the
chart; to go further back, use `make rollback` from a clone
([UPGRADING §6](UPGRADING.md#6-roll-back)), after removing the Application
without deleting its resources.

`oc rollout undo` does not work with Argo CD either: the next sync puts back
what Git says.

## 7. Removing it

What happens to the app's objects depends on how the Application goes
([Argo CD: App Deletion](https://argo-cd.readthedocs.io/en/stable/user-guide/app_deletion/)):

- **Cascading deletion** removes the Application and every object it
  synced. That happens when the Application carries the finalizer
  `resources-finalizer.argocd.argoproj.io` (the examples in
  [section 9](#9-examples) set it) and is deleted, by `argocd app delete` (it
  adds the finalizer), by `kubectl delete`, or by its parent: an app of apps
  pruning it after you remove its manifest from Git, or an ApplicationSet
  when the cluster no longer matches or the ApplicationSet is deleted. The
  ApplicationSet controller sets that finalizer on the Applications it
  generates unless `syncPolicy.preserveResourcesOnDeletion: true`
  ([Argo CD: ApplicationSet deletion](https://argo-cd.readthedocs.io/en/stable/operator-manual/applicationset/Application-Deletion/)).
- **Non-cascading deletion** removes only the Application: an Application
  without the finalizer (removing its manifest from Git deletes it, but
  the objects stay), `argocd app delete --cascade=false`, or an
  ApplicationSet with `preserveResourcesOnDeletion: true`. The app keeps
  running, unmanaged; remove it with `install.sh uninstall` as below.

A cascading deletion removes everything the chart rendered: the
Deployment, Service, Route, NetworkPolicy, ServiceMonitor, PrometheusRule,
the ServiceAccount, the ClusterRole and ClusterRoleBinding
`<APP_NAME>-<NAMESPACE>`, and the Roles in `<NAMESPACE>`, `kube-system` and
`openshift-marketplace`; with `profile: gitops` also the Role in
`redhat-ods-operator` and the ValidatingAdmissionPolicy and its binding
`<APP_NAME>-<NAMESPACE>-gitops`.

What stays even then:
- the namespace, when `CreateNamespace=true` created it: Argo CD creates it
  without tracking it (`controller/sync_namespace.go` in Argo CD), so it is
  not deleted with the application. With it stay Secret `<APP_NAME>-proxy`
  and the app's ConfigMaps (activity log, snapshot, operation marker);
- ConsoleLink `<APP_NAME>-<NAMESPACE>`, created by a Job;
- with `profile: full`: Secret `<APP_NAME>-oauth-client`, and, where the
  PostDelete hook did not remove it (Argo CD before 2.10,
  `gitops.oauthClient.removeOnDelete: false` or `gitops.oauthClient.enabled:
  false`, a non-cascading deletion, whose hook keeps the client while the
  app's Route exists, or a failed hook), OAuthClient
  `<APP_NAME>-<NAMESPACE>` and the sign-ins it issued. Remove that client:
  with `grantMethod: auto` and the OAuth server's implicit flow, whoever
  later serves its redirect host (a Route with that host, once the namespace
  is gone) could collect a signed-in user's token from a crafted link
  ([SECURITY.md](../SECURITY.md#the-oauthclient-400)). Deleting the
  namespace removes neither the client nor its sign-ins (live-checked:
  the client stays); `install.sh uninstall` below still removes both
  after the namespace is gone;
- the hook objects of a failed last run.

**When the PostDelete hook fails** (a read or delete refused), what Argo CD
does depends on its version:

- Argo CD 2.12 to 3.1 (OpenShift GitOps 1.14 to 1.19): a failed Job counts
  as done (`executePostDeleteHooks` waits only while a hook is
  `Progressing`), so Argo CD deletes the Application anyway. The hook
  objects with a delete policy that matches the hooks' health go
  (`cleanupPostDeleteHooks`): the ServiceAccount, Role, RoleBinding,
  ClusterRole and ClusterRoleBinding carry `HookFailed`, so they are
  deleted; the failed Job `<APP_NAME>-oauthclient-removal` stays with its
  log, and the OAuthClient and its sign-ins stay. Remove them with the
  commands below.
- Argo CD 3.3 and later (OpenShift GitOps 1.20 and later): Argo CD deletes
  the failed Job, keeps the Application and runs the hook again
  (`executeHooks` in `controller/hook.go`), until it succeeds. To give up,
  remove the Application's `post-delete-finalizer.argocd.argoproj.io`
  finalizers and run the commands below.
- Argo CD 2.10 and 2.11 (OpenShift GitOps 1.12 and 1.13): the controller
  panics on the hook's RBAC objects and the deletion hangs; use
  `gitops.oauthClient.removeOnDelete: false` there (section 4). If an
  Application is already stuck, remove its
  `post-delete-finalizer.argocd.argoproj.io` finalizers, then the hook
  objects and the client with the commands below.

If a hook's RBAC object was not deleted (by hand, or an Argo CD that
stopped part way), the ClusterRoles `<APP_NAME>-<NAMESPACE>-oauthclient`
(OAuthClient `create`) and `<APP_NAME>-<NAMESPACE>-oauthclient-removal`
(list and delete every OAuthAccessToken) and their bindings carry the
instance label, so the `clusterrole,clusterrolebinding -l` command below
removes them; the namespaced ones go with the namespace.

Remove those, or after a non-cascading deletion the whole app, once the
Application is gone (with it still there, Argo CD would recreate the app),
with `install.sh uninstall --namespace <NAMESPACE> --app-name <APP_NAME>`,
which deletes the cluster-scoped objects and the Roles in other namespaces
by the instance label, then the namespace, or by hand:

```bash
oc delete oauthclient <APP_NAME>-<NAMESPACE>   # check its labels name this install: oc get oauthclient <APP_NAME>-<NAMESPACE> --show-labels
oc delete oauthaccesstokens --field-selector clientName=<APP_NAME>-<NAMESPACE>   # deleting the client does not end its sign-ins
oc delete consolelink,clusterrole,clusterrolebinding -l app.kubernetes.io/instance=<APP_NAME>-<NAMESPACE>
# hook RBAC a failed or interrupted run left (also matched by the line above):
oc delete clusterrole,clusterrolebinding <APP_NAME>-<NAMESPACE>-oauthclient <APP_NAME>-<NAMESPACE>-oauthclient-removal --ignore-not-found
oc delete job,serviceaccount,role,rolebinding -n <NAMESPACE> <APP_NAME>-oauthclient-removal --ignore-not-found
# profile gitops only (install.sh uninstall does not know these):
oc delete validatingadmissionpolicy,validatingadmissionpolicybinding -l app.kubernetes.io/instance=<APP_NAME>-<NAMESPACE>
oc delete role,rolebinding -n redhat-ods-operator -l app.kubernetes.io/instance=<APP_NAME>-<NAMESPACE>
oc delete project <NAMESPACE>
```

RHOAI and everything the app created on the cluster (catalog, pull secret,
test resources) stay, as with `install.sh uninstall`.

## 8. What Argo CD needs

- **Cluster-admin on the destination**, or the equivalent. The Template
  creates a ClusterRole, Roles in `kube-system` and `openshift-marketplace`,
  and their bindings, and Kubernetes lets a client grant only permissions it
  holds itself (or with `escalate`/`bind`). The hooks add a ClusterRole for
  ConsoleLinks, and with `profile: gitops` a ValidatingAdmissionPolicy and
  its binding. This is the same requirement as `install.sh`'s
  cluster-admin check.
- **OpenShift 4.17 or later for `profile: gitops`**: its admission policy is
  `admissionregistration.k8s.io/v1`, stable since Kubernetes 1.30
  ([Kubernetes: Validating Admission Policy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/)),
  which OpenShift 4.17 uses (its release notes). On an older cluster the
  sync fails on that object; use `profile: full` there. When Argo CD reaches a managed cluster through a
  proxy identity, check that admission on that cluster allows a
  NetworkPolicy and Roles in those namespaces.
- **Annotation-based resource tracking**. Argo CD then marks its objects
  with the `argocd.argoproj.io/tracking-id` annotation only
  ([resource tracking](https://argo-cd.readthedocs.io/en/stable/user-guide/resource_tracking/)).
  Where to set it, and what you get without setting it:
  - *OpenShift GitOps*: set `spec.resourceTrackingMethod: annotation` on the
    `ArgoCD` CR (for the default instance, `openshift-gitops` in namespace
    `openshift-gitops`). The operator writes `argocd-cm` from the CR on
    every reconcile, so an edit of `argocd-cm` itself is undone; an
    `application.resourceTrackingMethod` entry under `.spec.extraConfig`
    also works and wins over the field. Unset, the default is `label` up to
    OpenShift GitOps 1.18 and `annotation` from 1.19
    ([gitops-operator docs/upgrading.md](https://github.com/redhat-developer/gitops-operator/blob/master/docs/upgrading.md),
    "Resource tracking method default changed from `label` to
    `annotation`").
  - *Upstream Argo CD*: `application.resourceTrackingMethod: annotation` in
    `argocd-cm`; the default since Argo CD 3.0
    ([upgrade notes](https://argo-cd.readthedocs.io/en/stable/operator-manual/upgrading/2.14-3.0/)).

  The other two methods affect this chart in two separate ways:
  - *The instance label is overwritten* with `label` and with
    `annotation+label`: both write the application name into the
    instance label, `app.kubernetes.io/instance` by default (`SetAppInstance`
    in Argo CD's `util/argo/resource_tracking.go`). The Template sets that
    label to `<APP_NAME>-<NAMESPACE>` on its ClusterRole,
    ClusterRoleBinding and its Roles in other namespaces, and
    `install.sh uninstall` deletes by it; after
    the overwrite it no longer finds them. Avoid it with `annotation`
    tracking, or set `application.instanceLabelKey` in `argocd-cm` to another
    key (for example `argocd.argoproj.io/instance`) so Argo CD writes that
    label instead.
  - *Adoption and pruning by label* happen with `label` tracking only. There
    Argo CD treats every object whose instance label equals the
    application's name as part of the application; with `annotation+label`
    the label is informational and ownership is the tracking annotation. So
    under `label` tracking, an Application named `<APP_NAME>-<NAMESPACE>`
    would claim the ConsoleLink the hook creates (same label value, not in
    Git) and, with `prune`, delete it.
- **The chart's repository.** The GitLab project is not public, so point
  Argo CD at the public GitHub mirror,
  `https://github.com/DaoDaoNoCode/rhoai-nightly-updater.git`, which has the
  same release tags.
- **Images.** The nodes pull `registry.redhat.io` images (oauth-proxy, the
  CLI) with the cluster's global pull secret, as with `install.sh`.

**When Argo CD also manages RHOAI.** Deploying the updater with Argo CD does
not change how it works with an RHOAI that Argo CD manages, whatever its
tracking method: it lists Argo CD's Applications and treats the catalog,
Subscription and DataScienceCluster as managed when an Application lists
them in `status.resources` (the tracking annotation or the instance label
only names the application; an Argo CD on another cluster, a hub, is only
seen through ACM's AppliedManifestWork API or `argocd cluster add`'s
ClusterRoleBinding or RoleBindings, and counts as managing marked objects
when one is there), and treats Git as the source of truth there
([CLUSTER_CHANGES: Update when Argo CD manages the operator](CLUSTER_CHANGES.md#update-when-argo-cd-manages-the-operator),
[RUNBOOK §13](../RUNBOOK.md#13-clusters-managed-by-argo-cd)). Keep the
updater in its own Application, apart from the one that manages RHOAI.

## 9. Examples

### One Application

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: rhoai-nightly-updater
  namespace: openshift-gitops
  # Deleting the Application deletes the app's objects (section 7).
  finalizers:
    - resources-finalizer.argocd.argoproj.io
spec:
  project: default
  sources:
    # The chart, at a release tag.
    - repoURL: https://github.com/DaoDaoNoCode/rhoai-nightly-updater.git
      targetRevision: v3.0.0
      path: deploy/chart
      helm:
        releaseName: rhoai-nightly-updater
        valueFiles:
          - $values/apps/rhoai-nightly-updater/values.yaml
    # The values, from your GitOps repository.
    - repoURL: https://github.com/<org>/<gitops-repo>.git
      targetRevision: HEAD
      ref: values
  destination:
    server: https://kubernetes.default.svc
    namespace: rhoai-nightly-updater   # = parameters.NAMESPACE (the default)
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
    syncOptions:
      - CreateNamespace=true
    # profile gitops has a Role in redhat-ods-operator: retry until RHOAI
    # created that namespace (section 5).
    retry:
      limit: -1
      backoff:
        duration: 30s
        factor: 2
        maxDuration: 10m
```

`apps/rhoai-nightly-updater/values.yaml` in the GitOps repository:

```yaml
parameters:
  IMAGE: quay.io/juntao_wang/rhoai-nightly-updater:v3.0.0@sha256:<digest>
  OAUTH_PROXY_IMAGE: registry.redhat.io/openshift4/ose-oauth-proxy-rhel9:v4.17@sha256:<digest>
```

### An ApplicationSet for every cluster

In a GitOps repository that adds each app as `apps/<name>/application.yaml`
(an Application that syncs `apps/<name>/hub`), the ApplicationSet goes in
`apps/rhoai-nightly-updater/hub/`. The `clusters` generator makes one
Application per Argo CD cluster secret that matches the selector; each
renders the chart at the release tag with the shared values, then the
cluster's own file (for example its OCP minor version's oauth-proxy image):

```yaml
apiVersion: argoproj.io/v1alpha1
kind: ApplicationSet
metadata:
  name: rhoai-nightly-updater
  namespace: openshift-gitops
spec:
  goTemplate: true
  goTemplateOptions: ["missingkey=error"]
  generators:
    - clusters:
        selector:
          matchLabels:
            rhoai-nightly-updater: "true"
  template:
    metadata:
      name: 'rhoai-nightly-updater-{{ .name }}'
      namespace: openshift-gitops
      # The ApplicationSet controller adds this finalizer anyway unless
      # syncPolicy.preserveResourcesOnDeletion is true; listed so the
      # deletion behaviour is visible (section 7).
      finalizers:
        - resources-finalizer.argocd.argoproj.io
    spec:
      project: default
      sources:
        - repoURL: https://github.com/DaoDaoNoCode/rhoai-nightly-updater.git
          targetRevision: v3.0.0
          path: deploy/chart
          helm:
            releaseName: rhoai-nightly-updater
            # values-<cluster>.yaml is optional.
            ignoreMissingValueFiles: true
            valueFiles:
              - $values/apps/rhoai-nightly-updater/values.yaml
              - $values/apps/rhoai-nightly-updater/values-{{ .name }}.yaml
        - repoURL: https://github.com/<org>/<gitops-repo>.git
          targetRevision: HEAD
          ref: values
      destination:
        server: '{{ .server }}'
        namespace: rhoai-nightly-updater
      syncPolicy:
        automated:
          prune: true
          selfHeal: true
        syncOptions:
          - CreateNamespace=true
        retry:
          limit: -1
          backoff:
            duration: 30s
            factor: 2
            maxDuration: 10m
```

Select only clusters that run RHOAI ([section 5](#5-the-namespace)): the
simplest way is the selector of the ApplicationSet that installs RHOAI. In
ai-grid-tenant that is `apps/rhoai/hub/01-applicationset.yaml`, whose
`clusters` generator selects
`apps.open-cluster-management.io/acm-cluster: "true"`, the label ACM's
GitOpsCluster integration puts on the Argo CD cluster Secret of every
cluster it places (`local-cluster`, the hub, included); RHOAI runs on all of
them there, so use the same `matchLabels` here. Where RHOAI goes only to
some of them, label those cluster Secrets (or the ManagedClusters the
GitOpsCluster's Placement selects) and select that label in both
ApplicationSets.

`apps/rhoai-nightly-updater/values-<cluster>.yaml`, for a cluster on another
OCP minor version:

```yaml
parameters:
  OAUTH_PROXY_IMAGE: registry.redhat.io/openshift4/ose-oauth-proxy-rhel9:v4.19@sha256:<digest>
```

To check what a values file renders, without a cluster:

```bash
helm template rhoai-nightly-updater deploy/chart -n rhoai-nightly-updater -f values.yaml
```

## 10. Moving an install from `install.sh` to Argo CD

Use the same `NAMESPACE` and `APP_NAME` and the release the install runs
(or a newer one). Argo CD takes over the existing objects on its first sync
(it applies over them and adds its tracking annotation), the session hook
finds Secret `<APP_NAME>-proxy` and keeps it, so nobody is signed out, and
the ConsoleLink hook takes over the link. From then on, change the install
only in Git; do not run `install.sh` or `make upgrade` on it.

With `profile: gitops` (the default) the chart renders its RBAC objects
under the names `install.sh` used, so the first sync applies the gitops
profile's rules over the full ones; nothing of the full RBAC needs to stay.
That includes the Role `install.sh` created in `kube-system` (`get` and
`patch` on Secret `additional-pull-secret`): the chart renders it with no
rules, because Argo CD only changes objects it renders, and a Role it does
not render would keep its grant. Check after the first sync that it did:

```bash
oc get clusterrole <APP_NAME>-<NAMESPACE> -o yaml   # no create, patch or delete
oc auth can-i get secret/additional-pull-secret -n kube-system \
  --as=system:serviceaccount:<NAMESPACE>:<APP_NAME>  # no
```

Diagnostics checks the second one for you (*ServiceAccount Secret access*,
with a SelfSubjectAccessReview, which needs no RBAC of its own), and also
reports any other binding that lets the ServiceAccount read Secrets. Whatever RBAC the ServiceAccount still holds, the
admission policy keeps it from writing other Subscriptions, other catalogs
or OperatorGroups ([section 11](#11-profiles)).

An install from before v1.0.0 (an image on `:latest`, a `COOKIE_SECRET`
environment value, objects named `<APP_NAME>`) needs the cleanup only
`install.sh` does: upgrade it with `install.sh` first
([UPGRADING](UPGRADING.md)), then move it.

## 11. Profiles

The updater runs one of two profiles, set by the environment variable
`PROFILE` (the Template parameter of the same name; the chart sets it from
its `profile` value). Any other value stops it at startup. The UI reads the
profile from `GET /api/version` and hides what the profile refuses.

| Profile | For | What the updater does | RBAC |
|---|---|---|---|
| `full` (default of the Template, `install.sh` and `make`) | the dashboard team's development clusters | everything: Update, Install a different build, Re-deploy, the cluster setup, Build Explorer, Dashboard Dev, the Environment page, DataScienceCluster changes, Diagnostics fixes | the Template's (`deploy/template.yaml`) |
| `gitops` (default of the chart) | clusters where Argo CD (or, for the catalog, an ACM policy) manages RHOAI from Git, including clusters that serve tenants | Update's Argo CD path only: install the build the catalog Git manages serves (or the same build again), plus its dry run and the Status, Components and Diagnostics reads | `deploy/rbac-gitops.yaml` (with the chart) |

The chart defaults to `gitops` because it is the Argo CD install: on such a
cluster Git is the source of truth, Argo CD undoes most changes the full
profile would make, and the full profile's RBAC lets the ServiceAccount do
far more than installing a build (create Secrets and patch Deployments in
any namespace, create Subscriptions and write CatalogSources, which
installs any operator, delete admission webhooks). Choose `profile: full`
only for a development cluster where the updater should do everything, as
with `install.sh`.

### What the gitops profile allows

| Route | Why |
|---|---|
| `GET /api/status`, `/api/operation`, `/api/activity`, `/api/update-check` | the Status page |
| `GET /api/components` | the Components page (read only) |
| `GET /api/components/dsc` | the Components page's component tree: the DataScienceCluster, its CRD and the installed CSV's `alm-examples` (read only; the plans and every change are refused) |
| `GET /api/diagnostics` | the Diagnostics page (findings only, no fixes) |
| `POST /api/update/stream`, `POST /api/update` (dry run) | Update, through `UpdateStreamGitOpsProfile` and `UpdateDryRunGitOpsProfile` (`gitops.UpdateStream` and `UpdateDryRun` in `pkg/cluster/internal/gitops/gitops_profile.go`) |
| `GET /api/user/permissions` | tells the UI whether the user is a cluster-admin; it makes no ServiceAccount call |
| `POST /api/pageview` | counts page views in memory for `/metrics`; no cluster call, bounded labels |

Every other route answers **403** with `errorCode` **`profile_gitops`**,
before authentication and before any API call (`pkg/api/routes.go`,
`gitOpsRefused`; a test fails for a route that is in neither list). The
reads need the same cluster-admin check as every change (a
SelfSubjectAccessReview with the user's own token for `*` on `*`): on a
cluster that serves tenants many people can sign in, and what the
ServiceAccount reads, such as pods and events in every namespace, is not
theirs to see. Other users get 403 `forbidden` and the UI shows
"Cluster-admin required".

### Sign-in in the gitops profile

Nothing in the gitops profile acts with the user's token: Update acts with
the ServiceAccount (its admission policy matches that username, so a change
with the user's token would bypass it), the reads are the ServiceAccount's,
and the user's token only identifies the user and runs the cluster-admin
check. So the chart signs users in as 3.x did, with the app's
ServiceAccount as the OAuth client: oauth-proxy
`--openshift-service-account=<APP_NAME>` and
`--scope=user:info user:check-access`, and the ServiceAccount's
`serviceaccounts.openshift.io/oauth-redirectreference.primary` annotation
names Route `<APP_NAME>`. The OAuth server allows a ServiceAccount client
no more than those scopes, the list-projects scopes and roles in its own
namespace, so the session cookie carries a token that cannot change the
cluster. There is no OAuthClient, no Secret `<APP_NAME>-oauth-client` and
no hook with a right on OAuthClients; the app never asks a gitops user to
"Log out and log in again" for the scope. The chart takes the Template's
three sign-in arguments and its client Secret volume out
(`rnu.gitopsSignIn` in `deploy/chart/templates/_helpers.tpl`) and fails the
render if the Template no longer has them; `scripts/test-chart.sh` checks
both profiles' sign-in.

Switching a deployed chart from `profile: full` to `gitops` leaves the full
profile's OAuthClient: delete it and its sign-ins (`oc delete oauthclient
<APP_NAME>-<NAMESPACE>`, `oc delete oauthaccesstokens --field-selector
clientName=<APP_NAME>-<NAMESPACE>`) and Secret `<APP_NAME>-oauth-client`.

### How Update works there

Update in the gitops profile is Update's Argo CD path
([CLUSTER_CHANGES](CLUSTER_CHANGES.md#update-when-argo-cd-manages-the-operator))
with these differences:

- It refuses (`profile_gitops`) unless Argo CD or an ACM policy manages
  CatalogSource `rhoai-catalog-dev`:
  - Argo CD: an Application lists the catalog in its `status.resources`
    (with annotation or label tracking alike), or it could not be asked (a
    read error counts as managed). A left-over annotation or label does not
    count ([RUNBOOK §13](../RUNBOOK.md#13-clusters-managed-by-argo-cd)).
  - ACM: an enforced ConfigurationPolicy applies the catalog, so the
    catalog's `managedFields` show manager `config-policy-controller`
    owning `f:spec`. An entry that owns only `f:status` does not count.
    The updater reads this from the same GET of the catalog; it never reads
    Policies or ConfigurationPolicies.

  Argo CD wins when both manage the catalog. Messages name the manager:
  `Argo CD application "<name>"` or `an ACM policy
  (config-policy-controller)`. The full profile treats an ACM-managed
  catalog the same way: it never replaces it and takes Update's Argo CD
  path. Limit: a `managedFields` entry outlives a policy removed with
  `pruneObjectBehavior: None` (the default), so the catalog then still
  counts as managed. That is the safe direction: the updater still refuses
  to replace the catalog, and only installs what the catalog serves.
- It reads no Secret, so not `kube-system/additional-pull-secret` either.
  Update logs that the cluster's own pull secrets are used (the global
  `openshift-config/pull-secret`, and any pull secret the catalog names,
  which Git or ACM manage); it does not read or check them. The catalog
  must serve the build before anything is deleted (below), which proves
  the catalog image pulls. A missing credential for the bundle or operator
  images fails the install, and Update restores as after any failed
  install. The Status page shows the pull secret as *Not used*.

  <a id="workbench-images-on-rosa-hcp"></a>**Workbench images on ROSA HCP.** The internal registry, which pulls
  RHOAI's workbench images, does not see `kube-system/additional-pull-secret`
  ([SECURITY.md](../SECURITY.md#the-internal-registrys-copy-of-the-pull-secret-rosa-hcp-500)).
  The full profile copies the `quay.io/rhoai` entry into Secret
  `rhoai-nightly-updater-pull` in RHOAI's applications namespace; this
  profile does not. Manage that Secret in Git, or let a cluster-admin create
  it (the token is read at a silent prompt and reaches `jq` through its
  environment, not its arguments):

  ```bash
  NS=$(oc get dscinitializations -o jsonpath='{.items[0].spec.applicationsNamespace}')
  printf 'quay.io/rhoai auth token (base64 user:password): '; read -rs QUAY_AUTH; echo
  [ -n "$QUAY_AUTH" ] && [ -n "$NS" ] && QUAY_AUTH="$QUAY_AUTH" jq -n '{auths: {"quay.io/rhoai": {auth: $ENV.QUAY_AUTH}}}' \
    | oc create secret generic rhoai-nightly-updater-pull -n "$NS" --type=kubernetes.io/dockerconfigjson --from-file=.dockerconfigjson=/dev/stdin
  ```
- It **never writes a CatalogSource**. The full profile checks the build in a
  temporary verification catalog first; the gitops profile cannot, because
  OLM sets a CatalogSource's `spec.image` from its
  `olm.catalogImageTemplate` annotation (operator-lifecycle-manager
  `pkg/controller/operators/catalogtemplate/operator.go`), and an admission
  policy cannot read annotations, so any catalog the ServiceAccount could
  create could run any image. Instead Update waits until the catalog Git
  manages serves the image (its `spec.image` is the image, a registry pod
  runs it and is Ready, no pod runs another image, the catalog is `READY`)
  and reads the channel's head and build from that catalog's
  PackageManifest. Right after the catalog pod was replaced, the
  PackageManifest can still list the previous build for a short while (OLM's
  packageserver serves it from a cache it refreshes when the CatalogSource
  or its connection changes), while OLM installs from the registry pod. So
  the recreated Subscription pins `startingCSV` to the head Update checked:
  with nothing installed, OLM's resolver considers only that CSV and reports
  the Subscription unresolvable when the catalog lacks it
  (operator-lifecycle-manager
  `pkg/controller/registry/resolver/resolver.go`). If Git rolled the catalog
  back to an older version, Update then fails with `resolution_failed`
  instead of letting OLM install the older one, and the restore pins the
  CSV it removed, so it installs that CSV again or nothing. A newer build of
  the same CSV name is reported as `install_mismatch` (the installed CSV is
  not the build Update read) and the operator is kept: run Update again.
  Once installed the pin has no effect, so Argo CD dropping it on a later
  sync changes nothing.
- Before it deletes anything it checks that the admission policy below
  allows the Subscription it will create **and** the Subscription the
  restore would put back after a failure, using the same rule as the policy
  (`gitOpsSubscriptionProblem`, kept in step with the policy's CEL by
  `pkg/cluster/gitops_policy_test.go`). A Subscription from another catalog
  (for example `redhat-operators` while Argo CD manages only the catalog),
  in another `sourceNamespace`, or with a `spec.config` the policy refuses
  is a refusal with *Nothing was changed*: fix the Subscription in Git, or
  extend `gitops.subscriptionEnvAllowlist`. It checks the live Subscription
  again right before the first deletion, and once more right before it
  deletes the Subscription. If Git changed the Subscription to something
  the policy refuses in that last window (after the old CSV was deleted),
  Update leaves the Subscription as Git sets it and does not run the
  restore; OLM then installs nothing until the Subscription is fixed in Git.
- It never creates the operator namespace or OperatorGroup (Git does; a
  missing or unusable one is a refusal) and never ends a Dashboard Dev
  session (it refuses while one is active).
- It runs only while the admission policy and its binding are in place
  ([below](#the-admission-policy)).

### No registry access

The gitops profile never contacts Quay, another registry or GitHub: it
holds no registry credential, and every page's build information comes from
the cluster. Its routes have their own entry points
(`GetStatusGitOps`, `GetComponentsGitOps`, `DiagnoseClusterGitOps`,
`GetDSCManagerGitOps`, `HandleUpdateCheckGitOps`, and Update and its dry
run; all but the update check mark their client so RHOAI's Subscription is
read by its name only, never listed), and
`pkg/cluster/gitops_offline_test.go` fails when anything reachable from
the profile's routes sends a request to another host than the API server
(on the reference graph of the RBAC test below).

| Page or action | Build information, and where it comes from |
|---|---|
| Status, *Installed* and *In Git* | the catalog image's tag and digest (CatalogSource `spec.image`); the build the catalog serves (head CSV of the channel, its `containerImage` and `createdAt`) from its PackageManifest |
| Status, *Latest* | not looked up: "Git picks the build. A newer nightly arrives as a change in Git (for example a Renovate or Dependabot pull request); the gitops profile does not check Quay." (the ACM policy instead of Git when a policy manages the catalog) |
| Status, pull secret | not read: *Not used* |
| Components | the Deployments, pods, DSC and component CRs; the operator build from the installed CSV's `containerImage` and `createdAt`; no image labels (commit, build date, version per image), which only the registry has; DSC defaults from the CSV's `alm-examples` only, not the GitHub sample |
| Diagnostics | every check but *Pull secret*, plus *ServiceAccount Secret access*: SelfSubjectAccessReviews that fail when the ServiceAccount can still read Secrets (left by `install.sh`, or a binding added by hand) |
| Update dry run | the version check uses the head the catalog serves (PackageManifest); while the catalog does not serve the image yet it compares the release tag, and says so |
| Update | the build from the catalog's PackageManifest (below); no pull secret |
| The updater's own releases | not checked (`GET /api/update-check` answers `pinnedInGit`): the chart pins the release in Git, so a newer one arrives as a change there |

### Its RBAC

`deploy/rbac-gitops.yaml` holds exactly what the gitops profile's routes
can request with the ServiceAccount. `pkg/cluster/rbac_gitops_test.go`
type-checks `main.go`, `pkg/api` and `pkg/cluster`, builds a reference graph
from the gitops routes (`api.gitOpsRoutes`) and the startup code, derives
the API requests of every function it reaches, and fails when the file
misses one or grants one no reached function makes. It also fails if the
graph misses a function that calls the API at all, and if any CatalogSource,
OperatorGroup or namespace write, or an InstallPlan create, is reachable.

| Where | Rules | Used by |
|---|---|---|
| cluster-wide (ClusterRole) | reads only: `get`/`list` of what Status, Components and Diagnostics read (cluster version, console, IDMS, ImageContentSourcePolicies, nodes, events, namespaces, pods, services, endpointslices, deployments, replicasets, webhook configurations, CRDs, DSC, DSCI, Platform, module CRs of the components and services groups, CSVs, OperatorGroups, prerequisite operands named `cluster`, certificates, ClusterRoles and ClusterRoleBindings, Argo CD Applications), `get` RoleBinding `argocd-manager-role-binding` (by that name only), `get` namespace `redhat-ods-operator`, and `get` of the admission policy and binding `<APP_NAME>-<NAMESPACE>-gitops` | the reads; Update's checks; the policy check. The 4.0.0 additions are audited in [SECURITY.md](../SECURITY.md#serviceaccount-rbac) (both profiles) |
| `redhat-ods-operator` (Role) | Subscription `rhods-operator` `get`/`patch`/`delete`, Subscriptions `create`; CSVs `delete`; InstallPlans `get`/`list`/`patch`/`delete`; ConfigMap `odh-upgrade-acks` `get` | Update deletes the old InstallPlan and CSV, deletes and at once recreates the Subscription, approves the InstallPlan it caused under Manual approval, restores on failure |
| `kube-system` (Role) | none: an empty Role, with its binding, under the name `install.sh` used | a moved install loses `install.sh`'s grant on `additional-pull-secret` on the first sync ([section 10](#10-moving-an-install-from-installsh-to-argo-cd)) |
| `openshift-marketplace` (Role) | CatalogSources `get`; PackageManifests `list` | reading the catalog Git manages and what it serves |
| `<NAMESPACE>` (Role) | the app's three ConfigMaps | activity log, snapshot, operation lock and marker |

No Secret is read, created or patched, no Deployment, namespace, CatalogSource or
OperatorGroup is written, no webhook configuration is deleted.

### The admission policy

RBAC cannot limit `create` by name
([Kubernetes RBAC](https://kubernetes.io/docs/reference/access-authn-authz/rbac/#referring-to-resources))
nor look into a Subscription's spec, so the gitops profile also ships a
ValidatingAdmissionPolicy and binding, `<APP_NAME>-<NAMESPACE>-gitops`
(sync wave -1, before the Deployment). For requests of the updater's
ServiceAccount only
(`request.userInfo.username == 'system:serviceaccount:<NAMESPACE>:<APP_NAME>'`):

- **Subscriptions**: only `rhods-operator` in `redhat-ods-operator`, for
  package `rhods-operator` from CatalogSource `rhoai-catalog-dev` in
  `openshift-marketplace`, with no `spec.config` or a `spec.config` that
  holds only `env`, each entry only `name` and `value`, the name in
  `gitops.subscriptionEnvAllowlist`. OLM applies every `SubscriptionConfig`
  field (`env`, `envFrom`, `volumes`, `volumeMounts`, `resources`,
  `nodeSelector`, `tolerations`, `affinity`, `selector`, `annotations`;
  operator-framework/api `pkg/operators/v1alpha1/subscription_types.go`) to
  the operator's Deployment, so a `RELATED_IMAGE_*` variable or a volume
  would change what the operator runs.
- **CatalogSources and OperatorGroups**: no create, update or delete.
- **InstallPlans** (in `redhat-ods-operator`): no create; an update may only
  approve (`spec.approved` from `false` to `true`, every other spec field
  unchanged) a plan whose CSVs are all `rhods-operator.*`; a delete only of
  such a plan.
- **ClusterServiceVersions**: only deleting a `rhods-operator.*` CSV in
  `redhat-ods-operator`.

**`gitops.subscriptionEnvAllowlist`** defaults to `["DISABLE_DSC_CONFIG"]`:
the one variable the AI Grid GitOps chart puts on the RHOAI Subscription
(`charts/rhai-on-openshift-chart/templates/operator/operator.yaml` in
opendatahub-io/odh-gitops, branch `feature-ai-grid`, which
kahowell/ai-grid-tenant's ApplicationSet uses, and in pierDipi/odh-gitops;
ai-grid-tenant sets no further `operator.rhoai.olm.config`). The chart
renders it into the policy and into the app (`SUBSCRIPTION_ENV_ALLOWLIST`),
so both check the same list. If Git adds a variable, for example a
`RELATED_IMAGE_*` override the chart documents, Update refuses until the
allowlist names it: decide that in Git, knowingly.

The policy holds whatever RBAC the ServiceAccount has, for example RBAC left
from a full-profile install. `deploy/rbac-gitops.yaml` cites the Kubernetes
and OLM documentation or source for every field and variable it uses.
`pkg/cluster/gitops_policy_test.go` evaluates the policy's CEL with cel-go
(the library the API server uses) on every case of
`pkg/cluster/testdata/gitops-policy-cases.json`, next to the Go rule, and
`scripts/test-chart.sh` checks how it renders. Its enforcement can only be
tested on a cluster.

**Is it enforcing?** The app reads the policy and its binding by name at
startup, every minute, before every Update and again right before Update's
first deletion. Both must be exactly this release's: the image embeds
`deploy/rbac-gitops.yaml` and renders it with the pod's namespace, name and
allowlist, ignoring only the fields the API server fills in (empty
selectors, `matchPolicy: Equivalent`, a rule's `scope: "*"`). So a binding
narrowed with `matchResources`, an added match condition, a dropped
validation, `failurePolicy: Ignore` or `validationActions` without `Deny`
all turn Update off, and so does an allowlist other than the pod's: Argo CD
applies a changed policy (sync wave -1) before it replaces the pod, and an
Update still running in the old pod stops before it deletes a Subscription
it could not create again. Without a matching policy Update answers 503
`admission_policy_missing` and the Status page says so (the page reads the
state again every minute); reads keep working. What this cannot cover:
- the seconds between Argo CD creating the Deployment and the policy (sync
  waves order the apply, they do not wait for the API server to load the
  policy), and between a check and the requests that follow it: someone
  who can delete the policy can also act on the cluster directly;
- that the API server enforces what exists: a policy that exists but does
  not compile still denies, because `failurePolicy` is `Fail`.

### Choosing the full profile

Set `profile: full` in the values. The chart then renders the Template
exactly as before (its RBAC, no admission policy), and the updater offers
every feature, including the verification catalog. Moving back to `gitops`
applies its RBAC over the full one (same object names; check it as in
[section 10](#10-moving-an-install-from-installsh-to-argo-cd)) and adds the
policy.
