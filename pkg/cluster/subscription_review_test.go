package cluster

// Review round 1 of RHOAI's Subscription found by its package: the
// recorded name after a crash, the gitops profile on a cluster installed by
// Jenkins / ods-ci, several Subscriptions in Diagnostics' fixes, and the
// list the full profile reads.

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/argo"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/operator"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

const jenkinsSubPath = "/apis/operators.coreos.com/v1alpha1/namespaces/redhat-ods-operator/subscriptions/rhoai-operator-dev"

// ownedByJenkins makes the fake's InstallPlans owned by the Jenkins
// Subscription, as OLM sets them (operator-lifecycle-manager
// pkg/controller/operators/catalog/operator.go createInstallPlan,
// ownerutil.AddNonBlockingOwner).
func ownedByJenkins(f *fakeOLM) {
	for _, ip := range f.installPlans {
		meta, _ := ip["metadata"].(map[string]any)
		if meta == nil {
			meta = map[string]any{}
			ip["metadata"] = meta
		}
		meta["ownerReferences"] = []any{map[string]any{"kind": "Subscription", "name": jenkinsSubName}}
	}
}

// A crash between the delete and the create leaves no Subscription; the
// next operation creates it again under the name it had, which ods-ci reads
// (ods_ci/tasks/Resources/RHODS_OLM/pre-tasks/oc_is_operator_installed.robot,
// oc get subscription rhoai-operator-dev).
func TestOperations_AfterACrashKeepTheRecordedName(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(c *Client) (bool, string)
	}{
		{"refresh", func(c *Client) (bool, string) {
			r, err := RefreshOperator(c)
			return err == nil && r.Success, r.Message
		}},
		{"update", func(c *Client) (bool, string) {
			r, err := operator.UpdateStream(c, testNightlyImage, func(UpdateStepEvent) {})
			return err == nil && r.Success, r.Message
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := jenkinsInstalled(t)
			c := f.client(context.Background())
			if _, err := operator.CaptureRecovery(c, jenkinsSubName); err != nil { // an operation starts and records it
				t.Fatal(err)
			}
			f.mu.Lock()
			if !strings.Contains(f.recordedSub, `"name":"rhoai-operator-dev"`) {
				t.Errorf("recorded = %s", f.recordedSub)
			}
			f.sub, f.csvs = nil, map[string]map[string]any{} // the pod died mid-operation
			f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
			f.mu.Unlock()
			if ok, msg := tc.run(c); !ok {
				t.Fatalf("result: %s", msg)
			}
			for _, w := range subscriptionWrites(f) {
				if strings.HasSuffix(w, "/subscriptions/rhods-operator") {
					t.Fatalf("a write addressed rhods-operator: %v", subscriptionWrites(f))
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if nameOf(f.sub) != jenkinsSubName || len(f.otherSubs) != 0 {
				t.Fatalf("Subscriptions after it: %v and %v", f.sub["metadata"], f.otherSubs)
			}
		})
	}
}

func TestReinstallNightly_KeepsTheSubscriptionsName(t *testing.T) {
	f := jenkinsInstalled(t)
	f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
	r, err := Reinstall(f.client(context.Background()), "nightly", testNightlyImage, "")
	if err != nil || !r.Success {
		t.Fatalf("result=%+v err=%v", r, err)
	}
	if got, want := subscriptionWrites(f), []string{"DELETE " + jenkinsSubPath, "PATCH " + jenkinsSubPath}; !slices.Equal(got, want) {
		t.Fatalf("Subscription writes = %v, want %v", got, want)
	}
}

// Argo CD is asked about the Subscription under its own name.
func TestArgoCDTrackingUnderTheSubscriptionsName(t *testing.T) {
	f := jenkinsInstalled(t)
	f.sub["metadata"].(map[string]any)["annotations"] = trackingID("Subscription", rhoai.SubNS, jenkinsSubName)
	f.argo = argoManagingAll(argo.SubscriptionObject(jenkinsSubName))
	c := f.client(context.Background())
	st, err := GetStatus(c)
	if err != nil || st.Subscription.ManagedBy != testArgoApp {
		t.Fatalf("managedBy = %q, %v", st.Subscription.ManagedBy, err)
	}
	r, _ := RefreshOperator(c)
	if r.Success || r.ErrorCode != ErrorCodeGitOpsManaged || len(f.writes()) != 0 {
		t.Fatalf("refresh = %+v, writes %v", r, f.writes())
	}
}

// The gitops profile reads RHOAI's Subscription by its name only; on a
// cluster whose Subscription has another name it names that one from its
// InstallPlans and gives no advice the profile cannot follow.
func TestGitOpsProfile_OnAJenkinsCluster(t *testing.T) {
	useGitOpsProfile(t)
	f := jenkinsInstalled(t)
	ownedByJenkins(f)
	c := f.client(context.Background())

	st, err := GetStatusGitOps(c)
	if err != nil {
		t.Fatal(err)
	}
	if got := subscriptionJSON(t, st.Subscription); !strings.Contains(got, `"outsideProfile":["rhoai-operator-dev"]`) {
		t.Fatalf("subscription = %s", got)
	}
	r, err := DiagnoseClusterGitOps(c)
	if err != nil {
		t.Fatal(err)
	}
	p := findProblem(r, "subscription-outside-profile")
	if p == nil || !strings.Contains(p.Description, "Subscription rhoai-operator-dev in redhat-ods-operator installs the rhods-operator package") {
		t.Fatalf("problem = %+v", p)
	}
	for _, p := range r.Problems {
		if strings.HasPrefix(p.ID, "subscription-") && strings.Contains(p.Fix, "Use Update") {
			t.Errorf("%s advises Update, which the profile cannot run here: %q", p.ID, p.Fix)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, req := range f.requests {
		if req.Method == "GET" && req.Path == rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "subscriptions", rhoai.SubNS, "") {
			t.Fatalf("the gitops profile listed the Subscriptions")
		}
	}
}

func TestGitOpsProfileUpdate_RefusesAJenkinsSubscription(t *testing.T) {
	useGitOpsProfile(t)
	f := servesGitOpsPolicy(t, gitOpsFake(t))
	f.sub["metadata"].(map[string]any)["name"] = jenkinsSubName
	f.sub["metadata"].(map[string]any)["annotations"] = map[string]any{}
	ownedByJenkins(f)
	r, err := UpdateStreamGitOpsProfile(f.client(context.Background()), gitOpsImage, func(UpdateStepEvent) {})
	if err != nil || r.Success || !strings.Contains(r.Message, "owned by Subscription rhoai-operator-dev") || !strings.Contains(r.Message, "Nothing was changed") {
		t.Fatalf("result=%+v err=%v", r, err)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("writes: %v", w)
	}
}

// Several Subscriptions of the package: Diagnostics offers no fix it cannot
// tie to RHOAI's Subscription, and its checks say why instead of passing.
func TestDiagnostics_SeveralSubscriptionsBlockTheFixes(t *testing.T) {
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
	f.otherSubs = []map[string]any{packageSubscription(jenkinsSubName)}
	f.installPlans["install-old"]["status"] = map[string]any{"phase": "Failed"}
	c := f.client(context.Background())
	r, err := RunDiagnostics(c)
	if err != nil {
		t.Fatal(err)
	}
	if p := findProblem(r, "installplan-failed"); p == nil || p.AutoFixable {
		t.Fatalf("installplan-failed = %+v", p)
	}
	if got := checkByName(r, "Operator installed"); !strings.HasPrefix(got, "fail: ") || !strings.Contains(got, "rhoai-operator-dev and rhods-operator") {
		t.Fatalf("Operator installed = %q", got)
	}
	res, _ := ApplyFix(c, "delete-stale-installplans")
	if res.Success && !strings.Contains(res.Message, "Nothing was deleted") || len(f.writes()) != 0 {
		t.Fatalf("fix = %+v, writes %v", res, f.writes())
	}

	f.mu.Lock()
	f.installPlans = map[string]map[string]any{}
	f.mu.Unlock()
	r, _ = RunDiagnostics(c)
	if got := checkByName(r, "Install plan"); !strings.HasPrefix(got, "warn: ") || !strings.Contains(got, "rhoai-operator-dev and rhods-operator") {
		t.Fatalf("Install plan = %q", got)
	}
}

// The full profile reads the list of RHOAI's namespace and keeps the
// Subscriptions whose spec.name is the package, whatever their names
// (operator-framework/api subscription_types.go, Package `json:"name"`).
func TestFindSubscription_ListsTheNamespaceAndFiltersByPackage(t *testing.T) {
	f, c := newFakeAPI(t)
	f.json("GET", rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "subscriptions", rhoai.SubNS, ""), 200,
		`{"items":[{"metadata":{"name":"another"},"spec":{"name":"another-package"}},{"metadata":{"name":"rhoai-operator-dev"},"spec":{"name":"rhods-operator","source":"rhoai-catalog-dev","channel":"fast"},"status":{"installedCSV":"rhods-operator.3.6.0"}}]}`)
	sub, err := rhoai.FindSubscription(c)
	if err != nil || !sub.Found || sub.Info.Name != jenkinsSubName || sub.Info.Channel != "fast" || sub.InstalledCSV != "rhods-operator.3.6.0" {
		t.Fatalf("sub = %+v, %v", sub, err)
	}
	if len(f.requests("GET", rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "subscriptions", rhoai.SubNS, ""))) != 1 {
		t.Fatal("the namespace's Subscriptions were not listed")
	}
}

