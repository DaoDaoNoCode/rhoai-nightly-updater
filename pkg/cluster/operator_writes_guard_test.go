package cluster

// rc.1: the operator writes are bound to the objects the operation checked
// (CSV deletes, the restore's Subscription and catalog writes): an object
// someone else put in place meanwhile is left as it is and reported.

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/operator"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// runOperatorOp runs Update, Install a different build (nightly) or Refresh.
func runOperatorOp(t *testing.T, op string, c *Client) *types.OperationResponse {
	t.Helper()
	var r *types.OperationResponse
	var err error
	switch op {
	case "update":
		r, err = operator.UpdateStream(c, testNightlyImage, func(UpdateStepEvent) {})
	case "reinstall":
		r, err = Reinstall(c, "nightly", testNightlyImage, "")
	case "refresh":
		r, err = RefreshOperator(c)
	default:
		t.Fatalf("unknown operation %s", op)
	}
	if err != nil || r == nil {
		t.Fatalf("%s: %+v, %v", op, r, err)
	}
	return r
}

// The installed CSV is deleted only while it is the one the operation
// checked (its UID recorded before the first change). One that another
// build replaced under the same name meanwhile is not deleted, by the
// operation nor by its restore, and the operation says so.
func TestOperationsDeleteOnlyTheCSVTheyChecked(t *testing.T) {
	const name = "rhods-operator.3.6.0"
	csvPath := rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "clusterserviceversions", rhoai.SubNS, name)
	for _, op := range []string{"update", "reinstall", "refresh"} {
		t.Run(op, func(t *testing.T) {
			f := newFakeOLM(t).installed(name, nil)
			replacement := ""
			f.intercept = func(f *fakeOLM, _ http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodDelete && r.URL.Path == csvPath && replacement == "" {
					// Another build of the version installed just before the delete.
					f.addCSV(name, "Succeeded")
					replacement = f.csvs[name]["metadata"].(map[string]any)["uid"].(string)
				}
				return false
			}
			r := runOperatorOp(t, op, f.client(context.Background()))
			if r.Success || r.ErrorCode != "conflict" || !strings.Contains(r.Message, "changed after the operation checked it") {
				t.Fatalf("result = %+v", r)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			csv, ok := f.csvs[name]
			if replacement == "" || !ok || csv["metadata"].(map[string]any)["uid"] != replacement {
				t.Fatalf("the replacement CSV %q was deleted: %v", replacement, f.csvs)
			}
		})
	}
}

// A CSV of the same name that appears after the operation's guarded
// DELETE, while it waits for OLM's finalizer to remove the deleted one
// (another Subscription installed it, for example an administrator's or an
// Argo CD sync's), is someone else's: the operation stops with a conflict,
// and neither it nor its restore deletes that CSV.
func TestOperationsKeepACSVThatAppearsAfterTheirDelete(t *testing.T) {
	const name = "rhods-operator.3.6.0"
	csvPath := rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "clusterserviceversions", rhoai.SubNS, name)
	for _, op := range []string{"update", "reinstall", "refresh"} {
		t.Run(op, func(t *testing.T) {
			f := newFakeOLM(t).installed(name, nil)
			f.stuckCSVs[name] = true // the DELETE leaves it to OLM's finalizer
			deleted, replacement := false, ""
			f.intercept = func(f *fakeOLM, _ http.ResponseWriter, r *http.Request) bool {
				switch {
				case r.Method == http.MethodDelete && r.URL.Path == csvPath && !deleted:
					deleted = true
				case r.Method == http.MethodGet && r.URL.Path == csvPath && deleted && replacement == "":
					// The finalizer finished, and another build of the
					// version was installed under the name before the
					// operation's next read.
					delete(f.stuckCSVs, name)
					f.addCSV(name, "Succeeded")
					replacement = f.csvs[name]["metadata"].(map[string]any)["uid"].(string)
				}
				return false
			}
			r := runOperatorOp(t, op, f.client(context.Background()))
			if r.Success || r.ErrorCode != "conflict" || !strings.Contains(r.Message, "appeared while") {
				t.Fatalf("result = %+v", r)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			csv, ok := f.csvs[name]
			if replacement == "" || !ok || csv["metadata"].(map[string]any)["uid"] != replacement || csv["metadata"].(map[string]any)["deletionTimestamp"] != nil {
				t.Fatalf("the replacement CSV %q was deleted: %v", replacement, f.csvs)
			}
		})
	}
}

