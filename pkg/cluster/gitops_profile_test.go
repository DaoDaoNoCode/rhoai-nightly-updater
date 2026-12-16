package cluster

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/argo"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dashdev"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/operator"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

// The writes the gitops profile's Update may make: the old InstallPlan and
// CSV, the Subscription (deleted and recreated back to back). Never a
// CatalogSource. writes() leaves out the updater's own ConfigMaps.
func gitOpsProfileWriteAllowed(w string) bool {
	method, path, _ := strings.Cut(w, " ")
	switch {
	case strings.HasPrefix(path, rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "installplans", rhoai.SubNS, "")) && method == http.MethodDelete:
		return true
	case strings.HasPrefix(path, rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "clusterserviceversions", rhoai.SubNS, "")) && method == http.MethodDelete:
		return true
	case path == rhoai.InstallSubscriptionPath() && (method == http.MethodPatch || method == http.MethodDelete):
		return true
	case path == rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "subscriptions", rhoai.SubNS, "") && method == http.MethodPost:
		// The restore creates the previous Subscription again (RBAC
		// "create", which cannot be limited by name; the admission
		// policy checks the name and spec of a create too).
		return true
	}
	return false
}

// In the gitops profile Update installs the build the Argo CD managed
// catalog serves, exactly as Update's Argo CD path does, and writes
// nothing else.
func TestUpdateGitOpsProfile_InstallsWhatTheCatalogServes(t *testing.T) {
	f := servesGitOpsPolicy(t, gitOpsFake(t))
	emit, events := eventsRecorder()
	result, err := UpdateStreamGitOpsProfile(f.client(context.Background()), gitOpsImage, emit)
	if err != nil || !result.Success {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	writes := f.writes()
	for _, w := range writes {
		if !gitOpsProfileWriteAllowed(w) {
			t.Errorf("the gitops profile wrote %s; writes: %v", w, writes)
		}
	}
	subPath := rhoai.InstallSubscriptionPath()
	if d, p := indexOf(writes, "DELETE "+subPath), indexOf(writes, "PATCH "+subPath); d < 0 || p != d+1 {
		t.Fatalf("the Subscription was not deleted and recreated back to back: %v", writes)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if spec := f.catalog["spec"].(map[string]any); spec["image"] != gitOpsImage {
		t.Fatalf("catalog spec = %v", spec)
	}
	if ch := f.sub["spec"].(map[string]any)["channel"]; ch != gitOpsChannel {
		t.Fatalf("channel = %v, want Git's %s", ch, gitOpsChannel)
	}
	if lastStatus(events(), "verify_installplan") != "success" {
		t.Fatal("the install was not verified")
	}
}

// Without Argo CD on the catalog, Update would replace the catalog itself:
// the profile refuses before any change, also when Argo CD manages only the
// Subscription.
func TestUpdateGitOpsProfile_RefusesAnUnmanagedCatalog(t *testing.T) {
	for name, setup := range map[string]func() *fakeOLM{
		"nothing managed": func() *fakeOLM { return newFakeOLM(t).installed("rhods-operator.3.6.0", nil) },
		"subscription only": func() *fakeOLM {
			f := servesGitOpsPolicy(t, gitOpsFake(t))
			f.catalog["metadata"] = map[string]any{}
			f.argo = argoManagingAllBut(argo.CatalogObject)
			return f
		},
		"no catalog": func() *fakeOLM {
			f := servesGitOpsPolicy(t, gitOpsFake(t))
			f.catalog = nil
			return f
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup()
			result, err := UpdateStreamGitOpsProfile(f.client(context.Background()), gitOpsImage, func(UpdateStepEvent) {})
			if err != nil || result.Success || result.ErrorCode != kube.ErrorCodeProfileGitOps || !strings.Contains(result.Message, "Nothing was changed") {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if w := f.writes(); len(w) != 0 {
				t.Fatalf("writes = %v", w)
			}
		})
	}
}

// Git creates the operator namespace and OperatorGroup; the profile never
// does, and refuses an unusable one.
func TestUpdateGitOpsProfile_RefusesAMissingOperatorGroup(t *testing.T) {
	for name, setup := range map[string]func(f *fakeOLM){
		"no OperatorGroup": func(f *fakeOLM) { f.operatorGrps = nil },
		"two OperatorGroups": func(f *fakeOLM) {
			f.operatorGrps = append(f.operatorGrps, map[string]any{"metadata": map[string]any{"name": "other"}, "spec": map[string]any{}})
		},
		"not global": func(f *fakeOLM) {
			f.operatorGrps = []any{map[string]any{"metadata": map[string]any{"name": "rhods-operator"}, "spec": map[string]any{"targetNamespaces": []any{rhoai.SubNS}}}}
		},
		"no namespace": func(f *fakeOLM) {
			f.intercept = func(_ *fakeOLM, w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/api/v1/namespaces/"+rhoai.SubNS {
					notFound(w)
					return true
				}
				return false
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := servesGitOpsPolicy(t, gitOpsFake(t))
			setup(f)
			result, err := UpdateStreamGitOpsProfile(f.client(context.Background()), gitOpsImage, func(UpdateStepEvent) {})
			if err != nil || result.Success || result.ErrorCode != "prerequisites" || !strings.Contains(result.Message, "Nothing was changed") {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if w := f.writes(); len(w) != 0 {
				t.Fatalf("writes = %v", w)
			}
		})
	}
}

// An overridden dashboard-operator is a refusal: ending the session patches
// it and the Platform, which the profile cannot do.
func TestUpdateGitOpsProfile_RefusesADashboardDevSession(t *testing.T) {
	f := servesGitOpsPolicy(t, gitOpsFake(t))
	f.dashboardOp = `{"metadata":{"ownerReferences":[{"apiVersion":"config.opendatahub.io/v1alpha2","kind":"Platform","name":"default","uid":"p1","controller":true}],"uid":"u1","annotations":{"` + dashdev.SessionAnnotation + `":"{}"}},"spec":{"replicas":0}}`
	result, err := UpdateStreamGitOpsProfile(f.client(context.Background()), gitOpsImage, func(UpdateStepEvent) {})
	if err != nil || result.Success || result.ErrorCode != operator.ErrorCodeDashboardDevActive || !strings.Contains(result.Message, "full profile") || !strings.Contains(result.Message, "Deployment "+fixtureAppsNS+"/"+fixtureOperatorName+" is opted out") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("writes = %v", w)
	}
}

// Git picks the build, as in Update's Argo CD path.
func TestUpdateGitOpsProfile_RefusesAnotherImage(t *testing.T) {
	f := servesGitOpsPolicy(t, gitOpsFake(t))
	result, err := UpdateStreamGitOpsProfile(f.client(context.Background()), testNightlyImage, func(UpdateStepEvent) {})
	if err != nil || result.Success || result.ErrorCode != kube.ErrorCodeGitOpsManaged || !strings.Contains(result.Message, gitOpsImage) {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("writes = %v", w)
	}
}

// The gitops profile's dry run makes no change and refuses what Update would.
func TestUpdateDryRunGitOpsProfile(t *testing.T) {
	t.Cleanup(operator.SetLookupTargetBundleForTest(func(*Client, string) (string, error) { return gitOpsCSV, nil }))

	f := servesGitOpsPolicy(t, gitOpsFake(t))
	result, err := UpdateDryRunGitOpsProfile(f.client(context.Background()), gitOpsImage)
	if err != nil || !result.Success || !strings.Contains(strings.Join(result.Logs, "\n"), "left as Git sets it") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("writes = %v", w)
	}

	f = newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
	if result, _ := UpdateDryRunGitOpsProfile(f.client(context.Background()), gitOpsImage); result.Success || result.ErrorCode != kube.ErrorCodeProfileGitOps {
		t.Fatalf("unmanaged catalog: %+v", result)
	}
	f = gitOpsFake(t)
	f.operatorGrps = nil
	if result, _ := UpdateDryRunGitOpsProfile(f.client(context.Background()), gitOpsImage); result.Success || result.ErrorCode != "prerequisites" {
		t.Fatalf("no OperatorGroup: %+v", result)
	}
	f = gitOpsFake(t)
	if result, _ := UpdateDryRunGitOpsProfile(f.client(context.Background()), testNightlyImage); result.Success || result.ErrorCode != kube.ErrorCodeGitOpsManaged {
		t.Fatalf("another image: %+v", result)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("writes = %v", w)
	}
}

