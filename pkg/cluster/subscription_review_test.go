package cluster

// Review round 1 of RHOAI's Subscription found by its package: the
// recorded name after a crash, the gitops profile on a cluster installed by
// Jenkins / ods-ci, several Subscriptions in Diagnostics' fixes, and the
// list the full profile reads.

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/argo"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/operator"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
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
			// What an operation records right before it deletes the Subscription.
			if err := record.SaveSubscriptionSnapshot(c, f.sub, true); err != nil {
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
	if p == nil || !strings.Contains(p.Description, "the InstallPlans of RHOAI's operator there are also owned by Subscription rhoai-operator-dev") || strings.Contains(p.Description, "installs") {
		t.Fatalf("problem = %+v", p)
	}
	for _, p := range r.Problems {
		for _, advice := range []string{"Use Update", "Re-deploy operator to", "Refresh operator", "Install a different build (Recovery"} {
			if strings.Contains(p.Fix, advice) {
				t.Errorf("%s advises %q, which the gitops profile cannot follow here: %q", p.ID, advice, p.Fix)
			}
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
	f := servesGitOpsPolicy(t, gitOpsFake(t))
	f.sub["metadata"].(map[string]any)["name"] = jenkinsSubName
	f.sub["metadata"].(map[string]any)["annotations"] = map[string]any{}
	ownedByJenkins(f)
	r, err := UpdateStreamGitOpsProfile(f.client(context.Background()), gitOpsImage, func(UpdateStepEvent) {})
	if err != nil || r.Success || !strings.Contains(r.Message, "also owned by Subscription rhoai-operator-dev") || !strings.Contains(r.Message, "Nothing was changed") {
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
	f, c := newFakeAPI(t)
	f.json("GET", rhoai.InstallSubscriptionPath(), 200, `{"metadata":{"name":"rhods-operator"},"spec":{"name":"rhods-operator"}}`)
	sub, err := rhoai.FindSubscription(c.InGitOpsProfile())
	if err != nil || !sub.Found || sub.Info.Name != "rhods-operator" {
		t.Fatalf("sub = %+v, %v", sub, err)
	}
	if n := len(f.requests("GET", rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "subscriptions", rhoai.SubNS, ""))); n != 0 {
		t.Fatalf("listed the Subscriptions %d times", n)
	}
}

// OLM makes every Subscription of a namespace an owner of its InstallPlans
// (catalog/operator.go createInstallPlan), so an owner says nothing of its
// package; the full profile lists the Subscriptions instead and is not
// stopped by an owner that is gone or of another package.
func TestFullProfile_IgnoresInstallPlanOwners(t *testing.T) {
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
	f.installPlans["install-old"]["metadata"].(map[string]any)["ownerReferences"] = []any{
		map[string]any{"kind": "Subscription", "name": "rhods-operator"},
		map[string]any{"kind": "Subscription", "name": "deleted-sub"},
	}
	f.otherSubs = []map[string]any{unrelatedSubscription("some-other-operator")}
	f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
	if r, err := RefreshOperator(f.client(context.Background())); err != nil || !r.Success {
		t.Fatalf("result = %+v, %v", r, err)
	}
}

// Every entry point of the gitops profile reads RHOAI's Subscription by its
// name only: none lists the Subscriptions, which its RBAC does not grant.
func TestGitOpsEntryPointsNeverListSubscriptions(t *testing.T) {
	f := servesGitOpsPolicy(t, gitOpsFake(t))
	ownedByJenkins(f)
	c := f.client(context.Background())
	_, _ = GetStatusGitOps(c)
	_, _ = GetComponentsGitOps(c)
	_, _ = DiagnoseClusterGitOps(c)
	_, _ = GetDSCManagerGitOps(c)
	_, _ = UpdateDryRunGitOpsProfile(c, gitOpsImage)
	_, _ = UpdateStreamGitOpsProfile(c, gitOpsImage, func(UpdateStepEvent) {})
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, req := range f.requests {
		if req.Method == "GET" && req.Path == rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "subscriptions", rhoai.SubNS, "") {
			t.Fatal("a gitops entry point listed the Subscriptions")
		}
	}
}

// rhods-operator exists and RHOAI's InstallPlans are also owned by another
// Subscription: the gitops profile says so before its Update refuses.
func TestGitOpsProfile_AnotherInstallPlanOwner(t *testing.T) {
	f := servesGitOpsPolicy(t, gitOpsFake(t))
	f.sub["metadata"].(map[string]any)["annotations"] = map[string]any{}
	f.installPlans["install-old"]["metadata"].(map[string]any)["ownerReferences"] = []any{
		map[string]any{"kind": "Subscription", "name": "rhods-operator"},
		map[string]any{"kind": "Subscription", "name": "second-sub"},
	}
	c := f.client(context.Background())
	st, err := GetStatusGitOps(c)
	if err != nil || !strings.Contains(subscriptionJSON(t, st.Subscription), `"outsideProfile":["second-sub"]`) {
		t.Fatalf("status = %s, %v", subscriptionJSON(t, st.Subscription), err)
	}
	r, _ := DiagnoseClusterGitOps(c)
	if p := findProblem(r, "subscription-other-owners"); p == nil || !strings.Contains(p.Description, "does not say second-sub's package") {
		t.Fatalf("problem = %+v", p)
	}
	res, err := UpdateStreamGitOpsProfile(c, gitOpsImage, func(UpdateStepEvent) {})
	if err != nil || res.Success || !strings.Contains(res.Message, "also owned by Subscription second-sub") || len(subscriptionWrites(f)) != 0 {
		t.Fatalf("update = %+v, writes %v", res, f.writes())
	}
}

// A Subscription an administrator deleted after an operation ended (the
// record is no longer pending) comes back as rhods-operator, not under the
// recorded name.
func TestOperations_AfterADeliberateDeleteUseTheInstallName(t *testing.T) {
	f := jenkinsInstalled(t)
	f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
	c := f.client(context.Background())
	if r, err := RefreshOperator(c); err != nil || !r.Success {
		t.Fatalf("refresh = %+v, %v", r, err)
	}
	f.mu.Lock()
	if !strings.Contains(f.recordedSub, `"name":"rhoai-operator-dev"`) || strings.Contains(f.recordedSub, `"pending":true`) {
		t.Errorf("recorded after the operation = %s", f.recordedSub)
	}
	f.sub = nil // the administrator deletes it
	f.mu.Unlock()
	if r, err := operator.UpdateStream(c, testNightlyImage, func(UpdateStepEvent) {}); err != nil || !r.Success {
		t.Fatalf("update = %+v, %v", r, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if nameOf(f.sub) != "rhods-operator" {
		t.Fatalf("created %v", f.sub["metadata"])
	}
}

// A record that cannot be read, or that names what cannot be RHOAI's
// Subscription, refuses before any change when no Subscription exists.
func TestOperations_RefuseAnUnusableRecord(t *testing.T) {
	t.Setenv("STABLE_SOURCE", "redhat-operators")
	t.Setenv("STABLE_CHANNEL", "")
	for _, tc := range []struct {
		name, record, want string
		other              map[string]any
	}{
		{name: "damaged", record: `{not json`, want: "The record is damaged: remove that key"},
		{name: "invalid name", record: `{"recordedAt":"2026-12-01T00:00:00Z","name":"Bad/Name","pending":true,"spec":{"name":"rhods-operator","source":"rhoai-catalog-dev","channel":"stable-3.x"}}`, want: "not a valid Kubernetes object name"},
		{name: "another package holds the name", record: `{"recordedAt":"2026-12-01T00:00:00Z","name":"rhoai-operator-dev","pending":true,"spec":{"name":"rhods-operator","source":"rhoai-catalog-dev","channel":"stable-3.x"}}`,
			other: unrelatedSubscription(jenkinsSubName), want: `now has spec.name "some-other-operator"`},
	} {
		for _, op := range []string{"update", "install stable", "re-deploy"} {
			t.Run(tc.name+"/"+op, func(t *testing.T) {
				f := newFakeOLM(t)
				f.stableChans = `[{"name":"stable-3.x","currentCSV":"rhods-operator.3.6.0","currentCSVDesc":{"version":"3.6.0"}}]`
				f.recordedSub = tc.record
				if tc.other != nil {
					f.otherSubs = []map[string]any{tc.other}
				}
				c := f.client(context.Background())
				var msg string
				var ok bool
				switch op {
				case "update":
					r, _ := operator.UpdateStream(c, testNightlyImage, func(UpdateStepEvent) {})
					msg, ok = r.Message, r.Success
				case "install stable":
					r, _ := Reinstall(c, "stable", "", "")
					msg, ok = r.Message, r.Success
				default:
					r, _ := RefreshOperator(c)
					msg, ok = r.Message, r.Success
				}
				if ok || !strings.Contains(msg, tc.want) || !strings.Contains(msg, "Nothing was changed") {
					t.Fatalf("message = %q", msg)
				}
				if w := f.writes(); len(w) != 0 {
					t.Fatalf("writes: %v", w)
				}
			})
		}
	}
}

// The summary does not read several Subscriptions as "not a nightly install".
func TestGetSummary_SeveralSubscriptions(t *testing.T) {
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
	f.otherSubs = []map[string]any{packageSubscription(jenkinsSubName)}
	s, err := GetSummary(f.client(context.Background()))
	if err != nil || !s.RHOAI.Installed || !s.RHOAI.SeveralSubscriptions || s.Nightly.Problem != "subscription_unknown" || s.RHOAI.Version != "" {
		t.Fatalf("summary = %+v, %v", s, err)
	}
}

// A model's image plan says why it cannot tell whether RHOAI is a nightly.
func TestPlanModelImage_SeveralSubscriptions(t *testing.T) {
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
	f.otherSubs = []map[string]any{packageSubscription(jenkinsSubName)}
	_, err := serving.PlanModelImage(f.client(context.Background()), "registry.redhat.io/rhaiis/vllm-cpu-rhel9:3.2", false, nil, true)
	if err == nil || !strings.Contains(err.Error(), "rhoai-operator-dev and rhods-operator") {
		t.Fatalf("err = %v", err)
	}
}

// A refused Re-deploy (the channel head moved, a routine refusal) leaves the
// record as it was: an administrator who deletes the Subscription then gets
// rhods-operator from the next Update, not the old name.
func TestOperations_ARefusalLeavesTheRecordNotPending(t *testing.T) {
	f := jenkinsInstalled(t)
	f.channels = `[{"name":"stable-3.x","currentCSV":"rhods-operator.3.6.1"}]`
	c := f.client(context.Background())
	if r, _ := RefreshOperator(c); r.Success || !strings.Contains(r.Message, "now installs rhods-operator.3.6.1") {
		t.Fatalf("refresh = %+v", r)
	}
	f.mu.Lock()
	if strings.Contains(f.recordedSub, `"pending":true`) {
		t.Errorf("the refusal marked the record pending: %s", f.recordedSub)
	}
	f.sub = nil // the administrator deletes it
	f.onSubscribe = olmInstalls("rhods-operator.3.6.1")
	f.mu.Unlock()
	if r, err := operator.UpdateStream(c, testNightlyImage, func(UpdateStepEvent) {}); err != nil || !r.Success {
		t.Fatalf("update = %+v, %v", r, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if nameOf(f.sub) != "rhods-operator" {
		t.Fatalf("created %v", f.sub["metadata"])
	}
}

// Each operation records the Subscription, pending and under its name, right
// before it deletes it; a record that cannot be written refuses before the
// delete.
func TestOperations_RecordPendingRightBeforeTheDelete(t *testing.T) {
	t.Setenv("STABLE_SOURCE", "redhat-operators")
	t.Setenv("STABLE_CHANNEL", "")
	for _, op := range []string{"update", "install stable", "re-deploy"} {
		run := func(c *Client) (bool, string) {
			switch op {
			case "update":
				r, _ := operator.UpdateStream(c, testNightlyImage, func(UpdateStepEvent) {})
				return r.Success, r.Message
			case "install stable":
				r, _ := Reinstall(c, "stable", "", "")
				return r.Success, r.Message
			}
			r, _ := RefreshOperator(c)
			return r.Success, r.Message
		}
		t.Run(op, func(t *testing.T) {
			f := jenkinsInstalled(t)
			f.csvs["rhods-operator.3.6.0"]["status"] = map[string]any{"phase": "Failed"}
			f.stableChans = `[{"name":"stable-3.x","currentCSV":"rhods-operator.3.6.0","currentCSVDesc":{"version":"3.6.0"}}]`
			f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
			atDelete := ""
			f.intercept = func(f *fakeOLM, _ http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodDelete && r.URL.Path == jenkinsSubPath && atDelete == "" {
					atDelete = f.recordedSub
				}
				return false
			}
			if ok, msg := run(f.client(context.Background())); !ok {
				t.Fatalf("result: %s", msg)
			}
			if !strings.Contains(atDelete, `"name":"rhoai-operator-dev"`) || !strings.Contains(atDelete, `"pending":true`) {
				t.Fatalf("record at the delete = %s", atDelete)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if strings.Contains(f.recordedSub, `"pending":true`) {
				t.Fatalf("still pending after the operation: %s", f.recordedSub)
			}
		})
		t.Run(op+"/record write fails", func(t *testing.T) {
			f := jenkinsInstalled(t)
			f.csvs["rhods-operator.3.6.0"]["status"] = map[string]any{"phase": "Failed"}
			f.stableChans = `[{"name":"stable-3.x","currentCSV":"rhods-operator.3.6.0","currentCSVDesc":{"version":"3.6.0"}}]`
			f.intercept = func(_ *fakeOLM, w http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/configmaps/"+record.SnapshotConfigMapName) && r.URL.Query().Get("fieldManager") == record.SubscriptionSnapshotManager {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"kind":"Status","status":"Failure","message":"etcd down","code":500}`))
					return true
				}
				return false
			}
			ok, msg := run(f.client(context.Background()))
			if ok || !strings.Contains(msg, "Cannot record the operator Subscription before removing it") {
				t.Fatalf("result: %v %s", ok, msg)
			}
			if w := subscriptionWrites(f); len(w) != 0 {
				t.Fatalf("Subscription writes: %v", w)
			}
		})
	}
}

// A record written before this branch (no pending flag) does not give a
// fresh install its name.
func TestOperations_AnOlderRecordGivesNoName(t *testing.T) {
	f := newFakeOLM(t)
	f.recordedSub = `{"recordedAt":"2026-12-01T00:00:00Z","name":"rhoai-operator-dev","spec":{"name":"rhods-operator","source":"rhoai-catalog-dev","channel":"stable-3.x"}}`
	f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
	if r, err := operator.UpdateStream(f.client(context.Background()), testNightlyImage, func(UpdateStepEvent) {}); err != nil || !r.Success {
		t.Fatalf("update = %+v, %v", r, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if nameOf(f.sub) != "rhods-operator" {
		t.Fatalf("created %v", f.sub["metadata"])
	}
}

// Update when Argo CD manages the Subscription (operator.UpdateUnderGitOps)
// records it pending under its own name before its first deletion (the old
// InstallPlan and CSV), so the Subscription's delete, and a restore's,
// leave it recorded; a record that cannot be written refuses before any
// deletion.
func TestUpdateUnderArgoCD_RecordsPendingBeforeTheDeletions(t *testing.T) {
	setup := func(t *testing.T) *fakeOLM {
		f := gitOpsFake(t)
		meta := f.sub["metadata"].(map[string]any)
		meta["name"] = jenkinsSubName
		meta["annotations"] = trackingID("Subscription", rhoai.SubNS, jenkinsSubName)
		f.argo = argoManagingAll(argo.SubscriptionObject(jenkinsSubName), argo.CatalogObject, argo.DSCObject("default-dsc"))
		return f
	}
	isDeletion := func(r *http.Request) bool {
		return r.Method == http.MethodDelete && (strings.Contains(r.URL.Path, "/clusterserviceversions/") || strings.Contains(r.URL.Path, "/installplans/") || r.URL.Path == jenkinsSubPath)
	}
	t.Run("recorded", func(t *testing.T) {
		f := setup(t)
		var atDeletions []string
		f.intercept = func(f *fakeOLM, _ http.ResponseWriter, r *http.Request) bool {
			if isDeletion(r) {
				atDeletions = append(atDeletions, r.URL.Path+" "+f.recordedSub)
			}
			return false
		}
		r, err := operator.UpdateStream(f.client(context.Background()), gitOpsImage, func(UpdateStepEvent) {})
		if err != nil || !r.Success {
			t.Fatalf("result = %+v, %v", r, err)
		}
		sawSub := false
		for _, d := range atDeletions {
			if !strings.Contains(d, `"name":"rhoai-operator-dev"`) || !strings.Contains(d, `"pending":true`) {
				t.Errorf("record at %s", d)
			}
			sawSub = sawSub || strings.HasPrefix(d, jenkinsSubPath+" ")
		}
		if len(atDeletions) < 2 || !sawSub {
			t.Fatalf("deletions seen: %v", atDeletions)
		}
	})
	t.Run("record write fails", func(t *testing.T) {
		f := setup(t)
		f.intercept = func(_ *fakeOLM, w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/configmaps/"+record.SnapshotConfigMapName) && r.URL.Query().Get("fieldManager") == record.SubscriptionSnapshotManager {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"kind":"Status","status":"Failure","message":"etcd down","code":500}`))
				return true
			}
			return false
		}
		r, _ := operator.UpdateStream(f.client(context.Background()), gitOpsImage, func(UpdateStepEvent) {})
		if r.Success || !strings.Contains(r.Message, "Cannot record the operator Subscription before removing it: ") || strings.Contains(r.Message, "removing it: record the operator Subscription") || !strings.Contains(r.Message, "The operator was not changed.") {
			t.Fatalf("result = %+v", r)
		}
		for _, w := range f.writes() {
			if strings.HasPrefix(w, "DELETE ") && !strings.Contains(w, "-verify-") { // the verification catalog is the tool's own
				t.Fatalf("deleted before the refusal: %v", f.writes())
			}
		}
	})
}