// Update deletes the Subscription it checked when it replaces the catalog,
// and creates its own after the old CSV is gone. A Subscription someone
// else created in between (while the catalog is verified, or while the old
// CSV is deleted) is left as it is: Update's create fails with a conflict,
// and the restore neither deletes it nor the CSV it installed.
func TestUpdate_LeavesASubscriptionCreatedAfterItsDelete(t *testing.T) {
	for _, tc := range []struct {
		name string
		when func(r *http.Request) bool
	}{
		{"while the catalog is verified", func(r *http.Request) bool {
			return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/namespaces/"+rhoai.CatalogNS+"/catalogsources")
		}},
		{"while the old CSV is deleted", func(r *http.Request) bool {
			return r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/clusterserviceversions/rhods-operator.3.6.0")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
			f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
			f.intercept = func(f *fakeOLM, _ http.ResponseWriter, r *http.Request) bool {
				if f.sub == nil && tc.when(r) {
					f.sub = adminSubscription()
					f.addCSV("rhods-operator.3.5.0", "Succeeded") // installed for it
				}
				return false
			}
			r := runOperatorOp(t, "update", f.client(context.Background()))
			if r.Success || r.ErrorCode != "conflict" || !strings.Contains(r.Message, "created by someone else") {
				t.Fatalf("result = %+v", r)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			spec, _ := f.sub["spec"].(map[string]any)
			if f.sub == nil || f.sub["metadata"].(map[string]any)["uid"] != "admin-sub" || spec["channel"] != "stable" || spec["source"] != "redhat-operators" || spec["startingCSV"] != nil {
				t.Fatalf("the administrator's Subscription was deleted or overwritten: %v", f.sub)
			}
			if _, ok := f.csvs["rhods-operator.3.5.0"]; !ok {
				t.Fatalf("the CSV installed for the administrator's Subscription was deleted: %v", f.csvs)
			}
		})
	}
}

// The restore deletes a CSV that was not there before the operation (or
// holds the name with another UID) only when the operation created a
// Subscription that could have installed it. An operation that failed
// after it deleted the previous Subscription, and before it created its
// own, leaves a CSV that another Subscription installed meanwhile.
func TestRestore_KeepsACSVTheAttemptDidNotInstall(t *testing.T) {
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
	c := f.client(context.Background())
	r, err := operator.CaptureRecovery(c, rhoai.InstallSubName)
	if err != nil {
		t.Fatal(err)
	}
	r.SubscriptionChanged = true
	f.mu.Lock()
	f.sub = adminSubscription()
	f.addCSV("rhods-operator.3.5.0", "Succeeded") // the administrator's
	f.mu.Unlock()
	r.Restore(c, &types.OperationResponse{}, func(UpdateStepEvent) {})
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.csvs["rhods-operator.3.5.0"]; !ok {
		t.Fatalf("a CSV the attempt did not install was deleted: %v", f.csvs)
	}
}

// adminSubscription is a Subscription an administrator (or an Argo CD sync)
// creates, on the stable catalog.
func adminSubscription() map[string]any {
	return map[string]any{"metadata": map[string]any{"name": rhoai.InstallSubName, "uid": "admin-sub", "resourceVersion": "a1"},
		"spec": map[string]any{"channel": "stable", "source": "redhat-operators", "sourceNamespace": rhoai.CatalogNS, "name": rhoai.InstallSubName}}
}

// The restore puts the previous Subscription back only where it deleted
// one and none is there now. A Subscription someone created after the
// restore deleted the attempt's (while it waits for the attempt's CSVs to
// go), or right before its write, is left as it is and reported: its
// channel and source are not overwritten with the previous spec.
func TestRestore_LeavesASubscriptionCreatedWhileItRan(t *testing.T) {
	for _, tc := range []struct {
		name string
		// when: the request just before which the administrator creates it.
		when func(r *http.Request) bool
	}{
		{"during the CSV deletion", func(r *http.Request) bool {
			return r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/rhods-operator.3.6.1")
		}},
		{"right before the restore's write", func(r *http.Request) bool {
			return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/namespaces/"+rhoai.SubNS+"/subscriptions") ||
				r.Method == http.MethodPatch && r.URL.Path == rhoai.InstallSubscriptionPath()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeOLM(t).installed("rhods-operator.3.6.0", map[string]any{"channel": "fast"})
			c := f.client(context.Background())
			r, err := operator.CaptureRecovery(c, rhoai.InstallSubName)
			if err != nil {
				t.Fatal(err)
			}
			r.SubscriptionChanged = true
			r.AttemptSubscriptionUID = "uid-sub-installed" // the attempt's Subscription installed the new CSV
			f.mu.Lock()
			f.addCSV("rhods-operator.3.6.1", "Failed") // the attempt's
			f.intercept = func(f *fakeOLM, _ http.ResponseWriter, req *http.Request) bool {
				if f.sub == nil && tc.when(req) {
					f.sub = adminSubscription()
				}
				return false
			}
			f.mu.Unlock()
			result := &types.OperationResponse{}
			emit, events := eventsRecorder()
			r.Restore(c, result, emit)
			f.mu.Lock()
			defer f.mu.Unlock()
			spec, _ := f.sub["spec"].(map[string]any)
			if f.sub == nil || f.sub["metadata"].(map[string]any)["uid"] != "admin-sub" || spec["channel"] != "stable" || spec["source"] != "redhat-operators" {
				t.Fatalf("the administrator's Subscription was deleted or overwritten: %v", f.sub)
			}
			if lastStatus(events(), operator.RestoreStepName) != "failed" || !strings.Contains(result.Message, "was left as it is and the previous one was not put back") {
				t.Fatalf("events=%v message=%q", events(), result.Message)
			}
		})
	}
}

// With no Subscription in place the restore creates the previous one; a
// create, so it can never land on someone else's.
func TestRestore_CreatesThePreviousSubscription(t *testing.T) {
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", map[string]any{"channel": "fast"})
	c := f.client(context.Background())
	r, err := operator.CaptureRecovery(c, rhoai.InstallSubName)
	if err != nil {
		t.Fatal(err)
	}
	r.SubscriptionChanged = true
	result := &types.OperationResponse{}
	emit, events := eventsRecorder()
	r.Restore(c, result, emit)
	if lastStatus(events(), operator.RestoreStepName) != "success" {
		t.Fatalf("events=%v message=%q", events(), result.Message)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sub == nil || f.sub["spec"].(map[string]any)["channel"] != "fast" || f.sub["metadata"].(map[string]any)["uid"] == "uid-sub-installed" {
		t.Fatalf("the previous Subscription was not created again: %v", f.sub)
	}
	created := false
	for _, req := range f.requests {
		created = created || req.Method == http.MethodPost && strings.HasSuffix(req.Path, "/namespaces/"+rhoai.SubNS+"/subscriptions")
	}
	if !created {
		t.Fatal("the Subscription was not restored with a create")
	}
}

// The catalog an operation deleted (Install a different build) is put back
// only when there is none: one someone created meanwhile, before the
// restore's read or right before its write, is left as it is and
// reported, not written over with the previous image.
func TestRestore_LeavesACatalogCreatedAfterTheOperationDeletedIt(t *testing.T) {
	adminCatalog := func() map[string]any {
		return map[string]any{"metadata": map[string]any{"name": rhoai.CatalogName, "uid": "admin-catalog"}, "spec": map[string]any{"image": "quay.io/example/admin-catalog:1"}}
	}
	catalogs := rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "catalogsources", rhoai.CatalogNS, "")
	for _, tc := range []struct {
		name   string
		before func(f *fakeOLM)
		when   func(r *http.Request) bool
		want   string
	}{
		{"before the restore", func(f *fakeOLM) { f.catalog = adminCatalog() }, nil, "was created by someone else after this operation removed it"},
		{"right before the restore's write", func(f *fakeOLM) { f.catalog = nil }, func(r *http.Request) bool {
			return r.Method == http.MethodPost && r.URL.Path == catalogs || r.Method == http.MethodPatch && r.URL.Path == catalogs+"/"+rhoai.CatalogName
		}, "was created by someone else while the restore ran"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
			c := f.client(context.Background())
			r, err := operator.CaptureRecovery(c, rhoai.InstallSubName)
			if err != nil {
				t.Fatal(err)
			}
			r.NoteCatalogChanged() // the operation deleted the catalog
			f.mu.Lock()
			tc.before(f)
			f.intercept = func(f *fakeOLM, _ http.ResponseWriter, req *http.Request) bool {
				if tc.when != nil && f.catalog == nil && tc.when(req) {
					f.catalog = adminCatalog()
				}
				return false
			}
			f.mu.Unlock()
			result := &types.OperationResponse{}
			emit, events := eventsRecorder()
			r.Restore(c, result, emit)
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.catalog == nil || f.catalog["metadata"].(map[string]any)["uid"] != "admin-catalog" || f.catalog["spec"].(map[string]any)["image"] != "quay.io/example/admin-catalog:1" {
				t.Fatalf("the catalog created meanwhile was written over: %v", f.catalog)
			}
			if lastStatus(events(), operator.RestoreStepName) != "failed" || !strings.Contains(result.Message, tc.want) {
				t.Fatalf("events=%v message=%q", events(), result.Message)
			}
		})
	}
	t.Run("none there: created again", func(t *testing.T) {
		f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
		c := f.client(context.Background())
		r, _ := operator.CaptureRecovery(c, rhoai.InstallSubName)
		r.NoteCatalogChanged()
		f.mu.Lock()
		f.catalog = nil
		f.mu.Unlock()
		result := &types.OperationResponse{}
		emit, events := eventsRecorder()
		r.Restore(c, result, emit)
		f.mu.Lock()
		defer f.mu.Unlock()
		if lastStatus(events(), operator.RestoreStepName) != "success" || f.catalog == nil || f.catalog["spec"].(map[string]any)["image"] != "quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.6@sha256:old" {
			t.Fatalf("events=%v catalog=%v", events(), f.catalog)
		}
	})
}

