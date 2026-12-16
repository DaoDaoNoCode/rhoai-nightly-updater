package dashdev

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/registry"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// SessionAnnotation holds the Dashboard Dev session (dashboardDevSession, JSON)
// on the dashboard module's operator Deployment.
const SessionAnnotation = components.DashboardDevAnnotation

// dashboardDevLastActionAnnotation records who last deployed or reverted and
// when. It lives next to the session on the dashboard module's operator
// Deployment (dashboard_operator_discovery.go) and,
// unlike the session, survives a revert. The platform controller applies that
// Deployment with server-side apply and never sets these annotations, so it
// leaves them alone.
const dashboardDevLastActionAnnotation = components.DashboardDevAnnotation + "-last-action"

// PlatformVersionAnnotation is stamped by the platform deployer on every
// resource it applies (odh-platform-utilities framework
// controller/actions/deploy/action_deploy.go, SuffixVersion = rr.Release.Version).
const PlatformVersionAnnotation = "platform.opendatahub.io/version"

// OperatorDefaultReplicas is the dashboard-operator chart default
// (rhods-operator rhoai-3.6 prefetched-charts/dashboard-operator/values.yaml,
// manager.replicas: 1). Only Revert uses it, to scale up an operator left at
// 0 replicas by the pause of earlier versions of this tool (up to 5.0.0-alpha.3) (or outside the
// tool) when the session does not record the original count.
const OperatorDefaultReplicas = 1

// Dashboard build flavors. The odh-dashboard Konflux pipelines
// (.tekton/odh-dashboard-pull-request.yaml and -push.yaml) build the host image
// with BUILD_MODE=RHOAI (RHOAI logo, product name and docs links) and publish
// odh-pr-<N> (rhoai-konflux-tasks rhoai-init: PR_TAG="odh-pr-${PR_NUMBER}") and
// odh-stable (every push to main). OpenShift CI (openshift/release ci-operator
// config) builds the default BUILD_MODE=ODH and publishes pr-<N> and main.
const (
	FlavorRHOAI = "rhoai"
	FlavorODH   = "odh"
)

var dashboardDevMu sync.Mutex
var dashboardDigestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// The immutable tags main builds are also published under, which Deploy
// latest main pins to so the image reference names the commit. OpenShift CI's
// postsubmit mirrors :main to :main-<first 7 hex of the commit>; Konflux tags
// every push build with the full 40-hex commit next to :odh-stable. The same
// scheme holds for every module repository.
var (
	dashboardODHCommitTagPattern = regexp.MustCompile(`^main-[0-9a-f]{7,40}$`)
)

