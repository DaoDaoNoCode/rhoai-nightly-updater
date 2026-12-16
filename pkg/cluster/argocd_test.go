package cluster

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/argo"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/operator"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

func argoClient(t *testing.T, f *fakeArgoCD) *Client {
	t.Helper()
	srv := newFakePlainServer(f.handler())
	t.Cleanup(srv.Close)
	return newTestClient(testClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client(), Ctx: context.Background()})
}

// subTracked is the Subscription's annotations with a tracking id naming app.
func subTracked(app string) map[string]string {
	return map[string]string{argo.TrackingAnnotation: app + ":operators.coreos.com/Subscription:" + rhoai.SubNS + "/" + rhoai.InstallSubName}
}

// subLabelled is the Subscription's labels under label tracking (OpenShift
// GitOps up to 1.18): the instance label naming app, no annotation.
func subLabelled(app string) map[string]string {
	return map[string]string{argo.InstanceLabel: app}
}

// Each answer of Argo CD (or its absence) and the verdict on the
// Subscription with a tracking annotation.
func TestArgoTrackingVerdicts(t *testing.T) {
	compared := func(ns string, objs ...argo.Object) map[string]any {
		return argoApplicationListing(ns, objs...)
	}
	notCompared := func(edit func(status map[string]any)) map[string]any {
		app := compared("openshift-gitops")
		edit(app["status"].(map[string]any))
		return app
	}
	for name, tc := range map[string]struct {
		argo        *fakeArgoCD
		state       string
		staleReason string
		reason      string // in the unconfirmed reason
		namespace   string
		sync        string
	}{
		"managed": {
			argo:  argoManagingAll(argo.SubscriptionObject(rhoai.InstallSubName)),
			state: types.ArgoCDManaged, namespace: "openshift-gitops", sync: "Synced",
		},
		"managed by a second instance's application of the same name": {
			argo: &fakeArgoCD{served: true, apps: []map[string]any{
				compared("openshift-gitops", argo.CatalogObject),
				compared("team-gitops", argo.SubscriptionObject(rhoai.InstallSubName)),
			}},
			state: types.ArgoCDManaged, namespace: "team-gitops", sync: "Synced",
		},
		"argo cd not installed": {
			argo:  &fakeArgoCD{},
			state: types.ArgoCDStale, staleReason: types.ArgoCDNotInstalled,
		},
		"only another argoproj.io API (Argo Rollouts)": {
			argo:  &fakeArgoCD{rolloutsOnly: true},
			state: types.ArgoCDStale, staleReason: types.ArgoCDNotInstalled,
		},
		"argo cd not installed, an ACM hub manages the cluster": {
			argo:  &fakeArgoCD{acm: true},
			state: types.ArgoCDUnconfirmed, reason: "ACM hub",
		},
		"argo cd not installed, argocd cluster add registered the cluster": {
			argo:  &fakeArgoCD{argocdManager: true},
			state: types.ArgoCDUnconfirmed, reason: "ClusterRoleBinding argocd-manager-role-binding",
		},
		"argo cd not installed, argocd cluster add --namespace registered the operator's namespace": {
			argo:  &fakeArgoCD{managerRoleBindings: []string{rhoai.SubNS}},
			state: types.ArgoCDUnconfirmed, reason: "RoleBinding argocd-manager-role-binding in namespace " + rhoai.SubNS,
		},
		"argo cd not installed, argocd cluster add --namespace registered the catalog's namespace": {
			argo:  &fakeArgoCD{managerRoleBindings: []string{rhoai.CatalogNS}},
			state: types.ArgoCDUnconfirmed, reason: "RoleBinding argocd-manager-role-binding in namespace " + rhoai.CatalogNS,
		},
		"argo cd not installed, argocd cluster add --namespace registered another namespace": {
			argo:  &fakeArgoCD{managerRoleBindings: []string{"team-x"}},
			state: types.ArgoCDStale, staleReason: types.ArgoCDNotInstalled,
		},
		"argo cd not installed, ACM discovery fails": {
			argo:  &fakeArgoCD{fail: map[string]int{argo.ACMWorkAPI: http.StatusServiceUnavailable}},
			state: types.ArgoCDUnconfirmed, reason: "whether an ACM hub manages this cluster could not be read",
		},
		"argo cd not installed, the binding list is forbidden": {
			argo:  &fakeArgoCD{fail: map[string]int{"/apis/rbac.authorization.k8s.io/v1/clusterrolebindings": http.StatusForbidden}},
			state: types.ArgoCDUnconfirmed, reason: "403",
		},
		"argo cd not installed, the RoleBinding read is forbidden": {
			argo:  &fakeArgoCD{fail: map[string]int{managerRoleBindingPath(rhoai.SubNS): http.StatusForbidden}},
			state: types.ArgoCDUnconfirmed, reason: "manages namespace " + rhoai.SubNS + " could not be read",
		},
		"application gone": {
			argo:  &fakeArgoCD{served: true},
			state: types.ArgoCDStale, staleReason: types.ArgoCDApplicationGone,
		},
		"application gone, an ACM hub manages the cluster": {
			argo:  &fakeArgoCD{served: true, acm: true},
			state: types.ArgoCDUnconfirmed, reason: `no application "` + testArgoApp + `" is on this cluster, but an ACM hub`,
		},
		"application does not list it": {
			argo:  &fakeArgoCD{served: true, apps: []map[string]any{compared("openshift-gitops", argo.CatalogObject)}},
			state: types.ArgoCDStale, staleReason: types.ArgoCDNotAmongResources, namespace: "openshift-gitops",
		},
		"application does not list it, an ACM hub manages the cluster": {
			argo:  &fakeArgoCD{served: true, acm: true, apps: []map[string]any{compared("openshift-gitops", argo.CatalogObject)}},
			state: types.ArgoCDUnconfirmed, reason: "application openshift-gitops/" + testArgoApp + " does not list it, but an ACM hub", namespace: "openshift-gitops",
		},
		"application does not list it, argocd cluster add registered the cluster": {
			argo:  &fakeArgoCD{served: true, argocdManager: true, apps: []map[string]any{compared("openshift-gitops", argo.CatalogObject)}},
			state: types.ArgoCDUnconfirmed, reason: "ClusterRoleBinding argocd-manager-role-binding", namespace: "openshift-gitops",
		},
		"application lists it in another namespace": {
			argo: &fakeArgoCD{served: true, apps: []map[string]any{compared("openshift-gitops",
				argo.Object{Group: "operators.coreos.com", Kind: "Subscription", Namespace: "other", Name: rhoai.InstallSubName})}},
			state: types.ArgoCDStale, staleReason: types.ArgoCDNotAmongResources, namespace: "openshift-gitops",
		},
		"application lists another group's object of that kind and name": {
			argo: &fakeArgoCD{served: true, apps: []map[string]any{compared("openshift-gitops",
				argo.Object{Group: "example.com", Kind: "Subscription", Namespace: rhoai.SubNS, Name: rhoai.InstallSubName})}},
			state: types.ArgoCDStale, staleReason: types.ArgoCDNotAmongResources, namespace: "openshift-gitops",
		},
		"application not compared yet": {
			argo: &fakeArgoCD{served: true, apps: []map[string]any{notCompared(func(s map[string]any) {
				delete(s, "reconciledAt")
				s["sync"] = map[string]any{}
			})}},
			state: types.ArgoCDUnconfirmed, reason: "has not compared application openshift-gitops/" + testArgoApp + " with Git yet", namespace: "openshift-gitops",
		},
		"application sync status Unknown": {
			argo: &fakeArgoCD{served: true, apps: []map[string]any{notCompared(func(s map[string]any) {
				s["sync"] = map[string]any{"status": "Unknown"}
			})}},
			state: types.ArgoCDUnconfirmed, reason: "has not compared", namespace: "openshift-gitops",
		},
		"application comparison failed": {
			argo: &fakeArgoCD{served: true, apps: []map[string]any{notCompared(func(s map[string]any) {
				s["conditions"] = []any{map[string]any{"type": "ComparisonError", "message": "rpc error: repository not accessible"}}
			})}},
			state: types.ArgoCDUnconfirmed, reason: "reports ComparisonError: rpc error: repository not accessible", namespace: "openshift-gitops",
		},
		"discovery fails": {
			argo:  &fakeArgoCD{fail: map[string]int{argoDiscoveryPath: http.StatusInternalServerError}},
			state: types.ArgoCDUnconfirmed, reason: "list of Argo CD APIs failed",
		},
		"applications forbidden": {
			argo:  &fakeArgoCD{served: true, fail: map[string]int{argoDiscoveryPath + "/applications": http.StatusForbidden}},
			state: types.ArgoCDUnconfirmed, reason: "listing Argo CD applications failed: k8s API error 403",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := argo.NewCheck(argoClient(t, tc.argo)).Object(subTracked(testArgoApp), nil, argo.SubscriptionObject(rhoai.InstallSubName))
			if got.App != testArgoApp || got.State != tc.state || got.StaleReason != tc.staleReason || got.Namespace != tc.namespace || got.Sync != tc.sync {
				t.Fatalf("verdict = %+v", got)
			}
			if !strings.Contains(got.Reason, tc.reason) || (tc.reason == "") != (got.Reason == "") {
				t.Fatalf("reason = %q, want it to contain %q", got.Reason, tc.reason)
			}
			// Every refusal reads managedBy: only a left-over annotation
			// lets the tool change the object.
			if want := testArgoApp; tc.state == types.ArgoCDStale {
				if got.ManagedBy() != "" {
					t.Fatalf("stale tracking still managed by %q", got.ManagedBy())
				}
			} else if got.ManagedBy() != want {
				t.Fatalf("managedBy = %q, want %q", got.ManagedBy(), want)
			}
			if note := got.UnconfirmedNote(); (tc.state == types.ArgoCDUnconfirmed) != (note != "") || !strings.Contains(note, tc.reason) {
				t.Fatalf("note = %q", note)
			}
			info := got.Info()
			if info == nil || info.Application != testArgoApp || info.State != tc.state || info.StaleReason != tc.staleReason || info.Reason != got.Reason {
				t.Fatalf("info = %+v", info)
			}
		})
	}
}