// When the restore could not delete the Subscription it was to delete, the
// previous spec is applied to that very object: the apply carries its uid
// and resourceVersion, so it never creates and never lands on a changed one.
func TestRestore_AppliesToTheSubscriptionItCouldNotDelete(t *testing.T) {
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", map[string]any{"channel": "fast"})
	c := f.client(context.Background())
	r, err := operator.CaptureRecovery(c, rhoai.InstallSubName)
	if err != nil {
		t.Fatal(err)
	}
	r.SubscriptionChanged = true
	f.mu.Lock()
	f.failDelete[rhoai.InstallSubscriptionPath()] = 1
	f.mu.Unlock()
	result := &types.OperationResponse{}
	emit, _ := eventsRecorder()
	r.Restore(c, result, emit)
	f.mu.Lock()
	defer f.mu.Unlock()
	var applied map[string]any
	for _, req := range f.requests {
		if req.Method == http.MethodPatch && req.Path == rhoai.InstallSubscriptionPath() {
			applied, _ = req.Body["metadata"].(map[string]any)
		}
	}
	if applied["uid"] != "uid-sub-installed" || applied["resourceVersion"] == nil || f.sub["metadata"].(map[string]any)["uid"] != "uid-sub-installed" {
		t.Fatalf("apply metadata %v, Subscription %v", applied, f.sub)
	}
	if !strings.Contains(result.Message, "delete the new Subscription") {
		t.Fatalf("the failed delete is not reported: %q", result.Message)
	}
}