type dashboardContainer struct {
	Name  string `json:"name"`
	Image string `json:"image"`
	Env   []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"env"`
}

type Deployment struct {
	Metadata struct {
		Name            string            `json:"name"`
		Namespace       string            `json:"namespace"`
		UID             string            `json:"uid"`
		ResourceVersion string            `json:"resourceVersion"`
		Generation      int64             `json:"generation"`
		Annotations     map[string]string `json:"annotations"`
		OwnerReferences []struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
			Name       string `json:"name"`
			UID        string `json:"uid"`
			Controller bool   `json:"controller"`
		} `json:"ownerReferences"`
	} `json:"metadata"`
	Spec struct {
		Replicas *int `json:"replicas"`
		// Paused: the Deployment controller does not roll out its pod
		// template (spec.paused).
		Paused   bool `json:"paused,omitempty"`
		Selector struct {
			MatchLabels map[string]string `json:"matchLabels"`
		} `json:"selector"`
		Template struct {
			Spec struct {
				Containers []dashboardContainer `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
	Status struct {
		ObservedGeneration int64 `json:"observedGeneration"`
		UpdatedReplicas    int   `json:"updatedReplicas"`
		ReadyReplicas      int   `json:"readyReplicas"`
		Replicas           int   `json:"replicas"`
		Conditions         []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"conditions"`
	} `json:"status"`
}

// dashboardDevSession is saved as JSON in SessionAnnotation on the
// dashboard-operator Deployment in the same patch that opts it out of the
// Platform (opendatahub.io/managed: "false"), so the session survives updater
// restarts. Owner is the Deployment's controller owner as it was before the
// opt-out, which the Platform then removes; Revert asks that Platform to
// reconcile. A session without Owner was written by the pause of earlier
// versions of this tool (up to 5.0.0-alpha.3): Replicas is the count it
// scaled the operator down from, read only by Revert to scale it back up.
type dashboardDevSession struct {
	OperatorUID     string                `json:"operatorUID"`
	Owner           *dashboardDevOwner    `json:"owner,omitempty"`
	Replicas        int                   `json:"replicas,omitempty"`
	Mode            string                `json:"mode"`
	PR              int                   `json:"pr,omitempty"`
	Flavor          string                `json:"flavor,omitempty"`
	Bindings        []dashboardDevBinding `json:"bindings,omitempty"`
	TargetsRecorded bool                  `json:"targetsRecorded,omitempty"`
	StartedAt       string                `json:"startedAt,omitempty"`
	StartedBy       string                `json:"startedBy,omitempty"`
	UpdatedAt       string                `json:"updatedAt,omitempty"`
	UpdatedBy       string                `json:"updatedBy,omitempty"`
	ReleaseVersion  string                `json:"releaseVersion,omitempty"`
	// OperatorImage is the operator's own image when the session started
	// (the installed release); OperatorTarget the dev operator build it was
	// set to ("" while it keeps the installed one), from OperatorTag.
	OperatorImage  string                 `json:"operatorImage,omitempty"`
	OperatorTarget string                 `json:"operatorTarget,omitempty"`
	OperatorTag    string                 `json:"operatorTag,omitempty"`
	Baseline       []dashboardDevBaseline `json:"baseline,omitempty"`
}

// legacyPause reports whether the session was written by the pause of
// earlier versions of this tool (up to 5.0.0-alpha.3) (no recorded owner).
func (s *dashboardDevSession) legacyPause() bool { return s.Owner == nil }

type dashboardDevBinding struct {
	Deployment  string `json:"deployment"`
	UID         string `json:"uid"`
	Container   string `json:"container"`
	EnvVar      string `json:"envVar"`
	TargetImage string `json:"targetImage,omitempty"`
	Source      string `json:"source,omitempty"`
	Tag         string `json:"tag,omitempty"`
}

// dashboardDevBaseline is a container's release image: Image is what ran when
// the session started and DefaultImage is the operator's RELATED_IMAGE_*
// value at that time, the release value Dashboard Dev sets again for a
// component the selected build has none for. The Platform does not change
// the operator's env while it is opted out, so the value stays the release's.
type dashboardDevBaseline struct {
	Deployment   string `json:"deployment"`
	UID          string `json:"uid"`
	Container    string `json:"container"`
	EnvVar       string `json:"envVar"`
	Image        string `json:"image"`
	DefaultImage string `json:"defaultImage"`
}

// Ref is the operator Deployment's namespace/name.
func (d *Deployment) Ref() string { return d.Metadata.Namespace + "/" + d.Metadata.Name }

// Environment names define the available dashboard build components. Only the
// two upstream naming exceptions need a map; new MOD_ARCH modules are automatic.
func dashboardBuildRepo(env string) string {
	switch env {
	case "RELATED_IMAGE_ODH_DASHBOARD_IMAGE":
		return "opendatahub/odh-dashboard"
	case "RELATED_IMAGE_ODH_CORE_BFF_IMAGE":
		return "opendatahub/odh-core-bff"
	case "RELATED_IMAGE_ODH_MOD_ARCH_MODEL_REGISTRY_IMAGE":
		return "opendatahub/odh-mod-arch-modular-architecture"
	case "RELATED_IMAGE_ODH_MOD_ARCH_MAAS_IMAGE":
		return "opendatahub/mod-arch-maas"
	}
	if strings.HasPrefix(env, "RELATED_IMAGE_ODH_MOD_ARCH_") && strings.HasSuffix(env, "_IMAGE") {
		slug := strings.TrimSuffix(strings.TrimPrefix(env, "RELATED_IMAGE_ODH_MOD_ARCH_"), "_IMAGE")
		return "opendatahub/odh-mod-arch-" + strings.ToLower(strings.ReplaceAll(slug, "_", "-"))
	}
	return "" // Infrastructure dependencies and the operator image are not dashboard PR/main builds.
}

// ValidFlavor reports whether flavor is empty (the default) or known.
func ValidFlavor(flavor string) bool {
	return flavor == "" || flavor == FlavorRHOAI || flavor == FlavorODH
}

// BuildTags lists the tags to try, in order, for a build. The RHOAI
// flavor falls back per component to the OpenShift CI build when Konflux did
// not publish one; the state reports each container's resulting flavor.
func BuildTags(mode string, pr int, flavor string) []string {
	if mode == "main" {
		if flavor == FlavorODH {
			return []string{"main"}
		}
		return []string{"odh-stable", "main"}
	}
	if flavor == FlavorODH {
		return []string{fmt.Sprintf("pr-%d", pr)}
	}
	return []string{fmt.Sprintf("odh-pr-%d", pr), fmt.Sprintf("pr-%d", pr)}
}

// ParseBuild classifies an image of repo as a PR or main build and
// returns its flavor. A main build may run under its floating tag or the
// commit tag Deploy pins it to. Other images (release builds) return kind "".
func ParseBuild(repo, image string) (kind string, pr int, flavor string) {
	prefix := "quay.io/" + repo + ":"
	if !strings.HasPrefix(image, prefix) {
		return "", 0, ""
	}
	tag, _, _ := strings.Cut(strings.TrimPrefix(image, prefix), "@")
	switch {
	case tag == "odh-stable", registry.CommitSHAPattern.MatchString(tag):
		return "main", 0, FlavorRHOAI
	case tag == "main", dashboardODHCommitTagPattern.MatchString(tag):
		return "main", 0, FlavorODH
	case strings.HasPrefix(tag, "odh-pr-"):
		if n, err := strconv.Atoi(strings.TrimPrefix(tag, "odh-pr-")); err == nil && n > 0 {
			return "pr", n, FlavorRHOAI
		}
	case strings.HasPrefix(tag, "pr-"):
		if n, err := strconv.Atoi(strings.TrimPrefix(tag, "pr-")); err == nil && n > 0 {
			return "pr", n, FlavorODH
		}
	}
	return "", 0, ""
}

func dashboardOwner(d Deployment) string {
	for _, o := range d.Metadata.OwnerReferences {
		if o.Controller && o.Kind == "Dashboard" && strings.HasPrefix(o.APIVersion, "components.platform.opendatahub.io/") {
			return o.UID
		}
	}
	return ""
}

func listDashboardNamespaceDeployments(c *kube.Client, ns string) ([]Deployment, error) {
	var items []Deployment
	if err := c.ListInto(rhoai.NamespacedPath("apps/v1", "deployments", ns, ""), &items); err != nil {
		return nil, err
	}
	return items, nil
}

// DiscoverImages is discoverDashboardWorkloads with the operator's session
// (none when its annotation cannot be read).
func DiscoverImages(c *kube.Client, operator *Deployment) ([]types.DashboardDevImage, error) {
	session, _ := SessionOf(operator)
	images, _, err := discoverDashboardWorkloads(c, operator, session)
	return images, err
}

// discoverDashboardWorkloads returns the dashboard build containers and the
// Deployments that run them, keyed by name.
// session is the operator's resolved session, nil without one or when it
// is corrupt: discovery never parses it, so Revert can always finish.
func discoverDashboardWorkloads(c *kube.Client, operator *Deployment, session *dashboardDevSession) ([]types.DashboardDevImage, map[string]Deployment, error) {
	// The workloads run in the applications namespace, where the finder
	// found the operator.
	items, err := listDashboardNamespaceDeployments(c, operator.Metadata.Namespace)
	if err != nil {
		return nil, nil, err
	}
	return dashboardWorkloadsIn(items, operator, session)
}

// dashboardWorkloadsIn is discoverDashboardWorkloads on items, the
// Deployments of the operator's namespace.
func dashboardWorkloadsIn(items []Deployment, operator *Deployment, session *dashboardDevSession) ([]types.DashboardDevImage, map[string]Deployment, error) {
	owner := ""
	for _, d := range items {
		if d.Metadata.Name == DeploymentName {
			owner = dashboardOwner(d)
		}
	}
	if owner == "" {
		for _, d := range items {
			if d.Metadata.Name == DeploymentName {
				return nil, nil, fmt.Errorf("dashboard deployment has no Dashboard controller owner; refusing to change unverified workloads")
			}
		}
		return nil, nil, errNoDashboard
	}
	var images []types.DashboardDevImage
	workloads := map[string]Deployment{}
	for _, d := range items {
		if d.Metadata.UID == operator.Metadata.UID || dashboardOwner(d) != owner {
			continue
		}
		for _, ct := range d.Spec.Template.Spec.Containers {
			for _, manager := range operator.Spec.Template.Spec.Containers {
				for _, env := range manager.Env {
					repo := dashboardBuildRepo(env.Name)
					if repo == "" || env.Value == "" {
						continue
					}
					name := strings.TrimSuffix(strings.TrimPrefix(env.Name, "RELATED_IMAGE_ODH_MOD_ARCH_"), "_IMAGE")
					expectedName := strings.ToLower(strings.ReplaceAll(name, "_", "-")) + "-ui"
					if env.Name == "RELATED_IMAGE_ODH_DASHBOARD_IMAGE" {
						expectedName = ContainerName
					}
					if env.Name == "RELATED_IMAGE_ODH_CORE_BFF_IMAGE" {
						expectedName = "core-bff"
					}
					savedBinding := false
					if session != nil {
						for _, b := range session.Bindings {
							if b.Deployment == d.Metadata.Name && b.UID == d.Metadata.UID && b.Container == ct.Name && b.EnvVar == env.Name {
								savedBinding = true
							}
						}
					}
					if ct.Image != env.Value && ct.Name != expectedName && !savedBinding {
						continue
					}
					images = append(images, types.DashboardDevImage{Deployment: d.Metadata.Name, Container: ct.Name, EnvVar: env.Name, Repository: repo, CurrentImage: ct.Image, DefaultImage: releaseValue(session, env.Name, env.Value), Ready: DeploymentReady(d), WorkloadUID: d.Metadata.UID, OwnerUID: owner})
					workloads[d.Metadata.Name] = d
				}
			}
		}
	}
	sort.Slice(images, func(i, j int) bool {
		return images[i].Deployment+images[i].Container < images[j].Deployment+images[j].Container
	})
	if len(images) == 0 {
		return nil, nil, fmt.Errorf("no Dashboard-owned containers match the image environment variables of %s", operator.Metadata.Name)
	}
	return images, workloads, nil
}

// errNoDashboard: the applications namespace has no rhods-dashboard
// Deployment (the Dashboard was removed, or is not deployed yet).
var errNoDashboard = errors.New("the " + DeploymentName + " Deployment does not exist")

// releaseValue is the release value of the operator's env var name: the one
// the session recorded when it started, else live (the operator's current
// value, which is the release's when no session changed it).
func releaseValue(session *dashboardDevSession, name, live string) string {
	if session != nil {
		for _, b := range session.Baseline {
			if b.EnvVar == name && b.DefaultImage != "" {
				return b.DefaultImage
			}
		}
	}
	return live
}

func DeploymentReady(d Deployment) bool {
	replicas := 1
	if d.Spec.Replicas != nil {
		replicas = *d.Spec.Replicas
	}
	return replicas > 0 && d.Status.ObservedGeneration >= d.Metadata.Generation && d.Status.UpdatedReplicas == replicas && d.Status.ReadyReplicas == replicas && d.Status.Replicas == replicas
}

func SessionOf(operator *Deployment) (*dashboardDevSession, error) {
	raw := operator.Metadata.Annotations[SessionAnnotation]
	if raw == "" {
		return nil, nil
	}
	var s dashboardDevSession
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return nil, fmt.Errorf("invalid Dashboard Dev recovery annotation: %w", err)
	}
	if s.OperatorUID != operator.Metadata.UID || (s.Owner == nil && s.Replicas <= 0) || (s.Owner != nil && !s.Owner.isPlatform() && !s.Owner.isPlatformModule()) {
		return nil, errors.New("the Dashboard Dev recovery annotation does not match this operator")
	}
	return &s, nil
}

func dashboardOperatorReplicas(operator *Deployment) int {
	if operator.Spec.Replicas == nil {
		return 1 // Kubernetes defaults an unset Deployment replica count to 1.
	}
	return *operator.Spec.Replicas
}

// dashboardOperatorEnv returns the operator's dashboard build image variables.
func dashboardOperatorEnv(operator *Deployment) map[string]string {
	env := map[string]string{}
	for _, ct := range operator.Spec.Template.Spec.Containers {
		for _, e := range ct.Env {
			if dashboardBuildRepo(e.Name) != "" && e.Value != "" {
				env[e.Name] = e.Value
			}
		}
	}
	return env
}

// dashboardStaleReasons explains how the installed release differs from the
// one the session started on, both as the DataScienceCluster reports them
// (installedRelease): the opted-out operator keeps its own version
// annotation through an update.
func dashboardStaleReasons(session *dashboardDevSession, releaseNow string) []string {
	if session.ReleaseVersion != "" && releaseNow != "" && releaseNow != session.ReleaseVersion {
		return []string{fmt.Sprintf("RHOAI version changed from %s to %s", session.ReleaseVersion, releaseNow)}
	}
	return nil
}

// installedRelease is the RHOAI release the DataScienceCluster reports
// (status.release.version), the release the page shows: read from the
// product itself, not from what the opted-out operator was stamped with.
func installedRelease(c *kube.Client) (string, error) {
	read, err := rhoai.ReadFirstDSC(c)
	if err != nil {
		return "", err
	}
	status, _ := read.Object["status"].(map[string]any)
	release, _ := status["release"].(map[string]any)
	version, _ := release["version"].(string)
	if version == "" {
		return "", errors.New("the DataScienceCluster reports no status.release.version")
	}
	return version, nil
}

func dashboardLastAction(operator *Deployment) *types.DashboardDevAction {
	raw := operator.Metadata.Annotations[dashboardDevLastActionAnnotation]
	if raw == "" {
		return nil
	}
	var action types.DashboardDevAction
	if err := json.Unmarshal([]byte(raw), &action); err != nil || action.Action == "" {
		return nil
	}
	return &action
}

// OverrideSummary reports whether the dashboard module's operator is
// overridden (by Dashboard Dev or otherwise): opted out of the Platform,
// detached from it, or left at 0 replicas by an older Dashboard Dev; by whom
// and since when, what each container was set to run, and whether RHOAI was
// updated since. It reads the operator Deployment, after a (cached)
// discovery of which one it is, and while a session exists the
// DataScienceCluster's release. It returns nil when the cluster has no dashboard
// module (legacy flow, or RHOAI not installed) or the dashboard is removed,
// and an error when it cannot tell.
func OverrideSummary(c *kube.Client) (*types.DashboardOverride, error) {
	target, operator, err := LoadOperator(c, false)
	if err != nil || operator == nil {
		return nil, err
	}
	return dashboardOverrideFromOperator(operator, sessionReleaseNow(c, operator), target), nil
}

// sessionReleaseNow is installedRelease while the operator has a session,
// "" without one or when it cannot be read (a status read only shows less).
func sessionReleaseNow(c *kube.Client, operator *Deployment) string {
	session, err := SessionOf(operator)
	if err != nil || session == nil || session.Owner == nil || c == nil {
		return ""
	}
	v, err := installedRelease(c)
	if err != nil {
		slog.Warn("cannot read the installed release for the Dashboard Dev session", "error", err)
	}
	return v
}

// The override's warnings. pm names the PlatformModule that deploys the
// operator on RHOAI 3.7 and later ("" before, where the Platform does).

// optedOutOf is what the operator is opted out of.
func optedOutOf(pm string) string {
	if pm != "" {
		return "management by PlatformModule " + pm
	}
	return "Platform management"
}

// revertReturns says how Revert to default returns the operator.
func revertReturns(pm string) string {
	if pm != "" {
		return "Revert to default removes the opt-out and asks PlatformModule " + pm + " to reconcile once (an annotation it removes afterwards), so it takes the operator back."
	}
	return "Revert to default returns it to the Platform."
}

func dashboardStaleWarning(op, from, to, pm string) string {
	return "RHOAI was updated from " + from + " to " + to + " while " + op + " is opted out of " + optedOutOf(pm) + ": " + op + " and the dashboard keep the images and environment set before the update, so the dashboard does not run the new release. Revert to default to apply it."
}

func dashboardLegacyPauseWarning(op, pm string) string {
	return op + " is scaled to 0 replicas (the pause of earlier versions of this tool (up to 5.0.0-alpha.3), or a change outside the tool), so the dashboard does not follow RHOAI updates. Revert to default scales it back up. " + revertReturns(pm)
}

func dashboardExternalOptOutWarning(op, pm string) string {
	return op + " is opted out of " + optedOutOf(pm) + " outside Dashboard Dev (opendatahub.io/managed: \"false\", or no owner), so it does not follow RHOAI updates. " + revertReturns(pm)
}

// dashboardCRs is what the Dashboard CRs say: how many exist, whether one is
// being deleted, and why the ones that report Ready=False are not ready. A
// missing CRD means there are none.
type dashboardCRs struct {
	// Listed: the served Dashboard kind was listed (Count is then known).
	Listed   bool
	Count    int
	Deleting bool
	NotReady []string
}

func readDashboardCRs(c *kube.Client) (dashboardCRs, error) {
	var out dashboardCRs
	r, err := rhoai.ListServed(c, rhoai.ComponentAPIGroup, "/apis/components.platform.opendatahub.io/%s/dashboards", nil, []string{"v1alpha1"})
	if kube.IsK8sNotFound(err) || (err == nil && r.Version == "") {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string `json:"name"`
				DeletionTimestamp string `json:"deletionTimestamp"`
			} `json:"metadata"`
			Status struct {
				Conditions []struct {
					Type    string `json:"type"`
					Status  string `json:"status"`
					Reason  string `json:"reason"`
					Message string `json:"message"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(r.Body, &list); err != nil {
		return out, err
	}
	out.Listed, out.Count = true, len(list.Items)
	for _, item := range list.Items {
		if item.Metadata.DeletionTimestamp != "" {
			out.Deleting = true
		}
		for _, cond := range item.Status.Conditions {
			if cond.Type == "Ready" && cond.Status != "True" {
				why := kube.FirstNonEmpty(kube.TruncateText(cond.Message, 300), cond.Reason)
				out.NotReady = append(out.NotReady, fmt.Sprintf("Dashboard %s reports Ready=%s (%s)", item.Metadata.Name, cond.Status, kube.NonEmpty(why, "no reason given")))
			}
		}
	}
	return out, nil
}

// dashboardCRDeleting reports whether any Dashboard CR has a deletionTimestamp.
// Deploy refuses then: the deletion takes the operator Deployment with it.
func dashboardCRDeleting(c *kube.Client) (bool, error) {
	crs, err := readDashboardCRs(c)
	return crs.Deleting, err
}

// dashboardOverrideFromOperator describes the operator's override.
// releaseNow is the installed release (sessionReleaseNow), "" when unknown;
// target says whether the cluster deploys its module operators through
// PlatformModules (platformModuleCluster).
func dashboardOverrideFromOperator(operator *Deployment, releaseNow string, target Target) *types.DashboardOverride {
	o := &types.DashboardOverride{
		OperatorName:      operator.Metadata.Name,
		OperatorNamespace: operator.Metadata.Namespace,
		OperatorPaused:    dashboardOperatorReplicas(operator) == 0,
		OptedOut:          optedOut(operator),
		Detached:          controllerOwner(operator) == nil,
		ReleaseVersion:    kube.NonEmpty(releaseNow, operator.Metadata.Annotations[PlatformVersionAnnotation]),
		LastAction:        dashboardLastAction(operator),
	}
	session, err := SessionOf(operator)
	if err != nil {
		o.SessionError = err.Error()
	}
	if session != nil {
		o.SessionRecorded = true
		o.Mode = session.Mode
		o.PRNumber = session.PR
		o.Flavor = session.Flavor
		o.StartedAt = session.StartedAt
		o.StartedBy = session.StartedBy
		o.UpdatedAt = session.UpdatedAt
		o.UpdatedBy = session.UpdatedBy
		o.ReleaseVersionAtStart = session.ReleaseVersion
		o.StaleReasons = dashboardStaleReasons(session, releaseNow)
		o.Stale = len(o.StaleReasons) > 0
		o.OperatorBuild = OperatorBuildInstalled
		if session.Owner != nil && session.Owner.isPlatform() {
			o.Platform = session.Owner.Name
		}
		for _, b := range session.Bindings {
			o.Components = append(o.Components, types.DashboardOverrideComponent{Deployment: b.Deployment, Container: b.Container, Image: b.TargetImage, Source: b.Source, Tag: b.Tag})
		}
		if session.OperatorTarget != "" {
			o.OperatorBuild = OperatorBuildMatch
			o.OperatorImage = session.OperatorTarget
		}
	}
	o.Active = o.OperatorPaused || o.OptedOut || o.Detached || session != nil || err != nil
	if pm, _ := platformModuleCluster(target); pm {
		o.PlatformModule = platformModuleName(operator)
	}
	o.DeployBlockedReason = deployRefusal(operator, releaseNow, target)
	if o.Stale {
		o.Warnings = append(o.Warnings, dashboardStaleWarning(o.OperatorName, session.ReleaseVersion, releaseNow, o.PlatformModule))
	}
	if o.OperatorPaused {
		o.Warnings = append(o.Warnings, dashboardLegacyPauseWarning(o.OperatorName, o.PlatformModule))
	} else if (o.OptedOut || o.Detached) && session == nil {
		o.Warnings = append(o.Warnings, dashboardExternalOptOutWarning(o.OperatorName, o.PlatformModule))
	}
	return o
}

func PopulateStateWithOperator(c *kube.Client, state *types.DashboardState, target Target, operator *Deployment, err error) {
	state.DefaultFlavor = FlavorRHOAI
	state.AvailableFlavors = []string{FlavorRHOAI, FlavorODH}
	if err != nil {
		state.OperatorError = err.Error()
		return
	}
	if operator == nil {
		state.NoOperatorReason = target.Legacy
		state.IsDevMode = state.IsCustomPR
		state.AllDevImagesReady = state.PodReady && !state.RolloutPending
		state.DevImagesMatchTarget = true
		return
	}
	state.OperatorAvailable = true
	state.OperatorName = operator.Metadata.Name
	state.OperatorNamespace = operator.Metadata.Namespace
	state.OperatorPaused = dashboardOperatorReplicas(operator) == 0
	state.Managed = !state.OperatorPaused && !optedOut(operator) && controllerOwner(operator) != nil
	state.Override = dashboardOverrideFromOperator(operator, sessionReleaseNow(c, operator), target)
	session, err := SessionOf(operator)
	if err != nil {
		state.OperatorError = err.Error()
		return
	}
	if session != nil {
		state.IsDevMode = true
		state.DevMode = session.Mode
		state.PRNumber = session.PR
		state.Flavor = session.Flavor
	}
	images, workloads, err := discoverDashboardWorkloads(c, operator, session)
	if err != nil {
		state.OperatorError = err.Error()
		return
	}
	state.AllDevImagesReady = true
	state.DevImagesMatchTarget = true
	state.DefaultImagesRestored = true
	state.PRContainers = nil
	state.DeploymentMode = "Standalone"
	matchedBindings := map[string]bool{}
	for i := range images {
		image := &images[i]
		image.MatchesTarget = true
		if session != nil {
			for _, binding := range session.Bindings {
				if binding.Deployment == image.Deployment && binding.Container == image.Container {
					image.TargetImage = binding.TargetImage
					image.TargetSource = binding.Source
					image.TargetTag = binding.Tag
					if binding.TargetImage != "" {
						image.MatchesTarget = binding.UID == image.WorkloadUID && image.CurrentImage == binding.TargetImage
						matchedBindings[binding.Deployment+"/"+binding.Container] = true
					}
				}
			}
			for _, b := range session.Baseline {
				if b.Deployment == image.Deployment && b.Container == image.Container {
					image.BaselineImage = b.Image
				}
			}
			// Sessions created before target digests were saved still need to
			// distinguish a release host from successfully patched main modules.
			if !session.TargetsRecorded && session.Mode == "main" {
				image.TargetImage = "quay.io/" + image.Repository + ":main"
				image.MatchesTarget = image.CurrentImage == image.TargetImage || strings.HasPrefix(image.CurrentImage, image.TargetImage+"@")
			}
			if session.TargetsRecorded && session.Mode == "main" && image.TargetImage == "" {
				image.MatchesTarget = false
			}
		}
		if !image.MatchesTarget {
			state.DevImagesMatchTarget = false
		}
		if image.Deployment == DeploymentName && strings.HasPrefix(image.EnvVar, "RELATED_IMAGE_ODH_MOD_ARCH_") {
			state.DeploymentMode = "Sidecar"
		}
		if !image.Ready {
			state.AllDevImagesReady = false
		}
		if image.CurrentImage != image.DefaultImage {
			state.DefaultImagesRestored = false
		}
		// A build is named by its tag; the operator's env holds the build
		// while it is set, so equality with it does not mean the release.
		kind, n, flavor := ParseBuild(image.Repository, image.CurrentImage)
		switch {
		case kind != "":
			image.Running = kind
			image.RunningPR = n
			image.Flavor = flavor
		case image.CurrentImage == image.DefaultImage:
			image.Running = "release"
		default:
			image.Running = "other"
		}
		if kind == "main" {
			state.IsDevMode = true
			if state.DevMode == "" {
				state.DevMode = "main"
			}
		}
		if kind == "pr" {
			state.PRContainers = append(state.PRContainers, image.Container)
			if session == nil {
				state.PRNumber = n
				state.DevMode = "pr"
				state.IsDevMode = true
			}
		}
	}
	state.IsCustomPR = len(state.PRContainers) > 0
	if session != nil && session.TargetsRecorded {
		for _, binding := range session.Bindings {
			if binding.TargetImage != "" && !matchedBindings[binding.Deployment+"/"+binding.Container] {
				state.DevImagesMatchTarget = false
			}
		}
	}
	if state.DefaultImagesRestored && session == nil {
		state.IsDevMode = false
		state.DevMode = ""
	}
	addDashboardRolloutDiagnostics(c, operator.Metadata.Namespace, images, workloads)
	for _, image := range images {
		if image.RolloutStuck && !state.RolloutStuck {
			state.RolloutStuck = true
			state.StuckReason = image.Deployment + "/" + image.Container + ": " + image.RolloutMessage
			if image.WaitingReason != "" {
				state.StuckReason += " (" + image.WaitingReason + ")"
			}
		}
	}
	state.DevImages = images
}

type dashboardPod struct {
	Metadata struct {
		Name              string                `json:"name"`
		Labels            map[string]string     `json:"labels"`
		OwnerReferences   []components.OwnerRef `json:"ownerReferences"`
		CreationTimestamp string                `json:"creationTimestamp"`
		DeletionTimestamp string                `json:"deletionTimestamp"`
	} `json:"metadata"`
	Spec struct {
		Containers []struct {
			Name  string `json:"name"`
			Image string `json:"image"`
		} `json:"containers"`
	} `json:"spec"`
	Status struct {
		Conditions []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"conditions"`
		ContainerStatuses []struct {
			Name         string `json:"name"`
			Ready        bool   `json:"ready"`
			RestartCount int    `json:"restartCount"`
			State        struct {
				Waiting *struct {
					Reason  string `json:"reason"`
					Message string `json:"message"`
				} `json:"waiting"`
				Terminated *struct {
					Reason  string `json:"reason"`
					Message string `json:"message"`
				} `json:"terminated"`
			} `json:"state"`
			LastState struct {
				Terminated *struct {
					Reason string `json:"reason"`
				} `json:"terminated"`
			} `json:"lastState"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

// addDashboardRolloutDiagnostics reports why a workload is not ready. The
// stuck signal is the Deployment's own Progressing condition: once
// spec.progressDeadlineSeconds (default 600) passes without progress, the
// deployment controller sets Progressing=False with reason
// ProgressDeadlineExceeded (kubernetes.io/docs/concepts/workloads/controllers/deployment/#failed-deployment).
// It is server-side state, so it survives page reloads and updater restarts.
func addDashboardRolloutDiagnostics(c *kube.Client, ns string, images []types.DashboardDevImage, workloads map[string]Deployment) {
	needPods := false
	for i := range images {
		d := workloads[images[i].Deployment]
		for _, cond := range d.Status.Conditions {
			if cond.Type == "Progressing" && cond.Status == "False" && cond.Reason == "ProgressDeadlineExceeded" {
				images[i].RolloutStuck = true
				images[i].RolloutMessage = cond.Message
				if images[i].RolloutMessage == "" {
					images[i].RolloutMessage = cond.Reason
				}
			}
		}
		if !images[i].Ready {
			needPods = true
		}
	}
	if !needPods || c == nil {
		return
	}
	// One namespace-wide list, only while something is not ready.
	var items []dashboardPod
	if err := c.ListInto("/api/v1/namespaces/"+ns+"/pods", &items); err != nil {
		if kube.IsDecodeError(err) {
			slog.Warn("cannot parse dashboard pods for rollout diagnostics", "error", err)
			return
		}
		slog.Warn("cannot list dashboard pods for rollout diagnostics", "error", err)
		return
	}
	for i := range images {
		if images[i].Ready {
			continue
		}
		d := workloads[images[i].Deployment]
		if len(d.Spec.Selector.MatchLabels) == 0 {
			continue
		}
		var best *dashboardPod
		bestScore := -1
		for p := range items {
			pod := &items[p]
			if pod.Metadata.DeletionTimestamp != "" || !dashboardLabelsMatch(d.Spec.Selector.MatchLabels, pod.Metadata.Labels) {
				continue
			}
			if !components.OwnedByDeployment(c, ns, images[i].Deployment, d.Metadata.UID, pod.Metadata.Labels, components.ControllerOf(pod.Metadata.OwnerReferences)) {
				continue
			}
			score := 0
			for _, ct := range pod.Spec.Containers {
				if ct.Name == images[i].Container && ct.Image == images[i].CurrentImage {
					score += 2 // Pod of the newest template.
				}
			}
			for _, cs := range pod.Status.ContainerStatuses {
				if cs.Name == images[i].Container && !cs.Ready {
					score++
				}
			}
			if score > bestScore || (score == bestScore && best != nil && pod.Metadata.CreationTimestamp > best.Metadata.CreationTimestamp) {
				best, bestScore = pod, score
			}
		}
		if best == nil {
			continue
		}
		images[i].PodName = best.Metadata.Name
		for _, cs := range best.Status.ContainerStatuses {
			if cs.Name != images[i].Container {
				continue
			}
			images[i].Restarts = cs.RestartCount
			switch {
			case cs.State.Waiting != nil:
				images[i].WaitingReason = cs.State.Waiting.Reason
				images[i].WaitingMessage = cs.State.Waiting.Message
				if rhoai.IsImagePullReason(cs.State.Waiting.Reason) {
					// The kind, never the kubelet's message: a registry
					// error can carry a signed URL. The page shows the
					// reason and the image next to it.
					images[i].WaitingMessage = rhoai.PullDetail(cs.State.Waiting.Reason, cs.State.Waiting.Message)
					if cmd := rhoai.PodDescribeCommand(best.Metadata.Name, ns); cmd != "" {
						images[i].WaitingMessage += "; the full answer: " + cmd
					}
				}
				if cs.State.Waiting.Reason == "CrashLoopBackOff" && cs.LastState.Terminated != nil && cs.LastState.Terminated.Reason != "" {
					images[i].WaitingMessage = "last exit: " + cs.LastState.Terminated.Reason
				}
			case cs.State.Terminated != nil:
				images[i].WaitingReason = cs.State.Terminated.Reason
				images[i].WaitingMessage = cs.State.Terminated.Message
			}
		}
		if images[i].WaitingReason == "" {
			for _, cond := range best.Status.Conditions {
				if cond.Type == "PodScheduled" && cond.Status == "False" {
					images[i].WaitingReason = cond.Reason
					images[i].WaitingMessage = cond.Message
				}
			}
		}
	}
}

func dashboardLabelsMatch(selector, labels map[string]string) bool {
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// Resolve the current mutable tag to a digest so clicking Deploy again picks up
// a new build and retries cannot silently switch builds during rollout.
func ResolveBuild(ctx context.Context, repo, tag string) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "HEAD", "https://quay.io/v2/"+repo+"/manifests/"+tag, nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Accept", "application/vnd.oci.image.index.v1+json,application/vnd.oci.image.manifest.v1+json,application/vnd.docker.distribution.manifest.v2+json,application/vnd.docker.distribution.manifest.list.v2+json")
	resp, err := registry.HTTPClient().Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("quay.io returned HTTP %d for %s:%s", resp.StatusCode, repo, tag)
	}
	digest := resp.Header.Get("Docker-Content-Digest")
	if !dashboardDigestPattern.MatchString(digest) {
		return "", false, fmt.Errorf("quay.io returned an invalid image digest for %s:%s", repo, tag)
	}
	return "quay.io/" + repo + ":" + tag + "@" + digest, true, nil
}

// ResolveBuildTags returns the first published tag of tags.
func ResolveBuildTags(ctx context.Context, repo string, tags []string) (image, tag string, found bool, err error) {
	for _, tag := range tags {
		image, found, err := ResolveBuild(ctx, repo, tag)
		if err != nil || found {
			return image, tag, found, err
		}
	}
	return "", "", false, nil
}

// dashboardCommitTag is the immutable tag a main build of floating tag
// floatingTag and source commit commit is also published under, or "" when
// the tag is not a main tag.
func dashboardCommitTag(floatingTag, commit string) string {
	commit = strings.ToLower(commit)
	if !registry.CommitSHAPattern.MatchString(commit) {
		return ""
	}
	switch floatingTag {
	case "main":
		return "main-" + commit[:7]
	case "odh-stable":
		return commit
	}
	return ""
}

// pinDashboardMainBuild returns image (quay.io/<repo>:<floating tag>@<digest>,
// as ResolveBuild returns it) re-tagged with the build's commit tag
// when the registry publishes that tag for the same digest, so the Deployment
// names the commit it runs. The labels are read anonymously: the opendatahub
// repositories are public. Without a commit label, without the tag, or when
// the tag has moved to another digest, the floating tag is kept.
func pinDashboardMainBuild(ctx context.Context, repo, floatingTag, image string) string {
	_, digest, ok := registry.RepoAndDigest(image)
	if !ok {
		return image
	}
	labelsCtx, cancel := context.WithTimeout(ctx, registry.LabelFetchTimeout)
	labels, err := registry.ImageLabelsWithAuth(labelsCtx, "", image, false)
	cancel()
	if err != nil {
		slog.Debug("dashboard main build keeps its floating tag: labels unreadable", "image", kube.TruncateText(image, 80), "error", err)
		return image
	}
	commitTag := dashboardCommitTag(floatingTag, labels.GitCommit)
	if commitTag == "" {
		slog.Debug("dashboard main build keeps its floating tag: no commit label", "image", kube.TruncateText(image, 80), "commit", labels.GitCommit)
		return image
	}
	pinned, found, err := ResolveBuild(ctx, repo, commitTag)
	switch {
	case err != nil:
		slog.Debug("dashboard main build keeps its floating tag: commit tag lookup failed", "image", kube.TruncateText(image, 80), "tag", commitTag, "error", err)
		return image
	case !found:
		slog.Debug("dashboard main build keeps its floating tag: commit tag not published", "image", kube.TruncateText(image, 80), "tag", commitTag)
		return image
	}
	if _, pinnedDigest, _ := registry.RepoAndDigest(pinned); pinnedDigest != digest {
		slog.Debug("dashboard main build keeps its floating tag: commit tag has another digest", "image", kube.TruncateText(image, 80), "tag", commitTag, "tagDigest", pinnedDigest)
		return image
	}
	return pinned
}

func dashboardFlavorLabel(flavor string) string {
	if flavor == FlavorODH {
		return "ODH build"
	}
	return "RHOAI build"
}

// restoreWorkloadManagedAnnotations undoes what this tool's legacy PR flow
// (DeployPRImage, before the dashboard module) did to opendatahub.io/managed
// on a Dashboard-owned workload, which the dashboard operator then skips
// (odh-platform-utilities pkg/deploy: managed=false is a create-only
// opt-out): on every one that carries the flow's record
// (LegacyOriginalManagedAnnotation) it restores the value recorded before
// the flow set "false" (null removes it) and, unless keepRecord, drops the
// record. Revert keeps it until it has seen the release (then calls this
// again without keepRecord): the record is what tells a retry, and Active,
// that the workload is not back yet. A workload without the record keeps
// whatever opendatahub.io/managed it has: "false" is the platform's
// documented opt-out (ODH-ADR-Operator-0008) and nothing shows that this
// tool set it. It needs no session, so it also works after the session
// annotation was lost or the Dashboard removed. done says what it changed,
// kept names the Dashboard-owned workloads that stay opted out (a value the
// tool did not set), pending those that still carry a record (keepRecord
// only), failures the patches that failed.
func restoreWorkloadManagedAnnotations(c *kube.Client, ns string, operator *Deployment, keepRecord bool) (done, kept, pending, failures []string) {
	items, err := listDashboardNamespaceDeployments(c, ns)
	if err != nil {
		return nil, nil, nil, []string{"list dashboard workloads: " + err.Error()}
	}
	for _, d := range items {
		if d.Metadata.Name == operator.Metadata.Name {
			continue
		}
		if dashboardOwner(d) == "" {
			// The dashboard Deployment awaiting adoption, opted out on a
			// Dashboard Dev build, is kept too, so Revert checks it
			// (optedOutDevBuilds); records are only the owned workloads'.
			if d.Metadata.Name == DeploymentName && len(optedOutDevBuilds([]Deployment{d}, operator)) > 0 {
				kept = append(kept, d.Metadata.Name)
			}
			continue
		}
		if value, set := managedAfterRestore(d.Metadata.Annotations); set && value == "false" {
			kept = append(kept, d.Metadata.Name)
		}
		if _, saved := d.Metadata.Annotations[LegacyOriginalManagedAnnotation]; !saved {
			continue
		}
		what, err := restoreWorkloadManaged(c, ns, d, keepRecord)
		switch {
		case err != nil:
			failures = append(failures, d.Metadata.Name+": "+err.Error())
			continue
		case what != "":
			done = append(done, d.Metadata.Name+": "+what)
		}
		if keepRecord {
			pending = append(pending, d.Metadata.Name)
		}
	}
	return done, kept, pending, failures
}

// restoreWorkloadManaged applies the legacy record on d, bound to the
// resourceVersion it was decided on; after a conflict it reads the
// workloads again (the list the caller made) and decides once more, at
// most three times. keepRecord: only opendatahub.io/managed is restored,
// and nothing is written when it has the recorded value already or the
// record cannot be read. what is "" when nothing was written or the record
// is gone meanwhile.
func restoreWorkloadManaged(c *kube.Client, ns string, d Deployment, keepRecord bool) (what string, err error) {
	for attempt := 0; ; attempt++ {
		annotations, w := legacyManagedRestorePatch(d.Metadata.Annotations)
		record, readable := readLegacyManagedRecord(d.Metadata.Annotations)
		value, set := d.Metadata.Annotations[ManagedAnnotation]
		restored := readable && set == record.Present && (!set || value == record.Value)
		switch {
		case keepRecord && restored, keepRecord && !readable:
			return "", nil
		case keepRecord:
			delete(annotations, LegacyOriginalManagedAnnotation)
		case restored:
			w = "dropped the record " + LegacyOriginalManagedAnnotation + " of this tool's PR flow; opendatahub.io/managed has its original value"
		}
		patch := map[string]any{"metadata": map[string]any{"uid": d.Metadata.UID, "resourceVersion": d.Metadata.ResourceVersion, "annotations": annotations}}
		err = c.PatchJSON(rhoai.NamespacedPath("apps/v1", "deployments", ns, d.Metadata.Name), patch)
		switch {
		case err == nil:
			return w, nil
		case kube.IsK8sNotFound(err):
			return "", nil
		case !kube.IsK8sConflict(err) || attempt >= 2:
			return "", err
		}
		items, lerr := listDashboardNamespaceDeployments(c, ns)
		if lerr != nil {
			return "", lerr
		}
		found := false
		for _, current := range items {
			if current.Metadata.UID == d.Metadata.UID {
				d, found = current, true
			}
		}
		if _, saved := d.Metadata.Annotations[LegacyOriginalManagedAnnotation]; !found || !saved {
			return "", nil
		}
	}
}

// dropSeenLegacyRecords drops the legacy record of each pending workload
// that a done restoredCheck of this revert saw on the release images
// (released, by UID): bound to the UID and resourceVersion it was seen
// with, so a workload changed since keeps it, and only when
// opendatahub.io/managed already has the recorded value then (an
// unreadable record, which holds no value, goes too). It writes nothing
// else. left says, per workload, why its record stays.
func dropSeenLegacyRecords(c *kube.Client, ns string, pending []string, released map[string]Deployment) (done, left []string) {
	byName := map[string]Deployment{}
	for _, d := range released {
		byName[d.Metadata.Name] = d
	}
	stays := func(name, why string) {
		left = append(left, name+": "+why+", so its record "+LegacyOriginalManagedAnnotation+" stays; Revert to default again checks once more")
	}
	for _, name := range pending {
		d, ok := byName[name]
		if !ok {
			stays(name, "this revert did not see it on the release images the operator names (its containers do not match the operator's image variables, or the "+DeploymentName+" Deployment was missing)")
			continue
		}
		if _, saved := d.Metadata.Annotations[LegacyOriginalManagedAnnotation]; !saved {
			continue
		}
		record, readable := readLegacyManagedRecord(d.Metadata.Annotations)
		value, set := d.Metadata.Annotations[ManagedAnnotation]
		if readable && (set != record.Present || (set && value != record.Value)) {
			stays(name, "opendatahub.io/managed does not have the recorded value")
			continue
		}
		patch := map[string]any{"metadata": map[string]any{"uid": d.Metadata.UID, "resourceVersion": d.Metadata.ResourceVersion, "annotations": map[string]any{LegacyOriginalManagedAnnotation: nil}}}
		switch err := c.PatchJSON(rhoai.NamespacedPath("apps/v1", "deployments", ns, name), patch); {
		case err == nil:
			done = append(done, name+": dropped the record "+LegacyOriginalManagedAnnotation+" of this tool's PR flow, now that it runs the release")
		case kube.IsK8sConflict(err), kube.IsK8sNotFound(err):
			stays(name, "it changed after this revert saw it on the release")
		default:
			stays(name, "dropping its record failed ("+err.Error()+")")
		}
	}
	return done, left
}

// workloadsDecidedOn is what a deploy decides on per dashboard container:
// the workload, its image and its opt-out (opendatahub.io/managed and the
// legacy record), as a comparable text.
func workloadsDecidedOn(images []types.DashboardDevImage, workloads map[string]Deployment) map[string]string {
	out := map[string]string{}
	for _, image := range images {
		a := workloads[image.Deployment].Metadata.Annotations
		managed, set := a[ManagedAnnotation]
		record, saved := a[LegacyOriginalManagedAnnotation]
		out[image.Deployment+"/"+image.Container] = fmt.Sprintf("%s %s managed=%q/%v record=%q/%v", image.WorkloadUID, image.CurrentImage, managed, set, record, saved)
	}
	return out
}

// managedAfterRestore is the opendatahub.io/managed value a Deployment keeps
// once restoreWorkloadManagedAnnotations has applied the legacy flow's
// record (its current value without a readable record).
func managedAfterRestore(annotations map[string]string) (value string, set bool) {
	if record, readable := readLegacyManagedRecord(annotations); readable {
		return record.Value, record.Present
	}
	value, set = annotations[ManagedAnnotation]
	return value, set
}

// runsDevBuild: the container runs a Dashboard Dev build, by its image
// (a dev tag of the build repositories, ParseBuild) or the session's
// target for it (session may be nil).
func runsDevBuild(image types.DashboardDevImage, session *dashboardDevSession) bool {
	if kind, _, _ := ParseBuild(image.Repository, image.CurrentImage); kind != "" {
		return true
	}
	if session != nil {
		for _, b := range session.Bindings {
			if b.Deployment == image.Deployment && b.Container == image.Container && b.TargetImage == image.CurrentImage && b.TargetImage != releaseValue(session, b.EnvVar, "") {
				return true
			}
		}
	}
	return false
}

// optedOutDevBuilds are the containers of the Dashboard-owned workloads in
// items (the operator's namespace; not the operator), and of the dashboard
// Deployment (DeploymentName) even before a Dashboard owns it, that stay opted out
// once the legacy record is applied (managedAfterRestore) and run a
// Dashboard Dev build of one of the operator's build repositories
// (ParseBuild), whatever the containers are named: the operator never
// replaces them. It needs no match to the operator's env
// (dashboardWorkloadsIn), so a workload that cannot be matched neither
// hides one nor stops anything; Active and Revert's restoredCheck decide on
// it alike.
func optedOutDevBuilds(items []Deployment, operator *Deployment) []types.DashboardDevImage {
	var repos []string
	for _, manager := range operator.Spec.Template.Spec.Containers {
		for _, env := range manager.Env {
			if repo := dashboardBuildRepo(env.Name); repo != "" && !slices.Contains(repos, repo) {
				repos = append(repos, repo)
			}
		}
	}
	var out []types.DashboardDevImage
	for _, d := range items {
		owned := dashboardOwner(d) != ""
		if d.Metadata.UID == operator.Metadata.UID || (!owned && d.Metadata.Name != DeploymentName) {
			continue
		}
		// Revert applies a legacy record only on a Dashboard-owned
		// workload: an ownerless one keeps its live opt-out.
		value, set := d.Metadata.Annotations[ManagedAnnotation]
		if owned {
			value, set = managedAfterRestore(d.Metadata.Annotations)
		}
		if !set || value != "false" {
			continue
		}
		for _, ct := range d.Spec.Template.Spec.Containers {
			for _, repo := range repos {
				if kind, _, _ := ParseBuild(repo, ct.Image); kind != "" {
					out = append(out, types.DashboardDevImage{Deployment: d.Metadata.Name, Container: ct.Name, Repository: repo, CurrentImage: ct.Image})
					break
				}
			}
		}
	}
	return out
}

// devBuildOptOutText names a workload whose opt-out keeps it on a
// Dashboard Dev build, and says how to proceed. The build is named by its
// identity (ParseBuild) and repository, never by the image reference.
func devBuildOptOutText(ns string, image types.DashboardDevImage) string {
	return fmt.Sprintf("Deployment %s is opted out of management (%s: \"false\", which this tool did not set or has no usable record of) and container %s still runs the Dashboard Dev build %s, which the operator does not replace. Remove the opt-out (%s), then Revert to default again",
		image.Deployment, ManagedAnnotation, image.Container, devBuildWords(image), workloadOptOutCommand(ns, image.Deployment))
}

// devBuildWords names a container's Dashboard Dev build: "PR #5 (RHOAI
// build) of quay.io/<repository>", "main (ODH build) of ...", or, for a
// session's target that no tag names, "of the session of ...".
func devBuildWords(image types.DashboardDevImage) string {
	repo := "quay.io/" + image.Repository
	switch kind, pr, flavor := ParseBuild(image.Repository, image.CurrentImage); kind {
	case "pr":
		return fmt.Sprintf("PR #%d (%s) of %s", pr, dashboardFlavorLabel(flavor), repo)
	case "main":
		return fmt.Sprintf("main (%s) of %s", dashboardFlavorLabel(flavor), repo)
	}
	return "of the session of " + repo
}

// workloadOptOutCommand removes the opt-out from a dashboard workload.
func workloadOptOutCommand(ns, name string) string {
	return kube.ShellCommand("oc", "annotate", "deployment/"+name, "-n", ns, ManagedAnnotation+"-")
}