// Label tracking, OpenShift GitOps' default up to 1.18: the object carries
// only the instance label. Argo CD's status.resources decides; the label
// only names the application.
func TestArgoTrackingLabelTracking(t *testing.T) {
	for name, tc := range map[string]struct {
		argo      *fakeArgoCD
		state     string
		app       string // managedBy; "" when not managed
		reason    string
		namespace string
		reported  bool // info() is set
	}{
		"listed in an Application's status.resources, no annotation: managed": {
			argo:  argoManagingAll(argo.SubscriptionObject(rhoai.InstallSubName)),
			state: types.ArgoCDManaged, app: testArgoApp, namespace: "openshift-gitops", reported: true,
		},
		"Application in another namespace, label <namespace>_<name>": {
			argo:  &fakeArgoCD{served: true, apps: []map[string]any{argoApplicationListing("team-a", argo.SubscriptionObject(rhoai.InstallSubName))}},
			state: types.ArgoCDManaged, app: testArgoApp, namespace: "team-a", reported: true,
		},
		"the named Application does not list it: left over": {
			argo:  &fakeArgoCD{served: true, apps: []map[string]any{argoApplicationListing("openshift-gitops", argo.CatalogObject)}},
			state: types.ArgoCDStale, namespace: "openshift-gitops", reported: true,
		},
		"the named Application has not compared yet: not confirmed": {
			argo: &fakeArgoCD{served: true, apps: []map[string]any{{
				"metadata": map[string]any{"name": testArgoApp, "namespace": "openshift-gitops"},
				"status":   map[string]any{"sync": map[string]any{"status": "Unknown"}},
			}}},
			state: types.ArgoCDUnconfirmed, app: testArgoApp, reason: "has not compared", namespace: "openshift-gitops", reported: true,
		},
		"no Application of that name, nothing lists it: not Argo CD's to report": {
			argo: &fakeArgoCD{served: true},
		},
		"no Application of that name, an ACM hub manages the cluster: not confirmed": {
			argo:  &fakeArgoCD{served: true, acm: true},
			state: types.ArgoCDUnconfirmed, app: testArgoApp, reason: "ACM hub", reported: true,
		},
		"Argo CD not installed, a hub's Argo CD may manage the cluster: not confirmed": {
			argo:  &fakeArgoCD{acm: true},
			state: types.ArgoCDUnconfirmed, app: testArgoApp, reason: "Argo CD is not installed on this cluster, but an ACM hub", reported: true,
		},
		"Argo CD not installed, argocd cluster add --namespace on the operator's namespace: not confirmed": {
			argo:  &fakeArgoCD{managerRoleBindings: []string{rhoai.SubNS}},
			state: types.ArgoCDUnconfirmed, app: testArgoApp, reason: "RoleBinding argocd-manager-role-binding in namespace " + rhoai.SubNS, reported: true,
		},
		"Argo CD not installed, no remote sign: not reported (Helm sets the label too)": {
			argo: &fakeArgoCD{},
		},
	} {
		t.Run(name, func(t *testing.T) {
			label := testArgoApp
			if strings.Contains(name, "<namespace>_<name>") {
				label = "team-a_" + testArgoApp
			}
			got := argo.NewCheck(argoClient(t, tc.argo)).Object(nil, subLabelled(label), argo.SubscriptionObject(rhoai.InstallSubName))
			wantApp := tc.app
			if wantApp != "" {
				wantApp = label
			}
			if got.State != tc.state || got.ManagedBy() != wantApp || got.Namespace != tc.namespace || !strings.Contains(got.Reason, tc.reason) {
				t.Fatalf("verdict = %+v, managedBy %q", got, got.ManagedBy())
			}
			if (got.Info() != nil) != tc.reported {
				t.Fatalf("info = %+v", got.Info())
			}
		})
	}
}