// Update deletes the Subscription and the nightly catalog only while they
// are the objects it recorded before its first change (UID preconditions,
// as the CSV deletes). A Subscription or catalog someone else put in place
// meanwhile is not deleted: the API server answers 409, and Update stops
// with a conflict that says so.
func TestUpdateDeletesOnlyTheSubscriptionAndCatalogItChecked(t *testing.T) {
	catalogPath := rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "catalogsources", rhoai.CatalogNS, rhoai.CatalogName)
	adminCatalog := map[string]any{"metadata": map[string]any{"name": rhoai.CatalogName, "uid": "admin-catalog"}, "spec": map[string]any{"image": "quay.io/example/admin-catalog:1"}}
	for _, tc := range []struct {
		name    string
		replace func(f *fakeOLM, r *http.Request) bool
		check   func(t *testing.T, f *fakeOLM)
		want    string
	}{
		{"the Subscription", func(f *fakeOLM, r *http.Request) bool {
			if r.Method != http.MethodDelete || r.URL.Path != rhoai.InstallSubscriptionPath() {
				return false
			}
			f.sub = adminSubscription()
			return true
		}, func(t *testing.T, f *fakeOLM) {
			if f.sub == nil || f.sub["metadata"].(map[string]any)["uid"] != "admin-sub" || f.sub["spec"].(map[string]any)["source"] != "redhat-operators" {
				t.Fatalf("the replacement Subscription was deleted or overwritten: %v", f.sub)
			}
		}, "The Subscription was replaced by someone else while Update ran"},
		{"the catalog", func(f *fakeOLM, r *http.Request) bool {
			if r.Method != http.MethodDelete || r.URL.Path != catalogPath {
				return false
			}
			f.catalog = adminCatalog
			return true
		}, func(t *testing.T, f *fakeOLM) {
			if f.catalog == nil || f.catalog["metadata"].(map[string]any)["uid"] != "admin-catalog" || f.catalog["spec"].(map[string]any)["image"] != "quay.io/example/admin-catalog:1" {
				t.Fatalf("the replacement catalog was deleted or overwritten: %v", f.catalog)
			}
		}, "was replaced by someone else after Update checked it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
			replaced := false
			f.intercept = func(f *fakeOLM, _ http.ResponseWriter, r *http.Request) bool {
				if !replaced {
					// Put in place just before the delete, which the fake
					// then serves as the API server does.
					replaced = tc.replace(f, r)
				}
				return false
			}
			r := runOperatorOp(t, "update", f.client(context.Background()))
			if !replaced {
				t.Fatal("the operation never deleted it")
			}
			if r.Success || r.ErrorCode != "conflict" || !strings.Contains(r.Message, tc.want) {
				t.Fatalf("result = %+v", r)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			tc.check(t, f)
		})
	}
}

