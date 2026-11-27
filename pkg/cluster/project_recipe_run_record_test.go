package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// tProjectRun is a project recipe run in project (namespace UID uid) that
// ended at end (running when end is zero).
func tProjectRun(project, uid string, end time.Time) *types.RecipeRun {
	run := &types.RecipeRun{ID: "r-" + uid, OperationID: "op-" + uid, BootID: "boot", State: types.RecipeRunSucceeded,
		StartedAt: end.Add(-time.Minute).UTC().Format(time.RFC3339), FinishedAt: end.UTC().Format(time.RFC3339),
		ProjectRecipe: &types.ProjectRecipe{Project: project, ProjectUID: uid, Steps: []string{"workbench"}},
		Steps:         []types.RecipeRunStep{{ID: "workbench", Title: "Workbench", Status: types.RecipeStepSuccess}}}
	if end.IsZero() {
		run.State, run.FinishedAt = types.RecipeRunRunning, ""
		run.StartedAt = kube.Clock().Now().UTC().Format(time.RFC3339)
	}
	return run
}

// seedProjectRuns writes raw values under the operation ConfigMap's keys,
// and the namespaces of the projects that exist (name to UID).
func seedProjectRuns(t *testing.T, f *resourceFake, c *Client, values map[string]string, namespaces map[string]string) {
	t.Helper()
	if _, data := storedRecipeRunOrCreate(t, f, c); data != nil {
		f.mu.Lock()
		for k, v := range values {
			data[k] = v
		}
		f.mu.Unlock()
	}
	for name, uid := range namespaces {
		f.putJSON("/api/v1/namespaces/"+name, `{"metadata":{"name":"`+name+`","uid":"`+uid+`"}}`)
	}
}