// An object without any mark is still Argo CD's when an Application lists
// it (Git holds it, Argo CD has not marked it yet, or application.
// instanceLabelKey names another label); Argo CD unknown or unreadable
// keeps it managed.
func TestArgoTrackingUnmarkedObject(t *testing.T) {
	t.Run("listed: managed, named by the Application", func(t *testing.T) {
		got := argo.NewCheck(argoClient(t, argoManagingAll(argo.SubscriptionObject(rhoai.InstallSubName)))).Object(nil, nil, argo.SubscriptionObject(rhoai.InstallSubName))
		if got.State != types.ArgoCDManaged || got.ManagedBy() != testArgoApp || got.Namespace != "openshift-gitops" {
			t.Fatalf("verdict = %+v", got)
		}
	})
	t.Run("not listed: not managed, nothing reported", func(t *testing.T) {
		f := &fakeArgoCD{served: true, acm: true, apps: []map[string]any{argoApplicationListing("openshift-gitops", argo.CatalogObject)}}
		got := argo.NewCheck(argoClient(t, f)).Object(nil, nil, argo.SubscriptionObject(rhoai.InstallSubName))
		if got.ManagedBy() != "" || got.Info() != nil {
			t.Fatalf("verdict = %+v", got)
		}
		// Unmarked objects do not look for remote signs.
		for _, p := range f.requested() {
			if strings.Contains(p, "rbac") || strings.Contains(p, "open-cluster-management") {
				t.Fatalf("asked %s", p)
			}
		}
	})
	t.Run("Argo CD not installed: only discovery is asked", func(t *testing.T) {
		f := &fakeArgoCD{acm: true}
		got := argo.NewCheck(argoClient(t, f)).Object(nil, nil, argo.SubscriptionObject(rhoai.InstallSubName))
		if got.ManagedBy() != "" || got.Info() != nil {
			t.Fatalf("verdict = %+v", got)
		}
		if reqs := f.requested(); len(reqs) != 1 || reqs[0] != argoDiscoveryPath {
			t.Fatalf("requests = %v", reqs)
		}
	})
	for name, f := range map[string]*fakeArgoCD{
		"the list is forbidden": {served: true, fail: map[string]int{argoDiscoveryPath + "/applications": http.StatusForbidden}},
		"discovery fails":       {fail: map[string]int{argoDiscoveryPath: http.StatusInternalServerError}},
	} {
		t.Run(name+": not confirmed, application unknown", func(t *testing.T) {
			got := argo.NewCheck(argoClient(t, f)).Object(nil, nil, argo.SubscriptionObject(rhoai.InstallSubName))
			if got.State != types.ArgoCDUnconfirmed || got.ManagedBy() != argo.UnknownApplication || got.Reason == "" {
				t.Fatalf("verdict = %+v", got)
			}
			if info := got.Info(); info == nil || info.Application != argo.UnknownApplication {
				t.Fatalf("info = %+v", info)
			}
		})
	}
}