// Update deletes the old InstallPlan only while it is the plan the
// Subscription recorded before the first change referenced (a UID
// precondition, as for the CSV). A plan someone else created under that
// name meanwhile is not deleted: the API server answers 409, the plan is
// left in place and the log says so. The plan's delete only tidies up, so
// Update goes on; under GitOps as well.
func TestUpdateDeletesOnlyTheInstallPlanItChecked(t *testing.T) {
	ipPath := rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "installplans", rhoai.SubNS, "install-old")
	for name, fake := range map[string]func(t *testing.T) *fakeOLM{
		"update": func(t *testing.T) *fakeOLM {
			f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
			f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
			return f
		},
		"update under GitOps": gitOpsFake,
	} {
		t.Run(name, func(t *testing.T) {
			f := fake(t)
			image := testNightlyImage
			if name == "update under GitOps" {
				image = gitOpsImage
			}
			replaced := false
			f.intercept = func(f *fakeOLM, _ http.ResponseWriter, r *http.Request) bool {
				if !replaced && r.Method == http.MethodDelete && r.URL.Path == ipPath {
					// Put in place just before the delete, which the fake
					// then serves as the API server does.
					f.installPlans["install-old"] = map[string]any{"metadata": map[string]any{"name": "install-old", "uid": "admin-plan"},
						"spec": map[string]any{"clusterServiceVersionNames": []string{"example-operator.v1"}}, "status": map[string]any{"phase": "RequiresApproval"}}
					replaced = true
				}
				return false
			}
			r, err := operator.UpdateStream(f.client(context.Background()), image, func(UpdateStepEvent) {})
			if err != nil || !replaced {
				t.Fatalf("err=%v, delete reached=%v", err, replaced)
			}
			if !r.Success || !slices.ContainsFunc(r.Logs, func(l string) bool { return strings.Contains(l, "InstallPlan install-old was replaced") }) {
				t.Fatalf("result = %+v", r)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if ip := f.installPlans["install-old"]; ip == nil || ip["metadata"].(map[string]any)["uid"] != "admin-plan" {
				t.Fatalf("the replacement InstallPlan was deleted: %v", ip)
			}
		})
	}
}

// Without the replacement, the plan the Subscription referenced is deleted.
func TestUpdateDeletesTheInstallPlanItChecked(t *testing.T) {
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
	f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
	r, err := operator.UpdateStream(f.client(context.Background()), testNightlyImage, func(UpdateStepEvent) {})
	if err != nil || !r.Success || !slices.Contains(r.Logs, "OK: InstallPlan install-old deleted") {
		t.Fatalf("result = %+v err=%v", r, err)
	}
	if _, ok := f.installPlans["install-old"]; ok {
		t.Fatal("the old InstallPlan was not deleted")
	}
}

