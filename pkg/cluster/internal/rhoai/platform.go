package rhoai

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// K8s resource names and namespaces used throughout RHOAI operations.
const (
	CatalogName = "rhoai-catalog-dev"
	CatalogNS   = "openshift-marketplace"
	// Package is RHOAI's OLM package: the spec.name of its Subscription,
	// the prefix of its CSVs (rhods-operator.<version>), the name of its
	// PackageManifest and of its operator's Deployment.
	Package = "rhods-operator"
	// InstallSubName is the name a fresh install gives the Subscription,
	// and the only one the gitops profile reads and writes (its RBAC and
	// admission policy name it: deploy/rbac-gitops.yaml). A Subscription
	// that exists is found by its package (FindSubscription) and keeps its
	// name, whatever it is (Jenkins / ods-ci installs use another one).
	InstallSubName = "rhods-operator"
	// OperatorDeployment is the RHOAI operator's Deployment in SubNS, and
	// the value of its pods' "name" label: red-hat-data-services/rhods-operator
	// rhoai-3.6 config/rhoai/manager/manager.yaml (Deployment rhods-operator,
	// template label name: rhods-operator), which the bundle's CSV installs.
	OperatorDeployment = "rhods-operator"
	SubNS              = "redhat-ods-operator"
	IDMSSource         = "registry.redhat.io/rhoai"
)

// DSCState values reported by GetComponents.
const (
	DSCStatePresent = "present"
	DSCStateNoDSC   = "no-dsc" // CRD installed, no DataScienceCluster yet
	DSCStateNoCRD   = "no-crd" // operator not installed, or its CRDs not created yet
)

// The module CRs are in two API groups. RHOAI 3.6 serves most modules (and
// Kueue, which the RHOAI operator still reconciles in-tree) in
// components.platform.opendatahub.io, but the databaseservice module's CR in
// services.platform.opendatahub.io: rhods-operator rhoai-3.6
// pkg/cluster/gvk/gvk.go gives DatabaseService (and Monitoring) the group of
// api/services/v1alpha1/groupversion_info.go, and
// prefetched-charts/databaseservice/templates/rbac.authorization.k8s.io_v1_clusterrole.yaml
// grants its operator databaseservices and databaseservices/finalizers in
// that group. The Platform's module list (config.opendatahub.io Platform
// spec.modules, api/config/v1alpha1/platform_types.go) has one field per
// module whatever group its CR is in, so the kinds are discovered in both
// groups and no caller assumes one. The services group also serves kinds
// that are not modules (Auth, GatewayConfig), which the RHOAI operator
// reconciles itself; callers treat them like any kind whose operator they
// cannot identify (no ServiceAccount of the applications namespace may
// update them), which refuses (fail closed).
const (
	ComponentAPIGroup = "components.platform.opendatahub.io"
	ServicesAPIGroup  = "services.platform.opendatahub.io"
)

// SubscriptionFinder returns RHOAI's Subscriptions in SubNS, each as the
// API server answered it.
type SubscriptionFinder func(c *kube.Client) ([]json.RawMessage, error)

// Subscriptions returns RHOAI's Subscriptions as the client's profile may
// read them: by the name InstallSubName for a client of the gitops
// profile's entry points (kube.Client.InGitOpsProfile;
// SubscriptionByInstallName), by package otherwise (subscriptionsByPackage).
// It is subscriptionsByPackage's only caller, so the gitops profile's RBAC
// scan leaves that one out (pkg/cluster/rbac_gitops_test.go gitOpsReach,
// TestSubscriptionsByPackageHasOneCaller); the profile's entry points never
// list (TestGitOpsEntryPointsNeverListSubscriptions).
func Subscriptions(c *kube.Client) ([]json.RawMessage, error) {
	if c.GitOpsProfile() {
		return SubscriptionByInstallName(c)
	}
	return subscriptionsByPackage(c)
}

