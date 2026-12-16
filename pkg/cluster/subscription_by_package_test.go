package cluster

// RHOAI's Subscription is found by its package, not by its name. Clusters
// installed by Jenkins / ods-ci name it rhoai-operator-dev (ods-ci
// ods_ci/tasks/Resources/RHODS_OLM/pre-tasks/oc_is_operator_installed.robot,
// subscription=rhoai-operator-dev); a fresh install by this tool names it
// rhods-operator. Two Subscriptions of the package are shown plainly, and
// every operation that changes the Subscription refuses before its first
// write.

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/operator"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

const jenkinsSubName = "rhoai-operator-dev"

// jenkinsInstalled is a running rhods-operator.3.6.0 whose Subscription is
// named as ods-ci names it (ods-ci
// ods_ci/tests/Resources/Files/operatorV2/operatorgroup_template.yaml).
func jenkinsInstalled(t *testing.T) *fakeOLM {
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
	f.sub["metadata"].(map[string]any)["name"] = jenkinsSubName
	return f
}

// packageSubscription is another Subscription of RHOAI's package, named name.
func packageSubscription(name string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"name": name, "uid": "uid-" + name},
		"spec":     map[string]any{"name": "rhods-operator", "source": "redhat-operators", "sourceNamespace": "openshift-marketplace", "channel": "fast-3.x"},
		"status":   map[string]any{"state": "AtLatestKnown"},
	}
}

// unrelatedSubscription is a Subscription of another package in RHOAI's
// namespace; it is never RHOAI's, whatever its name.
func unrelatedSubscription(name string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"name": name, "uid": "uid-" + name},
		"spec":     map[string]any{"name": "some-other-operator", "source": "redhat-operators", "sourceNamespace": "openshift-marketplace", "channel": "stable"},
	}
}

// subscriptionWrites are the writes of the Subscriptions in RHOAI's namespace.
func subscriptionWrites(f *fakeOLM) []string {
	var out []string
	for _, w := range f.writes() {
		if strings.Contains(w, "/namespaces/redhat-ods-operator/subscriptions") {
			out = append(out, w)
		}
	}
	return out
}

func subscriptionJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestStatus_FindsTheSubscriptionByPackage(t *testing.T) {
	f := jenkinsInstalled(t)
	f.otherSubs = []map[string]any{unrelatedSubscription("rhods-operator-helper")}
	st, err := GetStatus(f.client(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	sub := st.Subscription
	if sub.Name != jenkinsSubName || sub.Source != "rhoai-catalog-dev" || sub.Channel != "stable-3.x" || sub.State != "AtLatestKnown" || sub.Namespace != "redhat-ods-operator" {
		t.Fatalf("subscription = %s", subscriptionJSON(t, sub))
	}
	if st.CSV.Name != "rhods-operator.3.6.0" || st.CSV.Phase != "Succeeded" {
		t.Fatalf("csv = %+v", st.CSV)
	}
	if strings.Contains(subscriptionJSON(t, sub), "conflicting") {
		t.Fatalf("one Subscription of the package is no conflict: %s", subscriptionJSON(t, sub))
	}
}

func TestStatus_ShowsTwoSubscriptionsOfThePackage(t *testing.T) {
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
	f.otherSubs = []map[string]any{packageSubscription(jenkinsSubName), unrelatedSubscription("other")}
	st, err := GetStatus(f.client(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	got := subscriptionJSON(t, st.Subscription)
	if !strings.Contains(got, `"conflicting":["rhoai-operator-dev","rhods-operator"]`) {
		t.Fatalf("subscription = %s, want both Subscriptions of the package named", got)
	}
	// Neither one is presented as the operator's Subscription.
	if st.Subscription.Name != "" || st.Subscription.Source != "" || st.Subscription.Channel != "" {
		t.Fatalf("subscription = %s", got)
	}
}

func TestStatus_NoSubscriptionIsUnchanged(t *testing.T) {
	f := newFakeOLM(t)
	f.otherSubs = []map[string]any{unrelatedSubscription("rhods-operator")}
	st, err := GetStatus(f.client(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	if st.Subscription.State != "Not Installed" || st.Subscription.Name != "" || st.Subscription.Source != "" || st.Subscription.Namespace != "redhat-ods-operator" {
		t.Fatalf("subscription = %s", subscriptionJSON(t, st.Subscription))
	}
}

func checkByName(r *DiagnosticsResponse, name string) string {
	for _, c := range r.Checks {
		if c.Name == name {
			return c.Status + ": " + c.Detail
		}
	}
	return ""
}

func TestDiagnostics_FindsTheSubscriptionByPackage(t *testing.T) {
	f := jenkinsInstalled(t)
	r, err := RunDiagnostics(f.client(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	if p := findProblem(r, "subscription-missing"); p != nil {
		t.Fatalf("the Subscription found by its package is reported missing: %+v", *p)
	}
	if got := checkByName(r, "Subscription health"); !strings.HasPrefix(got, "pass: ") {
		t.Fatalf("Subscription health = %q", got)
	}

	// The commands name the Subscription the cluster has.
	f.mu.Lock()
	f.sub["status"] = map[string]any{"state": "UpgradePending", "lastUpdated": "2020-01-01T00:00:00Z",
		"conditions": []any{map[string]any{"type": "ResolutionFailed", "status": "True", "reason": "ConstraintsNotSatisfiable", "message": "no operators found", "lastTransitionTime": "2020-01-01T00:00:00Z"}}}
	f.mu.Unlock()
	r, err = RunDiagnostics(f.client(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	p := findProblem(r, "subscription-resolutionfailed")
	if p == nil || !strings.Contains(p.TechnicalCmd, "oc get subscription rhoai-operator-dev -n redhat-ods-operator") || !strings.Contains(p.Description, "Subscription rhoai-operator-dev ") {
		t.Fatalf("problem = %+v", p)
	}
	if p := findProblem(r, "subscription-upgrade-pending"); p == nil || !strings.Contains(p.TechnicalCmd, "subscription rhoai-operator-dev ") {
		t.Fatalf("upgrade pending problem = %+v", p)
	}
}

func TestDiagnostics_TwoSubscriptionsOfThePackage(t *testing.T) {
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
	f.otherSubs = []map[string]any{packageSubscription(jenkinsSubName)}
	r, err := RunDiagnostics(f.client(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	p := findProblem(r, "subscription-conflict")
	if p == nil || p.Severity != "critical" || !strings.Contains(p.Description, "rhoai-operator-dev and rhods-operator") {
		t.Fatalf("problem = %+v (checks %+v)", p, r.Checks)
	}
	if got := checkByName(r, "Subscription health"); !strings.HasPrefix(got, "fail: ") {
		t.Fatalf("Subscription health = %q", got)
	}
}

func TestUpdate_KeepsTheSubscriptionsName(t *testing.T) {
	f := jenkinsInstalled(t)
	f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
	result, err := operator.UpdateStream(f.client(context.Background()), testNightlyImage, func(UpdateStepEvent) {})
	if err != nil || !result.Success {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	want := []string{
		"DELETE /apis/operators.coreos.com/v1alpha1/namespaces/redhat-ods-operator/subscriptions/rhoai-operator-dev",
		"POST /apis/operators.coreos.com/v1alpha1/namespaces/redhat-ods-operator/subscriptions",
	}
	if got := subscriptionWrites(f); !slices.Equal(got, want) {
		t.Fatalf("Subscription writes = %v, want %v", got, want)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if nameOf(f.sub) != jenkinsSubName || len(f.otherSubs) != 0 {
		t.Fatalf("Subscriptions after Update: %v and %v", f.sub["metadata"], f.otherSubs)
	}
	if spec, _ := f.sub["spec"].(map[string]any); spec["name"] != "rhods-operator" || spec["source"] != "rhoai-catalog-dev" {
		t.Fatalf("spec = %v", spec)
	}
}

func TestUpdate_FreshInstallCreatesRhodsOperator(t *testing.T) {
	f := newFakeOLM(t)
	f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
	result, err := operator.UpdateStream(f.client(context.Background()), testNightlyImage, func(UpdateStepEvent) {})
	if err != nil || !result.Success {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if nameOf(f.sub) != "rhods-operator" || len(f.otherSubs) != 0 {
		t.Fatalf("Subscriptions after the install: %v and %v", f.sub["metadata"], f.otherSubs)
	}
}

// Every operation that changes the Subscription refuses two of the package
// before it writes anything, and names both.
func TestOperations_RefuseTwoSubscriptionsOfThePackage(t *testing.T) {
	t.Setenv("STABLE_SOURCE", "redhat-operators")
	t.Setenv("STABLE_CHANNEL", "")
	for _, tc := range []struct {
		name string
		run  func(c *Client) (*types.OperationResponse, error)
	}{
		{"update", func(c *Client) (*types.OperationResponse, error) {
			return operator.UpdateStream(c, testNightlyImage, func(UpdateStepEvent) {})
		}},
		{"update dry run", func(c *Client) (*types.OperationResponse, error) { return Update(c, testNightlyImage, true) }},
		{"install nightly", func(c *Client) (*types.OperationResponse, error) {
			return Reinstall(c, "nightly", testNightlyImage, "")
		}},
		{"install stable", func(c *Client) (*types.OperationResponse, error) { return Reinstall(c, "stable", "", "") }},
		{"refresh", RefreshOperator},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
			f.csvs["rhods-operator.3.6.0"]["status"] = map[string]any{"phase": "Failed"}
			f.stableChans = `[{"name":"stable-3.x","currentCSV":"rhods-operator.3.6.0","currentCSVDesc":{"version":"3.6.0"}}]`
			f.otherSubs = []map[string]any{packageSubscription(jenkinsSubName)}
			f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
			result, err := tc.run(f.client(context.Background()))
			if err != nil || result == nil || result.Success {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if !strings.Contains(result.Message, "rhoai-operator-dev and rhods-operator") || !strings.Contains(result.Message, "Nothing was changed") {
				t.Fatalf("message = %q", result.Message)
			}
			if w := f.writes(); len(w) != 0 {
				t.Fatalf("writes before the refusal: %v", w)
			}
		})
	}
}

func TestReinstallAndRefresh_KeepTheSubscriptionsName(t *testing.T) {
	t.Setenv("STABLE_SOURCE", "redhat-operators")
	t.Setenv("STABLE_CHANNEL", "")
	path := "/apis/operators.coreos.com/v1alpha1/namespaces/redhat-ods-operator/subscriptions/rhoai-operator-dev"
	for _, tc := range []struct {
		name string
		run  func(c *Client) (*types.OperationResponse, error)
		want []string
	}{
		{"install stable", func(c *Client) (*types.OperationResponse, error) { return Reinstall(c, "stable", "", "") }, []string{"DELETE " + path, "PATCH " + path}},
		{"refresh", RefreshOperator, []string{"DELETE " + path, "PATCH " + path}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := jenkinsInstalled(t)
			f.csvs["rhods-operator.3.6.0"]["status"] = map[string]any{"phase": "Failed"}
			f.stableChans = `[{"name":"stable-3.x","currentCSV":"rhods-operator.3.6.0","currentCSVDesc":{"version":"3.6.0"}}]`
			f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
			result, err := tc.run(f.client(context.Background()))
			if err != nil || !result.Success {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if got := subscriptionWrites(f); !slices.Equal(got, tc.want) {
				t.Fatalf("Subscription writes = %v, want %v", got, tc.want)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if nameOf(f.sub) != jenkinsSubName || len(f.otherSubs) != 0 {
				t.Fatalf("Subscriptions after it: %v and %v", f.sub["metadata"], f.otherSubs)
			}
		})
	}
}

// A failed Update restores the Subscription under its own name.
func TestUpdate_RestoreKeepsTheSubscriptionsName(t *testing.T) {
	f := jenkinsInstalled(t)
	f.mu.Lock()
	f.sub["spec"].(map[string]any)["channel"] = "fast"
	f.mu.Unlock()
	f.channels = `[{"name":"stable-3.x","currentCSV":"rhods-operator.3.6.1"}]`
	f.onSubscribe = func(f *fakeOLM, spec map[string]any) {
		if spec["channel"] != "fast" {
			f.sub["status"] = map[string]any{"conditions": []any{cond("ResolutionFailed", "ConstraintsNotSatisfiable", "constraints not satisfiable")}}
		}
	}
	emit, events := eventsRecorder()
	result, err := operator.UpdateStream(f.client(context.Background()), testNightlyImage, emit)
	if err != nil || result.Success || result.ErrorCode != "resolution_failed" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if lastStatus(events(), operator.RestoreStepName) != "success" {
		t.Fatalf("restore: %v", events())
	}
	for _, w := range subscriptionWrites(f) {
		if strings.HasSuffix(w, "/subscriptions/rhods-operator") {
			t.Fatalf("a write addressed rhods-operator: %v", subscriptionWrites(f))
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if nameOf(f.sub) != jenkinsSubName || f.sub["spec"].(map[string]any)["channel"] != "fast" || len(f.otherSubs) != 0 {
		t.Fatalf("restored: %v %v, others %v", f.sub["metadata"], f.sub["spec"], f.otherSubs)
	}
}

// The ServiceAccount reads the Subscription through its list (it may get
// only rhods-operator by name): the status never reads another name.
func TestStatus_ReadsTheSubscriptionThroughTheList(t *testing.T) {
	f := jenkinsInstalled(t)
	if _, err := GetStatus(f.client(context.Background())); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	listed := false
	for _, r := range f.requests {
		if r.Method == "GET" && strings.HasSuffix(r.Path, "/subscriptions/"+jenkinsSubName) {
			t.Fatalf("the status read %s by name", r.Path)
		}
		listed = listed || r.Method == "GET" && r.Path == rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "subscriptions", "redhat-ods-operator", "")
	}
	if !listed {
		t.Fatal("the status did not list the Subscriptions")
	}
}