// With no nightly catalog recorded before the first change, Update creates
// it with a create-only POST, as the restore does: a catalog someone else
// created under that name meanwhile is not taken over by a forced apply.
// The API server answers 409, Update stops with a conflict that says so,
// and the restore leaves that catalog as it is.
func TestUpdateCreatesTheCatalogOnlyWhenNoneAppeared(t *testing.T) {
	catalogPath := rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "catalogsources", rhoai.CatalogNS, rhoai.CatalogName)
	adminCatalog := map[string]any{"metadata": map[string]any{"name": rhoai.CatalogName, "uid": "admin-catalog"}, "spec": map[string]any{"image": "quay.io/example/admin-catalog:1"}}
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
	f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
	f.catalog = nil
	replaced := false
	f.intercept = func(f *fakeOLM, _ http.ResponseWriter, r *http.Request) bool {
		write := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/catalogsources") ||
			r.Method == http.MethodPatch && r.URL.Path == catalogPath && r.URL.Query().Get("dryRun") == ""
		if !replaced && write {
			// Created just before Update's write, which the fake then
			// serves as the API server does.
			f.catalog = adminCatalog
			replaced = true
		}
		return false
	}
	r := runOperatorOp(t, "update", f.client(context.Background()))
	if !replaced {
		t.Fatal("Update never wrote the catalog")
	}
	if r.Success || r.ErrorCode != "conflict" || !strings.Contains(r.Message, "was created by someone else while Update ran") {
		t.Fatalf("result = %+v", r)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.catalog == nil || f.catalog["metadata"].(map[string]any)["uid"] != "admin-catalog" || f.catalog["spec"].(map[string]any)["image"] != "quay.io/example/admin-catalog:1" {
		t.Fatalf("the catalog created meanwhile was taken over or deleted: %v", f.catalog)
	}
}

// With no catalog in the way, Update creates the nightly catalog.
func TestUpdateCreatesTheCatalogWhenNoneWasRecorded(t *testing.T) {
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
	f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
	f.catalog = nil
	r := runOperatorOp(t, "update", f.client(context.Background()))
	if !r.Success {
		t.Fatalf("result = %+v", r)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.catalog == nil || f.catalog["spec"].(map[string]any)["image"] != testNightlyImage {
		t.Fatalf("catalog = %v", f.catalog)
	}
}

// After Update deletes the recorded catalog (bound to its UID), it creates
// the new one with a create-only POST too: a catalog someone else created
// between the delete and the write is not taken over by an apply. The API
// server answers 409, Update stops with a conflict that says so, and the
// restore leaves that catalog as it is.
func TestUpdateDoesNotTakeOverACatalogCreatedAfterItsDelete(t *testing.T) {
	catalogPath := rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "catalogsources", rhoai.CatalogNS, rhoai.CatalogName)
	adminCatalog := map[string]any{"metadata": map[string]any{"name": rhoai.CatalogName, "uid": "admin-catalog"}, "spec": map[string]any{"image": "quay.io/example/admin-catalog:1"}}
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
	f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
	deleted, replaced := false, false
	f.intercept = func(f *fakeOLM, _ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodDelete && r.URL.Path == catalogPath {
			deleted = true
		}
		write := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/catalogsources") ||
			r.Method == http.MethodPatch && r.URL.Path == catalogPath && r.URL.Query().Get("dryRun") == ""
		if deleted && !replaced && write {
			// Created after the delete, just before Update's write, which
			// the fake then serves as the API server does.
			f.catalog = adminCatalog
			replaced = true
		}
		return false
	}
	r := runOperatorOp(t, "update", f.client(context.Background()))
	if !replaced {
		t.Fatal("Update never deleted and wrote the catalog")
	}
	if r.Success || r.ErrorCode != "conflict" || !strings.Contains(r.Message, "was created by someone else while Update ran") {
		t.Fatalf("result = %+v", r)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.catalog == nil || f.catalog["metadata"].(map[string]any)["uid"] != "admin-catalog" || f.catalog["spec"].(map[string]any)["image"] != "quay.io/example/admin-catalog:1" {
		t.Fatalf("the catalog created meanwhile was taken over or deleted: %v", f.catalog)
	}
}