// subscriptionsByPackage lists the Subscriptions of SubNS and returns those
// of RHOAI's package, whatever their names. A Subscription's spec.name is
// the package it installs (operator-framework/api
// pkg/operators/v1alpha1/subscription_types.go, SubscriptionSpec: Package
// string `json:"name"`), required by the CRD
// (crds/operators.coreos.com_subscriptions.yaml), and OLM's resolver finds a
// Subscription's bundles by that package in its source
// (operator-lifecycle-manager pkg/controller/registry/resolver/resolver.go,
// getSubscriptionVariables: cache.PkgPredicate(sub.Spec.Package)). So
// spec.name alone tells RHOAI's Subscriptions; no other field is guessed
// from. The full profile's ServiceAccount may list Subscriptions but get
// only rhods-operator by name (deploy/template.yaml).
func subscriptionsByPackage(c *kube.Client) ([]json.RawMessage, error) {
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	found, err := c.GetIntoOptional(NamespacedPath("operators.coreos.com/v1alpha1", "subscriptions", SubNS, ""), &list)
	if err != nil || !found {
		return nil, err
	}
	var out []json.RawMessage
	for _, raw := range list.Items {
		var sub struct {
			Spec struct {
				Name string `json:"name"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(raw, &sub); err != nil {
			return nil, fmt.Errorf("parse the Subscription list: %w", err)
		}
		if sub.Spec.Name == Package {
			out = append(out, raw)
		}
	}
	return out, nil
}

// SubscriptionByInstallName reads Subscription InstallSubName: the gitops
// profile's ServiceAccount may get that one only, and list none. A
// Subscription of RHOAI's package under another name is not seen; the
// profile's Update refuses one through its InstallPlans
// (operator.ForeignSubscriptionRefusal).
func SubscriptionByInstallName(c *kube.Client) ([]json.RawMessage, error) {
	body, found, err := c.GetOptional(InstallSubscriptionPath())
	if err != nil || !found {
		return nil, err
	}
	return []json.RawMessage{body}, nil
}

// FindSubscription is RHOAI's Subscription as the client's profile finds it
// (Subscriptions): by its package outside the gitops profile.
func FindSubscription(c *kube.Client) (SubscriptionDetails, error) {
	return ReadSubscriptionWith(c, Subscriptions)
}

// ReadSubscriptionWith reads RHOAI's Subscription from what find returns:
// none is "Not Installed"; two or more are named in Info.Conflicting, and
// none of them is reported as the Subscription (Found false).
func ReadSubscriptionWith(c *kube.Client, find SubscriptionFinder) (SubscriptionDetails, error) {
	if find == nil {
		return SubscriptionDetails{}, fmt.Errorf("no way to find RHOAI's Subscription was given")
	}
	raws, err := find(c)
	if err != nil {
		if kube.IsDecodeError(err) {
			return SubscriptionDetails{}, fmt.Errorf("unmarshal: %w", err)
		}
		return SubscriptionDetails{}, fmt.Errorf("request failed: %w", err)
	}
	switch len(raws) {
	case 0:
		return SubscriptionDetails{Info: types.SubscriptionInfo{State: "Not Installed", Namespace: SubNS}}, nil
	case 1:
	default:
		names := make([]string, 0, len(raws))
		for _, raw := range raws {
			meta, err := kube.ParseObjectMeta(raw)
			if err != nil {
				return SubscriptionDetails{}, fmt.Errorf("unmarshal: %w", err)
			}
			names = append(names, meta.Name)
		}
		slices.Sort(names)
		return SubscriptionDetails{Info: types.SubscriptionInfo{State: "Unknown", Namespace: SubNS, Conflicting: names}}, nil
	}
	var sub struct {
		Metadata kube.ObjectMeta `json:"metadata"`
		Spec     struct {
			Source  string `json:"source"`
			Channel string `json:"channel"`
		} `json:"spec"`
		Status *struct {
			State          *string `json:"state"`
			InstalledCSV   string  `json:"installedCSV"`
			InstallPlanRef *struct {
				Name string `json:"name"`
			} `json:"installPlanRef"`
		} `json:"status"`
	}
	if err := json.Unmarshal(raws[0], &sub); err != nil {
		return SubscriptionDetails{}, fmt.Errorf("unmarshal: %w", err)
	}
	state := "Unknown"
	installed, plan := "", ""
	if sub.Status != nil {
		if sub.Status.State != nil {
			state = *sub.Status.State
		}
		installed = sub.Status.InstalledCSV
		if sub.Status.InstallPlanRef != nil {
			plan = sub.Status.InstallPlanRef.Name
		}
	}
	return SubscriptionDetails{
		Info: types.SubscriptionInfo{
			Namespace: SubNS,
			Name:      sub.Metadata.Name,
			Source:    sub.Spec.Source,
			Channel:   sub.Spec.Channel,
			State:     state,
		},
		InstalledCSV: installed,
		InstallPlan:  plan,
		Found:        true,
		Meta:         sub.Metadata,
	}, nil
}

// SubscriptionDetails is the RHOAI Subscription as read by status checks.
// info.ManagedBy is not set: gitOpsManagers sets it from meta.
type SubscriptionDetails struct {
	Info         types.SubscriptionInfo
	InstalledCSV string
	// InstallPlan is the InstallPlan the Subscription references
	// (status.installPlanRef), "" for none.
	InstallPlan string
	Found       bool
	Meta        kube.ObjectMeta
	// RecordedName is the name of RHOAI's Subscription as this tool
	// recorded it before an earlier operation, set only when none exists now
	// (operator subscriptionToChange): a crash between deleting and creating
	// it again left none.
	RecordedName string
}

// Problem is why an operation may not change RHOAI's Subscription: two or
// more Subscriptions in SubNS whose spec.name is RHOAI's package. The tool
// changes RHOAI's Subscription by deleting it and creating it again, and it
// cannot tell which of them is the one to keep. OLM itself installs at most
// one operator of a package in a namespace (operator-lifecycle-manager
// pkg/controller/registry/resolver/resolver.go addInvariants, "no two
// operators may provide the same GVK or Package in a namespace";
// variable_types.go NewSinglePackageInstanceVariable): whether both
// Subscriptions then resolve to one bundle or OLM reports ResolutionFailed
// depends on their catalogs and channels, so nothing here claims either.
// "" when there is one or none.
func (d SubscriptionDetails) Problem() string {
	if len(d.Info.Conflicting) < 2 {
		return ""
	}
	return fmt.Sprintf("Subscriptions %s in %s have spec.name %s, so the tool cannot tell which one is RHOAI's Subscription to change. "+
		"Nothing was changed. Keep the one you use and delete the others (oc delete subscription <name> -n %s; the running operator stays), then try again.",
		kube.JoinTitles(d.Info.Conflicting), SubNS, Package, SubNS)
}

// SeveralSubscriptionsError is SubscriptionDetails.Problem as an error.
type SeveralSubscriptionsError struct{ Message string }

func (e *SeveralSubscriptionsError) Error() string { return e.Message }

// Err is Problem as an error (*SeveralSubscriptionsError), nil when there is
// one Subscription of the package or none.
func (d SubscriptionDetails) Err() error {
	if p := d.Problem(); p != "" {
		return &SeveralSubscriptionsError{Message: p}
	}
	return nil
}

// dns1123Subdomain is the form of a Kubernetes object name (k8s.io/apimachinery
// pkg/util/validation IsDNS1123Subdomain: lower-case alphanumerics, '-' and
// '.', starting and ending alphanumeric, at most 253 characters), which a
// Subscription's metadata.name has.
var dns1123Subdomain = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

// ValidObjectName reports whether name can be a Kubernetes object's name.
func ValidObjectName(name string) bool {
	return len(name) <= 253 && dns1123Subdomain.MatchString(name)
}

// NameToChange is the name of the Subscription an operation deletes and
// creates again: the one found; else (none) the recorded one's
// (RecordedName); else InstallSubName, the name a fresh install gives it.
func (d SubscriptionDetails) NameToChange() string {
	switch {
	case d.Found && d.Info.Name != "":
		return d.Info.Name
	case !d.Found && d.RecordedName != "":
		return d.RecordedName
	}
	return InstallSubName
}

// csvSummary is the part of a ClusterServiceVersion the status checks read.
type csvSummary struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Version     string `json:"version"`
		DisplayName string `json:"displayName"`
	} `json:"spec"`
	Status struct {
		Phase *string `json:"phase"`
	} `json:"status"`
}

// GetCSV returns the RHOAI CSV: the installed CSV of RHOAI's Subscription
// (FindSubscription), which is the installation's identity while OLM keeps
// an older CSV next to a new one during an upgrade (list order is not).
// With no Subscription the CSV is found from the list (CSVForInstalledName);
// with two or more it is an error, since the tool cannot tell whose
// installed CSV counts.
func GetCSV(c *kube.Client) (types.CSVInfo, error) {
	sub, err := FindSubscription(c)
	if err != nil {
		return types.CSVInfo{}, err
	}
	if err := sub.Err(); err != nil {
		return types.CSVInfo{}, err
	}
	return CSVForInstalledName(c, sub.InstalledCSV)
}

// CSVForInstalledName returns the RHOAI CSV. When the Subscription names its
// installed CSV, that CSV is read by name (~225 KB instead of a ~475 KB list on
// a cluster with copied CSVs). The list is only read when there is no name or
// the named CSV is missing, so a stale Subscription reference is still
// detected below.
func CSVForInstalledName(c *kube.Client, installedName string) (types.CSVInfo, error) {
	if installedName != "" {
		body, _, err := c.Get(NamespacedPath("operators.coreos.com/v1alpha1", "clusterserviceversions", SubNS, installedName))
		if err == nil {
			var csv csvSummary
			if err := json.Unmarshal(body, &csv); err != nil {
				return types.CSVInfo{}, fmt.Errorf("unmarshal: %w", err)
			}
			// Lifecycle cleanup acts on this identity, so only trust an
			// object that really is the named CSV; otherwise use the list.
			if csv.Metadata.Name == installedName {
				return csv.info(), nil
			}
		} else if !kube.IsK8sNotFound(err) {
			return types.CSVInfo{}, fmt.Errorf("request failed: %w", err)
		}
	}
	// OLM labels the CSVs it copies into this namespace from operators
	// installed elsewhere with olm.copiedFrom; they are never the RHOAI CSV.
	path := NamespacedPath("operators.coreos.com/v1alpha1", "clusterserviceversions", SubNS, "") +
		"?labelSelector=" + url.QueryEscape("!olm.copiedFrom")
	var items []csvSummary
	if err := c.ListInto(path, &items); err != nil {
		if kube.IsDecodeError(err) {
			return types.CSVInfo{}, fmt.Errorf("unmarshal: %w", err)
		}
		return types.CSVInfo{}, fmt.Errorf("request failed: %w", err)
	}

	// Primary: match by displayName (most specific)
	// Fallback: match by name prefix "rhods-operator." (Package; resilient to branding changes)
	var fallback *types.CSVInfo
	for _, item := range items {
		info := item.info()
		name, displayName := item.Metadata.Name, item.Spec.DisplayName
		if installedName != "" {
			if name == installedName {
				return info, nil
			}
			if fallback == nil && (displayName == "Red Hat OpenShift AI" || strings.HasPrefix(name, Package+".")) {
				fallback = &info
			}
			continue
		}
		if displayName == "Red Hat OpenShift AI" {
			return info, nil
		}
		if fallback == nil && strings.HasPrefix(name, Package+".") {
			fallback = &info
		}
	}
	if fallback != nil {
		if installedName != "" {
			// A stale Subscription reference is not proof that the operator is
			// absent. Stop lifecycle cleanup rather than guessing which CSV to delete.
			return types.CSVInfo{}, fmt.Errorf("subscription references missing CSV %q, but RHOAI CSV %q still exists; wait for OLM reconciliation or resolve the stale Subscription reference before retrying", installedName, fallback.Name)
		}
		return *fallback, nil
	}
	return types.CSVInfo{Phase: "Not Found"}, nil
}

// GetCatalogSource reads the nightly CatalogSource. Who manages it
// (ManagedBy, ManagedByACM) is not set: gitOpsManagers sets it from the
// metadata readCatalogSource returns.
func GetCatalogSource(c *kube.Client) (types.CatalogSourceInfo, error) {
	cs, _, err := ReadCatalogSource(c)
	return cs, err
}

func ReadCatalogSource(c *kube.Client) (types.CatalogSourceInfo, *kube.ObjectMeta, error) {
	path := NamespacedPath("operators.coreos.com/v1alpha1", "catalogsources", CatalogNS, CatalogName)
	var result struct {
		Metadata kube.ObjectMeta `json:"metadata"`
		Spec     struct {
			Image string `json:"image"`
		} `json:"spec"`
		Status struct {
			ConnectionState struct {
				LastObservedState *string `json:"lastObservedState"`
			} `json:"connectionState"`
		} `json:"status"`
	}
	found, err := c.GetIntoOptional(path, &result)
	if err != nil {
		if kube.IsDecodeError(err) {
			return types.CatalogSourceInfo{Exists: false, Name: CatalogName}, nil, fmt.Errorf("unmarshal: %w", err)
		}
		return types.CatalogSourceInfo{Exists: false, Name: CatalogName}, nil, fmt.Errorf("request failed: %w", err)
	}
	if !found {
		// expected when the CatalogSource does not exist yet
		return types.CatalogSourceInfo{Exists: false, Name: CatalogName}, nil, nil
	}

	state := "Unknown"
	if s := result.Status.ConnectionState.LastObservedState; s != nil {
		state = *s
	}

	return types.CatalogSourceInfo{
		Exists: true,
		Name:   CatalogName,
		Image:  result.Spec.Image,
		State:  state,
	}, &result.Metadata, nil
}

// DSCRead is the first DataScienceCluster as read.
type DSCRead struct {
	Object map[string]any // nil without a DSC
	State  string         // DSCStatePresent, DSCStateNoDSC or DSCStateNoCRD
	// Version is the API version it was read at ("v3"); Skipped are the
	// newer served versions that failed with a conversion webhook error.
	Version string
	Skipped []versionFailure
}

// ReadFirstDSC returns the first DataScienceCluster, read at the newest
// served version that works (servedVersions; v2 then v1 when discovery is
// unavailable), and the DSC state.
func ReadFirstDSC(c *kube.Client) (DSCRead, error) {
	r, err := ListServed(c, DSCGroup, DSCListFmt, nil, DSCFallbackVersions)
	if err != nil {
		return DSCRead{}, fmt.Errorf("fetching DSC list: %w", err)
	}
	if r.Version == "" {
		return DSCRead{State: DSCStateNoCRD}, nil
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(r.Body, &list); err != nil {
		return DSCRead{}, fmt.Errorf("parsing DSC list: %w", err)
	}
	out := DSCRead{State: DSCStateNoDSC, Version: r.Version, Skipped: r.Skipped}
	if len(list.Items) > 0 {
		out.Object, out.State = list.Items[0], DSCStatePresent
	}
	return out, nil
}

// DataScienceClusterPath returns the API path of the cluster's
// DataScienceCluster (the same one the Components page shows), at the
// version it is read at there (readFirstDSC).
func DataScienceClusterPath(c *kube.Client) (string, error) {
	read, err := ReadFirstDSC(c)
	if err != nil {
		return "", err
	}
	if read.State == DSCStateNoCRD {
		return "", fmt.Errorf("the DataScienceCluster API is not installed")
	}
	meta, _ := read.Object["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	if name == "" {
		return "", fmt.Errorf("no DataScienceCluster exists")
	}
	return fmt.Sprintf(DSCListFmt, read.Version) + "/" + name, nil
}

// PlatformModuleResource is the PlatformModule kind's resource in
// PlatformGroup. From RHOAI 3.7 (opendatahub-operator PR 4362) the cluster
// deploys each module's operator through one cluster-scoped PlatformModule
// named after the module (live, 3.7.0-ea.1: oc api-resources lists
// platformmodules, kind PlatformModule, at v1alpha2 next to platforms).
const PlatformModuleResource = "platformmodules"

// PlatformModulesServed reports, from API discovery (readable by every
// authenticated user through system:discovery), whether a served version
// of PlatformGroup serves PlatformModuleResource, so the cluster deploys
// its module operators through PlatformModules. This holds whatever owns
// one operator now: an operator that is opted out, unowned, or still owned
// by the Platform during an upgrade does not change it. A group that is
// not served gives false with no error. Any other read error is returned,
// and so is a document that is found but does not read as one (a group
// that lists no version, a version list without resources): the answer is
// unknown then, not "no".
func PlatformModulesServed(c *kube.Client) (bool, error) {
	version, err := PlatformModuleVersion(c)
	return version != "", err
}

// PlatformModuleVersion is the first served version of PlatformGroup (in
// the group document's order, the preferred one first) that serves
// PlatformModuleResource, "" when none does; errors as
// PlatformModulesServed.
func PlatformModuleVersion(c *kube.Client) (string, error) {
	body, found, err := c.GetOptional("/apis/" + PlatformGroup)
	if err != nil {
		return "", fmt.Errorf("discover %s: %w", PlatformGroup, err)
	}
	if !found {
		return "", nil
	}
	versions := ParseGroupVersions(body)
	if len(versions) == 0 {
		return "", fmt.Errorf("discover %s: the API group document lists no version", PlatformGroup)
	}
	for _, version := range versions {
		body, found, err := c.GetOptional("/apis/" + PlatformGroup + "/" + version)
		if err != nil {
			return "", fmt.Errorf("discover %s/%s resources: %w", PlatformGroup, version, err)
		}
		if !found {
			continue
		}
		var list struct {
			Resources *[]struct {
				Name string `json:"name"`
			} `json:"resources"`
		}
		if err := json.Unmarshal(body, &list); err != nil {
			return "", fmt.Errorf("parse %s/%s resources: %w", PlatformGroup, version, err)
		}
		if list.Resources == nil {
			return "", fmt.Errorf("discover %s/%s: the document has no resources", PlatformGroup, version)
		}
		for _, r := range *list.Resources {
			if r.Name == PlatformModuleResource {
				return version, nil
			}
		}
	}
	return "", nil
}

// ComponentKind is one kind served by a module API group.
type ComponentKind struct {
	Group    string // e.g. "components.platform.opendatahub.io"
	Version  string // the group's preferred version
	Resource string // plural, e.g. "kserves"
	Kind     string // e.g. "Kserve"
	Verbs    []string
	// Namespaced: the kind is namespaced (module kinds are cluster-scoped).
	Namespaced bool
}

// ComponentAPI is the served module API groups and their kinds, discovered
// so the list follows whatever operator version installed the CRDs (3.6
// added aihubs, aipipelines and mcplifecycleoperators, and databaseservices
// in the services group). Groups maps each served group to its preferred
// version; a group that is not served (fresh cluster, RHOAI 2.x) is absent.
type ComponentAPI struct {
	Groups map[string]string
	Kinds  []ComponentKind
}

// ComponentListPath is the cluster-wide collection of one module resource.
func ComponentListPath(group, version, resource string) string {
	return "/apis/" + group + "/" + version + "/" + resource
}

// ModuleAPIGroups are the groups whose kinds are module CRs (above).
var ModuleAPIGroups = []string{ComponentAPIGroup, ServicesAPIGroup}

// DiscoverComponentAPI reads the API discovery documents of the module
// groups (readable by every authenticated user through system:discovery). A
// group that is not served is left out, with no error; any other read error
// is returned.
func DiscoverComponentAPI(c *kube.Client) (ComponentAPI, error) {
	api := ComponentAPI{Groups: map[string]string{}}
	for _, group := range ModuleAPIGroups {
		body, found, err := c.GetOptional("/apis/" + group)
		if err != nil {
			return ComponentAPI{}, fmt.Errorf("discover %s: %w", group, err)
		}
		if !found {
			continue
		}
		var doc struct {
			PreferredVersion struct {
				GroupVersion string `json:"groupVersion"`
				Version      string `json:"version"`
			} `json:"preferredVersion"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return ComponentAPI{}, fmt.Errorf("parse %s discovery: %w", group, err)
		}
		version := doc.PreferredVersion.Version
		if version == "" {
			_, version, _ = strings.Cut(doc.PreferredVersion.GroupVersion, "/")
		}
		if version == "" {
			return ComponentAPI{}, fmt.Errorf("%s discovery lists no preferred version", group)
		}
		body, _, err = c.Get("/apis/" + group + "/" + version)
		if err != nil {
			return ComponentAPI{}, fmt.Errorf("discover %s/%s resources: %w", group, version, err)
		}
		var list struct {
			Resources []struct {
				Name       string   `json:"name"`
				Kind       string   `json:"kind"`
				Verbs      []string `json:"verbs"`
				Namespaced bool     `json:"namespaced"`
			} `json:"resources"`
		}
		if err := json.Unmarshal(body, &list); err != nil {
			return ComponentAPI{}, fmt.Errorf("parse %s/%s resources: %w", group, version, err)
		}
		api.Groups[group] = version
		for _, r := range list.Resources {
			if strings.Contains(r.Name, "/") {
				continue // subresource such as kserves/status
			}
			api.Kinds = append(api.Kinds, ComponentKind{Group: group, Version: version, Resource: r.Name, Kind: r.Kind, Verbs: r.Verbs, Namespaced: r.Namespaced})
		}
	}
	return api, nil
}

// ListPath is the cluster-wide collection of the kind.
func (k ComponentKind) ListPath() string { return ComponentListPath(k.Group, k.Version, k.Resource) }

// CRD is the name of the kind's CustomResourceDefinition.
func (k ComponentKind) CRD() string { return k.Resource + "." + k.Group }

// Module is the module name of the kind: its lower-case kind, as used by
// platform.opendatahub.io/part-of and by the tool's module names.
func (k ComponentKind) Module() string { return strings.ToLower(k.Kind) }

// Served reports whether any module API group is served.
func (a ComponentAPI) Served() bool { return len(a.Groups) > 0 }

// KindForModule maps a module name (the lower-case kind, e.g. kserve, aihub,
// databaseservice, as used by platform.opendatahub.io/part-of) to its kind.
// A name that matches a kind in both groups is ambiguous and matches none:
// callers then refuse as for an unknown kind.
func (a ComponentAPI) KindForModule(module string) (ComponentKind, bool) {
	var found []ComponentKind
	for _, k := range a.Kinds {
		if k.Kind != "" && k.Module() == module {
			found = append(found, k)
		}
	}
	if len(found) != 1 {
		return ComponentKind{}, false
	}
	return found[0], true
}

// KindOf returns the served kind named kind in group.
func (a ComponentAPI) KindOf(group, kind string) (ComponentKind, bool) {
	for _, k := range a.Kinds {
		if k.Group == group && k.Kind == kind {
			return k, true
		}
	}
	return ComponentKind{}, false
}

// VersionFallback reports a DSC read at an older version than the
// preferred one, or nil.
func (r DSCRead) VersionFallback() *types.DSCVersionFallback {
	if len(r.Skipped) == 0 || r.Version == "" {
		return nil
	}
	return &types.DSCVersionFallback{Version: r.Skipped[0].Version, Used: r.Version, Message: r.Skipped[0].Message}
}

func (s csvSummary) info() types.CSVInfo {
	phase := "Unknown"
	if s.Status.Phase != nil {
		phase = *s.Status.Phase
	}
	return types.CSVInfo{Name: s.Metadata.Name, Version: s.Spec.Version, Phase: phase}
}

// InstallSubscriptionPath is the path of Subscription InstallSubName.
func InstallSubscriptionPath() string {
	return NamespacedPath("operators.coreos.com/v1alpha1", "subscriptions", SubNS, InstallSubName)
}

// RouteHost returns a route's host, or "" when it cannot be read.
func RouteHost(c *kube.Client, namespace, name string) string {
	var route struct {
		Spec struct {
			Host string `json:"host"`
		} `json:"spec"`
	}
	if c.GetInto(NamespacedPath("route.openshift.io/v1", "routes", namespace, name), &route) != nil {
		return ""
	}
	return route.Spec.Host
}

// InstallPlanOwners are the names of the Subscriptions that own an
// InstallPlan of RHOAI's package in SubNS (one that installs a CSV named
// Package.<version>), sorted. OLM resolves a namespace with all of its
// Subscriptions, whatever their packages (operator-lifecycle-manager
// a762df3a pkg/controller/operators/catalog/operator.go
// syncResolvingNamespace, o.listSubscriptions(namespace), line 1252), and
// makes each InstallPlan it creates owned by every one of them
// (createInstallPlan, ownerutil.AddNonBlockingOwner(ip, sub), lines
// 1825-1826). So an owner is a Subscription of the namespace, not
// necessarily one of RHOAI's package: callers that can read Subscriptions
// check that, the gitops profile cannot. OLM keeps only the newest
// InstallPlans of a namespace (maxInstallPlanCount, 5, line 100).
func InstallPlanOwners(c *kube.Client) ([]string, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				OwnerReferences []struct {
					Kind string `json:"kind"`
					Name string `json:"name"`
				} `json:"ownerReferences"`
			} `json:"metadata"`
			Spec struct {
				CSVNames []string `json:"clusterServiceVersionNames"`
			} `json:"spec"`
		} `json:"items"`
	}
	exists, err := c.GetIntoOptional(NamespacedPath("operators.coreos.com/v1alpha1", "installplans", SubNS, ""), &list)
	if err != nil || !exists {
		return nil, err
	}
	var found []string
	for _, ip := range list.Items {
		forRHOAI := false
		for _, csv := range ip.Spec.CSVNames {
			forRHOAI = forRHOAI || strings.HasPrefix(csv, Package+".")
		}
		if !forRHOAI {
			continue
		}
		for _, o := range ip.Metadata.OwnerReferences {
			if o.Kind == "Subscription" && !slices.Contains(found, o.Name) {
				found = append(found, o.Name)
			}
		}
	}
	slices.Sort(found)
	return found, nil
}