// storedRecipeRunOrCreate makes the operation ConfigMap exist and returns
// its data map (the fake's own, to change under f.mu).
func storedRecipeRunOrCreate(t *testing.T, f *resourceFake, c *Client) (string, map[string]any) {
	t.Helper()
	if f.get(tOperationCM) == nil {
		if err := record.SaveRecipeRun(c, tRecipeRun("seed"), true); err != nil {
			t.Fatal(err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cm := f.objects[fakeKey{gv: "v1", ns: "rhoai-nightly-updater", plural: "configmaps", name: "rhoai-nightly-updater-operation"}]
	return "", cm["data"].(map[string]any)
}

func projectRunKeys(t *testing.T, f *resourceFake) []string {
	t.Helper()
	_, data := storedRecipeRun(t, f)
	var keys []string
	for k := range data {
		if strings.HasPrefix(k, record.ProjectRecipeRunPrefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

func encodeRun(t *testing.T, run *types.RecipeRun) string {
	t.Helper()
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A run that starts prunes, in its own write, the records older than 7
// days, those whose project is gone or is another project now (another
// UID), and those it cannot parse; it keeps the others, and a project
// whose read fails.
func TestProjectRecipeRunRecord_Prune(t *testing.T) {
	t.Setenv("NAMESPACE", "rhoai-nightly-updater")
	f, c := newResourceFake(t)
	now := kube.Clock().Now()
	seedProjectRuns(t, f, c, map[string]string{
		record.ProjectRecipeRunKey("old"):   encodeRun(t, tProjectRun("p-old", "old", now.Add(-8*24*time.Hour))),
		record.ProjectRecipeRunKey("gone"):  encodeRun(t, tProjectRun("p-gone", "gone", now.Add(-time.Hour))),
		record.ProjectRecipeRunKey("moved"): encodeRun(t, tProjectRun("p-moved", "moved", now.Add(-time.Hour))),
		record.ProjectRecipeRunKey("bad"):   "not json",
		record.ProjectRecipeRunKey("kept"):  encodeRun(t, tProjectRun("p-kept", "kept", now.Add(-6*24*time.Hour))),
	}, map[string]string{"p-old": "old", "p-moved": "another-uid", "p-kept": "kept", "p-new": "new"})
	if err := record.SaveProjectRecipeRun(c, tProjectRun("p-new", "new", time.Time{}), true); err != nil {
		t.Fatal(err)
	}
	got := projectRunKeys(t, f)
	want := []string{record.ProjectRecipeRunKey("kept"), record.ProjectRecipeRunKey("new")}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("kept %v, want %v", got, want)
	}
	// The environment recipe's record and the other keys stay.
	if _, data := storedRecipeRun(t, f); data["recipeRun"] == nil {
		t.Fatal("the environment recipe record was removed")
	}
	run, err := record.ReadProjectRecipeRun(c, "new")
	if err != nil || run == nil || run.ProjectRecipe.Project != "p-new" {
		t.Fatalf("read back %v (%v)", run, err)
	}
}

// At most 32 records are kept: beyond, the run that starts removes the
// oldest that do not run; when all of them run it is refused.
func TestProjectRecipeRunRecord_Cap(t *testing.T) {
	t.Setenv("NAMESPACE", "rhoai-nightly-updater")
	f, c := newResourceFake(t)
	now := kube.Clock().Now()
	values, namespaces := map[string]string{}, map[string]string{"p-new": "new"}
	for i := range record.MaxProjectRecipeRuns {
		uid := fmt.Sprintf("u%02d", i)
		values[record.ProjectRecipeRunKey(uid)] = encodeRun(t, tProjectRun("p-"+uid, uid, now.Add(-time.Duration(i+1)*time.Hour)))
		namespaces["p-"+uid] = uid
	}
	seedProjectRuns(t, f, c, values, namespaces)
	if err := record.SaveProjectRecipeRun(c, tProjectRun("p-new", "new", time.Time{}), true); err != nil {
		t.Fatal(err)
	}
	got := projectRunKeys(t, f)
	if len(got) != record.MaxProjectRecipeRuns {
		t.Fatalf("%d records kept", len(got))
	}
	oldest := record.ProjectRecipeRunKey(fmt.Sprintf("u%02d", record.MaxProjectRecipeRuns-1))
	for _, k := range got {
		if k == oldest {
			t.Fatalf("the oldest record %s was kept", oldest)
		}
	}

	// Every other record is of a run that runs (a live lock of its own
	// operation): refused, nothing written.
	f2, c2 := newResourceFake(t)
	values, namespaces = runningProjectRuns(t, now, true)
	seedProjectRuns(t, f2, c2, values, namespaces)
	if err := record.SaveProjectRecipeRun(c2, tProjectRun("p-new", "new", time.Time{}), true); !errors.Is(err, record.ErrProjectRecipeRunsFull) {
		t.Fatalf("got %v", err)
	}
	if run, _ := record.ReadProjectRecipeRun(c2, "new"); run != nil {
		t.Fatal("a refused run was recorded")
	}
}

// A record is at most 8 KiB: long step messages are shortened.
func TestProjectRecipeRunRecord_Bounded(t *testing.T) {
	t.Setenv("NAMESPACE", "rhoai-nightly-updater")
	f, c := newResourceFake(t)
	f.putJSON("/api/v1/namespaces/p", `{"metadata":{"name":"p","uid":"u"}}`)
	run := tProjectRun("p", "u", time.Time{})
	for range 6 {
		run.Steps = append(run.Steps, types.RecipeRunStep{ID: "s", Status: types.RecipeStepFailed, Message: strings.Repeat("m", 3000)})
	}
	if err := record.SaveProjectRecipeRun(c, run, true); err != nil {
		t.Fatal(err)
	}
	_, data := storedRecipeRun(t, f)
	raw, _ := data[record.ProjectRecipeRunKey("u")].(string)
	if raw == "" || len(raw) > record.MaxProjectRecipeRunBytes {
		t.Fatalf("stored %d bytes", len(raw))
	}
	// A late write of another attempt does not overwrite it.
	other := tProjectRun("p", "u", time.Time{})
	other.OperationID = "op-other"
	if err := record.SaveProjectRecipeRun(c, other, false); !errors.Is(err, record.ErrRecipeRunReplaced) {
		t.Fatalf("got %v", err)
	}
}

// runningProjectRuns are MaxProjectRecipeRuns records that say running,
// each with its project's lock: live (a heartbeat now) or expired.
func runningProjectRuns(t *testing.T, now time.Time, live bool) (map[string]string, map[string]string) {
	t.Helper()
	values, namespaces := map[string]string{}, map[string]string{"p-new": "new"}
	beat := now
	if !live {
		beat = now.Add(-10 * record.LockTTL)
	}
	for i := range record.MaxProjectRecipeRuns {
		uid := fmt.Sprintf("u%02d", i)
		run := tProjectRun("p-"+uid, uid, time.Time{})
		run.StartedAt = now.Add(-time.Duration(i+1) * time.Minute).UTC().Format(time.RFC3339)
		values[record.ProjectRecipeRunKey(uid)] = encodeRun(t, run)
		lease, _ := json.Marshal(types.OperationLease{ID: run.OperationID, BootID: run.BootID, StartedAt: run.StartedAt, HeartbeatAt: beat.UTC().Format(time.RFC3339), ProjectUID: uid, Begun: true})
		values[record.ProjectLockKey(uid)] = string(lease)
		namespaces["p-"+uid] = uid
	}
	return values, namespaces
}

// A record that says running counts as running only while its own lock is
// live: with expired locks (interrupted runs) the oldest is removed at the
// cap.
func TestProjectRecipeRunRecord_ExpiredLocksDoNotProtect(t *testing.T) {
	t.Setenv("NAMESPACE", "rhoai-nightly-updater")
	f, c := newResourceFake(t)
	values, namespaces := runningProjectRuns(t, kube.Clock().Now(), false)
	seedProjectRuns(t, f, c, values, namespaces)
	if err := record.SaveProjectRecipeRun(c, tProjectRun("p-new", "new", time.Time{}), true); err != nil {
		t.Fatal(err)
	}
	got := projectRunKeys(t, f)
	oldest := record.ProjectRecipeRunKey(fmt.Sprintf("u%02d", record.MaxProjectRecipeRuns-1))
	if len(got) != record.MaxProjectRecipeRuns || slices.Contains(got, oldest) {
		t.Fatalf("kept %d records (%v)", len(got), got)
	}
}

// A project whose namespace cannot be read (500) keeps its record: a
// failed read never removes one.
func TestProjectRecipeRunRecord_FailedReadKeeps(t *testing.T) {
	t.Setenv("NAMESPACE", "rhoai-nightly-updater")
	f, c := newResourceFake(t)
	now := kube.Clock().Now()
	seedProjectRuns(t, f, c, map[string]string{record.ProjectRecipeRunKey("x"): encodeRun(t, tProjectRun("p-x", "x", now.Add(-time.Hour)))}, map[string]string{"p-new": "new"})
	f.fail["GET /api/v1/namespaces/p-x"] = http.StatusInternalServerError
	if err := record.SaveProjectRecipeRun(c, tProjectRun("p-new", "new", time.Time{}), true); err != nil {
		t.Fatal(err)
	}
	if got := projectRunKeys(t, f); !slices.Contains(got, record.ProjectRecipeRunKey("x")) {
		t.Fatalf("the record of a project that could not be read was removed: %v", got)
	}
}

// The bounds are the design's (section 5.4, Q7).
func TestProjectRecipeRunRecord_Bounds(t *testing.T) {
	if record.MaxProjectRecipeRunBytes != 8192 || record.MaxProjectRecipeRuns != 32 || record.ProjectRecipeRunMaxAge != 7*24*time.Hour {
		t.Fatalf("bounds %d bytes, %d records, %s", record.MaxProjectRecipeRunBytes, record.MaxProjectRecipeRuns, record.ProjectRecipeRunMaxAge)
	}
}