// An Application that lists the object decides, even when the annotation
// names another application (an earlier one, or a copy).
func TestArgoTrackingListedByAnotherApplication(t *testing.T) {
	other := argoApplicationListing("openshift-gitops", argo.SubscriptionObject(rhoai.InstallSubName))
	other["metadata"].(map[string]any)["name"] = "rhoai-operator"
	f := &fakeArgoCD{served: true, apps: []map[string]any{argoApplicationListing("openshift-gitops", argo.CatalogObject), other}}
	got := argo.NewCheck(argoClient(t, f)).Object(subTracked(testArgoApp), nil, argo.SubscriptionObject(rhoai.InstallSubName))
	if got.State != types.ArgoCDManaged || got.ManagedBy() != "rhoai-operator" || got.Namespace != "openshift-gitops" {
		t.Fatalf("verdict = %+v", got)
	}
}

// A tracking annotation copied from another object (it names another
// object, or the same kind and name in another group): Argo CD lists the
// object without a sync status and neither syncs nor prunes it
// (controller/state.go, isSelfReferencedObj), unless Git holds it.
func TestArgoTrackingCopiedAnnotation(t *testing.T) {
	listing := func(status string) *fakeArgoCD {
		app := argoApplicationListing("openshift-gitops", argo.SubscriptionObject(rhoai.InstallSubName))
		res := app["status"].(map[string]any)["resources"].([]any)[0].(map[string]any)
		if status == "" {
			delete(res, "status")
		} else {
			res["status"] = status
		}
		return &fakeArgoCD{served: true, apps: []map[string]any{app}}
	}
	for _, copied := range []string{
		testArgoApp + ":operators.coreos.com/CatalogSource:" + rhoai.CatalogNS + "/" + rhoai.CatalogName,
		testArgoApp + ":example.com/Subscription:" + rhoai.SubNS + "/" + rhoai.InstallSubName,
	} {
		ann := map[string]string{argo.TrackingAnnotation: copied}
		if got := argo.NewCheck(argoClient(t, listing(""))).Object(ann, nil, argo.SubscriptionObject(rhoai.InstallSubName)); got.ManagedBy() != "" || got.Info() != nil {
			t.Errorf("%s, listed without status: %+v", copied, got)
		}
		if got := argo.NewCheck(argoClient(t, listing("OutOfSync"))).Object(ann, nil, argo.SubscriptionObject(rhoai.InstallSubName)); got.State != types.ArgoCDManaged {
			t.Errorf("%s, in Git (OutOfSync): %+v", copied, got)
		}
	}
	// Without a copied annotation, an entry without a status still counts.
	if got := argo.NewCheck(argoClient(t, listing(""))).Object(subTracked(testArgoApp), nil, argo.SubscriptionObject(rhoai.InstallSubName)); got.State != types.ArgoCDManaged {
		t.Errorf("own annotation, listed without status: %+v", got)
	}
}