// The gitops profile never lists Subscriptions: rhoai.Subscriptions reads
// rhods-operator by name there (rbac_gitops_test.go gitOpsReach relies on it).
func TestSubscriptions_GitOpsProfileReadsByName(t *testing.T) {
	useGitOpsProfile(t)
	f, c := newFakeAPI(t)
	f.json("GET", rhoai.InstallSubscriptionPath(), 200, `{"metadata":{"name":"rhods-operator"},"spec":{"name":"rhods-operator"}}`)
	sub, err := rhoai.FindSubscription(c)
	if err != nil || !sub.Found || sub.Info.Name != "rhods-operator" {
		t.Fatalf("sub = %+v, %v", sub, err)
	}
	if n := len(f.requests("GET", rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "subscriptions", rhoai.SubNS, ""))); n != 0 {
		t.Fatalf("listed the Subscriptions %d times", n)
	}
}

// An InstallPlan whose owner Subscription is gone (the garbage collector
// removes it later: the ownerReference does not block deletion,
// ownerutil.AddNonBlockingOwner) does not make the full profile name a
// Subscription that does not exist.
func TestForeignSubscriptionRefusal_IgnoresAGoneOwner(t *testing.T) {
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
	f.installPlans["install-gone"] = map[string]any{
		"metadata": map[string]any{"ownerReferences": []any{map[string]any{"kind": "Subscription", "name": "deleted-sub"}}},
		"spec":     map[string]any{"clusterServiceVersionNames": []string{"rhods-operator.3.5.0"}},
	}
	if got := operator.ForeignSubscriptionRefusal(f.client(context.Background()), rhoai.InstallSubName); got != "" {
		t.Fatalf("refusal = %q", got)
	}
	// It does name one that exists.
	f.otherSubs = []map[string]any{packageSubscription("deleted-sub")}
	if got := operator.ForeignSubscriptionRefusal(f.client(context.Background()), rhoai.InstallSubName); !strings.Contains(got, "deleted-sub") {
		t.Fatalf("refusal = %q", got)
	}
}