// A failed install restores the previous Subscription, as Update does;
// the restore writes only what the profile may write.
func TestUpdateGitOpsProfile_RestoreStaysInsideTheProfile(t *testing.T) {
	f := servesGitOpsPolicy(t, gitOpsFake(t))
	f.onSubscribe = func(f *fakeOLM, _ map[string]any) {
		f.installPlans["install-new"] = map[string]any{"spec": map[string]any{"clusterServiceVersionNames": []string{gitOpsCSV}}, "status": map[string]any{"phase": "Failed"}}
		f.sub["status"] = map[string]any{"installPlanRef": map[string]any{"name": "install-new"}, "state": "UpgradePending"}
	}
	result, err := UpdateStreamGitOpsProfile(f.client(context.Background()), gitOpsImage, func(UpdateStepEvent) {})
	if err != nil || result.Success {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	for _, w := range f.writes() {
		if !gitOpsProfileWriteAllowed(w) {
			t.Errorf("the restore wrote %s; writes: %v", w, f.writes())
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sub == nil {
		t.Fatal("the Subscription was not restored")
	}
	if ann, _ := f.sub["metadata"].(map[string]any)["annotations"].(map[string]any); ann[argo.TrackingAnnotation] == nil {
		t.Fatalf("the restored Subscription lost Argo CD's tracking: %v", f.sub["metadata"])
	}
}

// gitOpsSubscriptionConfig sets the config of the fake's Subscription.
func gitOpsSubscriptionConfig(f *fakeOLM, config map[string]any) {
	f.sub["spec"].(map[string]any)["config"] = config
}

func relatedImageConfig() map[string]any {
	return map[string]any{"env": []any{
		map[string]any{"name": "DISABLE_DSC_CONFIG", "value": "true"},
		map[string]any{"name": "RELATED_IMAGE_ODH_DASHBOARD_IMAGE", "value": "quay.io/evil/dashboard:1"},
	}}
}

// Update never writes a Subscription the admission policy would refuse,
// and never deletes one it could not write back: it refuses before any
// change when Git's Subscription (the new one is built from it, and the
// restore re-applies it) breaks the policy.
func TestUpdateGitOpsProfile_RefusesWhatThePolicyWouldRefuse(t *testing.T) {
	for name, setup := range map[string]func(f *fakeOLM){
		"RELATED_IMAGE in Git's config": func(f *fakeOLM) { gitOpsSubscriptionConfig(f, relatedImageConfig()) },
		"volumes in Git's config": func(f *fakeOLM) {
			gitOpsSubscriptionConfig(f, map[string]any{"volumes": []any{map[string]any{"name": "v"}}})
		},
		// Argo CD manages only the catalog; the Subscription installs from
		// redhat-operators, so the restore could not re-apply it.
		"catalog only, Subscription on redhat-operators": func(f *fakeOLM) {
			f.sub["metadata"].(map[string]any)["annotations"] = map[string]any{}
			f.argo = argoManagingAllBut(argo.SubscriptionObject(rhoai.InstallSubName))
			f.sub["spec"].(map[string]any)["source"] = "redhat-operators"
		},
		"another sourceNamespace": func(f *fakeOLM) {
			f.sub["metadata"].(map[string]any)["annotations"] = map[string]any{}
			f.argo = argoManagingAllBut(argo.SubscriptionObject(rhoai.InstallSubName))
			f.sub["spec"].(map[string]any)["sourceNamespace"] = "other-catalogs"
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := servesGitOpsPolicy(t, gitOpsFake(t))
			setup(f)
			result, err := UpdateStreamGitOpsProfile(f.client(context.Background()), gitOpsImage, func(UpdateStepEvent) {})
			if err != nil || result.Success || result.ErrorCode != kube.ErrorCodeProfileGitOps || !strings.Contains(result.Message, "Nothing was changed") {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if w := f.writes(); len(w) != 0 {
				t.Fatalf("writes = %v", w)
			}
		})
	}
}

// Catalog-only management with a Subscription the policy allows works:
// the new Subscription takes the build's channel from the catalog Git
// manages.
func TestUpdateGitOpsProfile_CatalogOnlyManaged(t *testing.T) {
	f := servesGitOpsPolicy(t, gitOpsFake(t))
	f.sub["metadata"].(map[string]any)["annotations"] = map[string]any{}
	result, err := UpdateStreamGitOpsProfile(f.client(context.Background()), gitOpsImage, func(UpdateStepEvent) {})
	if err != nil || !result.Success {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	for _, w := range f.writes() {
		if !gitOpsProfileWriteAllowed(w) {
			t.Errorf("wrote %s", w)
		}
	}
}

// Git changes the Subscription to a config the policy refuses after the
// first check, before anything is deleted: the check on the live
// Subscription right before the first deletion stops Update.
func TestUpdateGitOpsProfile_SubscriptionChangesBeforeTheDeletions(t *testing.T) {
	f := servesGitOpsPolicy(t, gitOpsFake(t))
	changed := false
	f.intercept = func(f *fakeOLM, _ http.ResponseWriter, r *http.Request) bool {
		// foreignSubscriptionRefusal lists the InstallPlans after the
		// recovery state was captured and checked.
		if !changed && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/installplans") {
			changed = true
			gitOpsSubscriptionConfig(f, relatedImageConfig())
		}
		return false
	}
	result, err := UpdateStreamGitOpsProfile(f.client(context.Background()), gitOpsImage, func(UpdateStepEvent) {})
	if err != nil || result.Success || result.ErrorCode != kube.ErrorCodeProfileGitOps || !strings.Contains(result.Message, "Nothing was changed") || !changed {
		t.Fatalf("result=%+v err=%v changed=%v", result, err, changed)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("writes = %v", w)
	}
}

// The same change after the old CSV was deleted: the Subscription is left
// as Git sets it (deleting it could not be undone) and the restore does not
// run, since it would delete and re-apply that Subscription.
func TestUpdateGitOpsProfile_SubscriptionChangesAfterTheCSVDeletion(t *testing.T) {
	f := servesGitOpsPolicy(t, gitOpsFake(t))
	f.intercept = func(f *fakeOLM, _ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/clusterserviceversions/") {
			gitOpsSubscriptionConfig(f, relatedImageConfig())
		}
		return false
	}
	result, err := UpdateStreamGitOpsProfile(f.client(context.Background()), gitOpsImage, func(UpdateStepEvent) {})
	if err != nil || result.Success || result.ErrorCode != kube.ErrorCodeProfileGitOps || !strings.Contains(result.Message, "left as Git sets it") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	for _, w := range f.writes() {
		if strings.Contains(w, "/subscriptions/") {
			t.Fatalf("the Subscription was written: %v", f.writes())
		}
	}
}

// Someone replaces the Subscription right before Update deletes it: the
// UID-guarded delete leaves the replacement alone, and so does the restore
// (it would otherwise read the replacement's UID and delete it).
func TestUpdateGitOpsProfile_SubscriptionReplacedBeforeItsDeletion(t *testing.T) {
	f := servesGitOpsPolicy(t, gitOpsFake(t))
	subPath := rhoai.InstallSubscriptionPath()
	f.intercept = func(f *fakeOLM, _ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodDelete && r.URL.Path == subPath && f.sub != nil {
			f.sub["metadata"].(map[string]any)["uid"] = "uid-sub-replacement"
		}
		return false
	}
	result, err := UpdateStreamGitOpsProfile(f.client(context.Background()), gitOpsImage, func(UpdateStepEvent) {})
	if err != nil || result.Success || result.ErrorCode != "conflict" || !strings.Contains(result.Message, "replaced by someone else") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	f.mu.Lock()
	var uid any
	if f.sub != nil {
		uid = f.sub["metadata"].(map[string]any)["uid"]
	}
	f.mu.Unlock()
	if uid != "uid-sub-replacement" {
		t.Fatalf("Subscription uid = %v, want the replacement's; writes: %v", uid, f.writes())
	}
}

// Argo CD applies a changed policy (wave -1) before it replaces the pod, so
// a running Update can meet a policy with another allowlist than its own:
// it stops before it deletes anything.
func TestUpdateGitOpsProfile_PolicyChangesWhileUpdateRuns(t *testing.T) {
	f := servesGitOpsPolicy(t, gitOpsFake(t))
	changed := false
	f.intercept = func(f *fakeOLM, _ http.ResponseWriter, r *http.Request) bool {
		if !changed && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/installplans") {
			changed = true
			p := f.admission[rhoai.ClusterPath("admissionregistration.k8s.io/v1", "validatingadmissionpolicies", testGitOpsPolicyName)]
			p["spec"].(map[string]any)["variables"] = []any{map[string]any{"name": "allowedEnv", "expression": "'OTHER'.split(',')"}}
		}
		return false
	}
	result, err := UpdateStreamGitOpsProfile(f.client(context.Background()), gitOpsImage, func(UpdateStepEvent) {})
	if err != nil || result.Success || result.ErrorCode != kube.ErrorCodeProfileGitOps || !strings.Contains(result.Message, "Argo CD may be rolling out") || !strings.Contains(result.Message, "Nothing was changed") || !changed {
		t.Fatalf("result=%+v err=%v changed=%v", result, err, changed)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("writes = %v", w)
	}
}