// An application outside Argo CD's own namespace: the mark names
// "<namespace>_<name>", and only that namespace's Application matches it.
func TestArgoTrackingNamespacedApplication(t *testing.T) {
	f := &fakeArgoCD{served: true, apps: []map[string]any{
		argoApplicationListing("team-a", argo.SubscriptionObject(rhoai.InstallSubName)),
		// Same name in Argo CD's own namespace, not listing it.
		argoApplicationListing("openshift-gitops"),
	}}
	got := argo.NewCheck(argoClient(t, f)).Object(subTracked("team-a_"+testArgoApp), nil, argo.SubscriptionObject(rhoai.InstallSubName))
	if got.State != types.ArgoCDManaged || got.Namespace != "team-a" || got.ManagedBy() != "team-a_"+testArgoApp {
		t.Fatalf("verdict = %+v", got)
	}
	if reqs := f.requested(); len(reqs) != 2 || reqs[1] != argoDiscoveryPath+"/applications" {
		t.Fatalf("requests = %v, want discovery then the list of every Application", reqs)
	}

	// Gone from its namespace (another namespace's same-named application
	// does not count).
	f.setApps(argoApplicationListing("openshift-gitops"))
	got = argo.NewCheck(argoClient(t, f)).Object(subTracked("team-a_"+testArgoApp), nil, argo.SubscriptionObject(rhoai.InstallSubName))
	if got.State != types.ArgoCDStale || got.StaleReason != types.ArgoCDApplicationGone {
		t.Fatalf("gone: %+v", got)
	}
}

// Label tracking cuts the instance label to 63 characters
// (util/argo/resource_tracking.go); the cut value still names the
// Application.
func TestArgoTrackingTruncatedLabel(t *testing.T) {
	long := strings.Repeat("a", 70)
	app := argoApplicationListing("openshift-gitops")
	app["metadata"].(map[string]any)["name"] = long
	app["status"].(map[string]any)["sync"] = map[string]any{"status": "Unknown"}
	got := argo.NewCheck(argoClient(t, &fakeArgoCD{served: true, apps: []map[string]any{app}})).Object(nil, subLabelled(long[:63]), argo.SubscriptionObject(rhoai.InstallSubName))
	if got.State != types.ArgoCDUnconfirmed || got.Namespace != "openshift-gitops" {
		t.Fatalf("verdict = %+v", got)
	}
}

// A mark that is not an application name never goes into a request; Argo
// CD's list decides as for any other.
func TestArgoTrackingInvalidApplicationName(t *testing.T) {
	for _, app := range []string{"Upper", "a/b", "a%2Fb", "ns_Bad", "x_"} {
		f := argoManagingAll(argo.SubscriptionObject(rhoai.InstallSubName))
		got := argo.NewCheck(argoClient(t, f)).Object(subTracked(app), nil, argo.SubscriptionObject(rhoai.InstallSubName))
		if got.State != types.ArgoCDManaged || got.ManagedBy() != testArgoApp {
			t.Errorf("%q, listed: verdict = %+v", app, got)
		}
		for _, p := range f.requested() {
			if strings.Contains(p, app) {
				t.Errorf("%q: put into request %s", app, p)
			}
		}
		f = &fakeArgoCD{served: true}
		if got := argo.NewCheck(argoClient(t, f)).Object(subTracked(app), nil, argo.SubscriptionObject(rhoai.InstallSubName)); got.State != types.ArgoCDStale || got.StaleReason != types.ArgoCDApplicationGone {
			t.Errorf("%q, not listed: verdict = %+v", app, got)
		}
	}
}

// The DataScienceCluster is cluster-scoped: Argo CD writes its destination
// namespace in the tracking id and none in status.resources.
func TestArgoTrackingClusterScopedDSC(t *testing.T) {
	dsc := map[string]any{"metadata": map[string]any{"name": "default-dsc", "annotations": map[string]any{
		argo.TrackingAnnotation: testArgoApp + ":datasciencecluster.opendatahub.io/DataScienceCluster:redhat-ods-applications/default-dsc"}}}
	f := argoManagingAll(argo.DSCObject("default-dsc"))
	if got := argo.TrackingOf(argoClient(t, f), dsc, rhoai.DSCGroup, "DataScienceCluster"); got.State != types.ArgoCDManaged {
		t.Fatalf("verdict = %+v", got)
	}
	f = argoManagingAll(argo.DSCObject("other-dsc"))
	if got := argo.TrackingOf(argoClient(t, f), dsc, rhoai.DSCGroup, "DataScienceCluster"); got.State != types.ArgoCDStale || got.StaleReason != types.ArgoCDNotAmongResources {
		t.Fatalf("another DSC listed: %+v", got)
	}
	untracked := map[string]any{"metadata": map[string]any{"name": "default-dsc"}}
	if got := argo.TrackingOf(argoClient(t, f), untracked, rhoai.DSCGroup, "DataScienceCluster"); got.App != "" || got.ManagedBy() != "" || got.Info() != nil {
		t.Fatalf("untracked, not listed: %+v", got)
	}
	labelled := map[string]any{"metadata": map[string]any{"name": "default-dsc", "labels": map[string]any{argo.InstanceLabel: testArgoApp}}}
	if got := argo.TrackingOf(argoClient(t, argoManagingAll(argo.DSCObject("default-dsc"))), labelled, rhoai.DSCGroup, "DataScienceCluster"); got.State != types.ArgoCDManaged || got.ManagedBy() != testArgoApp {
		t.Fatalf("label tracking: %+v", got)
	}
}

// One check reads each answer once: three objects, and the remote check,
// cost one request each.
func TestArgoTrackingReadsOncePerCheck(t *testing.T) {
	f := &fakeArgoCD{}
	argoCD := argo.NewCheck(argoClient(t, f))
	dsc := map[string]string{argo.TrackingAnnotation: testArgoApp + ":datasciencecluster.opendatahub.io/DataScienceCluster:x/default-dsc"}
	cat := map[string]string{argo.TrackingAnnotation: testArgoApp + ":operators.coreos.com/CatalogSource:" + rhoai.CatalogNS + "/" + rhoai.CatalogName}
	for _, got := range []argo.Tracking{
		argoCD.Object(subTracked(testArgoApp), nil, argo.SubscriptionObject(rhoai.InstallSubName)),
		argoCD.Object(cat, nil, argo.CatalogObject),
		argoCD.Object(dsc, nil, argo.DSCObject("default-dsc")),
	} {
		if got.State != types.ArgoCDStale || got.StaleReason != types.ArgoCDNotInstalled {
			t.Fatalf("verdict = %+v", got)
		}
	}
	want := []string{argoDiscoveryPath, argo.ACMWorkAPI, "/apis/rbac.authorization.k8s.io/v1/clusterrolebindings?fieldSelector=metadata.name%3D" + argo.ManagerBinding,
		managerRoleBindingPath(rhoai.SubNS), managerRoleBindingPath(rhoai.CatalogNS)}
	if reqs := f.requested(); strings.Join(reqs, " ") != strings.Join(want, " ") {
		t.Fatalf("requests = %v, want %v", reqs, want)
	}

	// Served: discovery and one list of every Application for all three.
	f = argoManagingAll(argoGitOpsObjects...)
	argoCD = argo.NewCheck(argoClient(t, f))
	argoCD.Object(subTracked(testArgoApp), nil, argo.SubscriptionObject(rhoai.InstallSubName))
	argoCD.Object(nil, nil, argo.CatalogObject)
	argoCD.Object(dsc, nil, argo.DSCObject("default-dsc"))
	if reqs := f.requested(); len(reqs) != 2 {
		t.Fatalf("requests = %v, want discovery and one list", reqs)
	}
}

// The RoleBinding of `argocd cluster add --namespace` in the object's own
// namespace (another operator's Subscription) is a remote sign too.
func TestArgoTrackingRemoteSignInTheObjectsNamespace(t *testing.T) {
	o := argo.Object{Group: "operators.coreos.com", Kind: "Subscription", Namespace: "kuadrant-system", Name: "rhcl-operator"}
	ann := map[string]string{argo.TrackingAnnotation: testArgoApp + ":operators.coreos.com/Subscription:kuadrant-system/rhcl-operator"}
	f := &fakeArgoCD{managerRoleBindings: []string{"kuadrant-system"}}
	got := argo.NewCheck(argoClient(t, f)).Object(ann, nil, o)
	if got.State != types.ArgoCDUnconfirmed || !strings.Contains(got.Reason, "namespace kuadrant-system") {
		t.Fatalf("verdict = %+v", got)
	}
}

// Status: a left-over annotation is reported (no manager, the verdict for
// the note); one Argo CD cannot confirm keeps the manager, with the reason.
func TestStatusReportsLeftOverArgoCDTracking(t *testing.T) {
	f := gitOpsFake(t)
	f.argo = &fakeArgoCD{served: true}
	s := statusManagersOf(t, f.client(context.Background()))
	if s.Subscription.ManagedBy != "" || s.CatalogSource.ManagedBy != "" || s.CatalogSource.ManagedByACM {
		t.Fatalf("stale tracking counted as managed: %+v %+v", s.Subscription, s.CatalogSource)
	}
	want := types.ArgoCDTracking{Application: testArgoApp, State: types.ArgoCDStale, StaleReason: types.ArgoCDApplicationGone}
	if s.Subscription.ArgoCD == nil || *s.Subscription.ArgoCD != want {
		t.Fatalf("argoCD = %+v", s.Subscription.ArgoCD)
	}

	f.argo = &fakeArgoCD{served: true, fail: map[string]int{argoDiscoveryPath + "/applications": http.StatusForbidden}}
	s = statusManagersOf(t, f.client(context.Background()))
	if s.Subscription.ManagedBy != testArgoApp || s.Subscription.ArgoCD == nil || s.Subscription.ArgoCD.State != types.ArgoCDUnconfirmed || !strings.Contains(s.Subscription.ArgoCD.Reason, "403") {
		t.Fatalf("unconfirmed: %+v", s.Subscription)
	}
}

// Re-deploy and Install a different build run when the annotation is left
// over, and stay refused, saying why, when Argo CD cannot be asked.
func TestOperatorOperationsWithLeftOverArgoCDTracking(t *testing.T) {
	redeploy := func(c *Client) *types.OperationResponse {
		r, _ := RefreshOperatorStreamWithOptions(c, OperationOptions{}, func(UpdateStepEvent) {})
		return r
	}
	f := gitOpsFake(t)
	f.argo = &fakeArgoCD{served: true, apps: []map[string]any{argoApplicationListing("openshift-gitops")}}
	if r := redeploy(f.client(context.Background())); r.ErrorCode == kube.ErrorCodeGitOpsManaged {
		t.Fatalf("refused for a left-over annotation: %+v", r)
	}
	g, err := components.ReadOperatorGitOps(f.client(context.Background()))
	if err != nil || g.Active() || g.CatalogArgo.StaleReason != types.ArgoCDNotAmongResources {
		t.Fatalf("gitOps = %+v, %v", g, err)
	}

	f = gitOpsFake(t)
	f.argo = &fakeArgoCD{fail: map[string]int{argoDiscoveryPath: http.StatusServiceUnavailable}}
	r := redeploy(f.client(context.Background()))
	if r.ErrorCode != kube.ErrorCodeGitOpsManaged || !strings.Contains(r.Message, "could not confirm this with Argo CD") || !strings.Contains(r.Message, "503") {
		t.Fatalf("unconfirmed: %+v", r)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("writes = %v", w)
	}
}

// Label tracking (OpenShift GitOps up to 1.18): an operator Subscription
// and catalog without the tracking annotation, listed by the Application,
// refuse Re-deploy as under annotation tracking.
func TestOperatorOperationsUnderLabelTracking(t *testing.T) {
	f := gitOpsFake(t)
	for _, obj := range []map[string]any{f.sub, f.catalog} {
		meta := obj["metadata"].(map[string]any)
		delete(meta["annotations"].(map[string]any), argo.TrackingAnnotation)
		labels, _ := meta["labels"].(map[string]any)
		if labels == nil {
			labels = map[string]any{}
			meta["labels"] = labels
		}
		labels[argo.InstanceLabel] = testArgoApp
	}
	r, _ := RefreshOperatorStreamWithOptions(f.client(context.Background()), OperationOptions{}, func(UpdateStepEvent) {})
	if r.ErrorCode != kube.ErrorCodeGitOpsManaged || !strings.Contains(r.Message, `Argo CD application "`+testArgoApp+`"`) {
		t.Fatalf("result = %+v", r)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("writes = %v", w)
	}
}

// Update with a left-over annotation is the plain Update: it may install
// any build (it writes the catalog), not only the one Git's catalog serves.
func TestUpdateWithLeftOverArgoCDTracking(t *testing.T) {
	t.Cleanup(operator.SetLookupTargetBundleForTest(func(*Client, string) (string, error) { return gitOpsCSV, nil }))
	f := gitOpsFake(t)
	f.argo = &fakeArgoCD{}
	result, err := Update(f.client(context.Background()), testNightlyImage, true)
	if err != nil || result.ErrorCode == kube.ErrorCodeGitOpsManaged {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if logs := strings.Join(result.Logs, "\n"); !result.Success || strings.Contains(logs, "as Git sets it") || !strings.Contains(logs, "Would delete and recreate Subscription") {
		t.Fatalf("dry run describes the Argo CD flow:\n%s", logs)
	}
}
