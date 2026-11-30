package cluster

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dashdev"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
)

func TestDashboardDevActive(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(t *testing.T, f *dashboardDevFixture, c *Client)
		active bool
	}{
		{"clean", func(t *testing.T, f *dashboardDevFixture, c *Client) {}, false},
		{"session", func(t *testing.T, f *dashboardDevFixture, c *Client) {
			mockDashboardTags(t, allFixtureTags("odh-pr-1")...)
			mustDeploy(t, c, "pr", 1, "")
		}, true},
		{"old-pause", func(t *testing.T, f *dashboardDevFixture, c *Client) {
			zero := 0
			f.operator.Spec.Replicas = &zero
		}, true},
		{"opted-out-outside-tool", func(t *testing.T, f *dashboardDevFixture, c *Client) {
			f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] = "false"
		}, true},
		{"detached-outside-tool", func(t *testing.T, f *dashboardDevFixture, c *Client) {
			// The opt-out was removed by hand after the Platform dropped
			// its owner: only the tool's last action marks it.
			f.operator.Metadata.OwnerReferences = nil
			f.operator.Metadata.Annotations[dashdev.SessionAnnotation+"-last-action"] = `{"action":"deploy-pr"}`
		}, true},
		{"corrupt-annotation-on-running-operator", func(t *testing.T, f *dashboardDevFixture, c *Client) {
			f.operator.Metadata.Annotations[dashdev.SessionAnnotation] = "{"
		}, true},
		{"unmanaged-dashboard-workload-by-the-legacy-flow", func(t *testing.T, f *dashboardDevFixture, c *Client) {
			d := f.workloads["notebooks-ui"]
			d.Metadata.Annotations = map[string]string{"opendatahub.io/managed": "false", dashdev.LegacyOriginalManagedAnnotation: `{"present":false}`}
			f.workloads["notebooks-ui"] = d
		}, true},
		{"unmanaged-dashboard-workload-not-by-the-tool", func(t *testing.T, f *dashboardDevFixture, c *Client) {
			// The platform's documented opt-out, set by someone else.
			d := f.workloads["notebooks-ui"]
			d.Metadata.Annotations = map[string]string{"opendatahub.io/managed": "false"}
			f.workloads["notebooks-ui"] = d
		}, false},
		{"unmanaged-unrelated-workload", func(t *testing.T, f *dashboardDevFixture, c *Client) {
			d := f.workloads["unrelated"]
			d.Metadata.Annotations = map[string]string{"opendatahub.io/managed": "false"}
			d.Metadata.OwnerReferences = nil
			f.workloads["unrelated"] = d
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newDashboardDevFixture(t)
			tc.setup(t, f, c)
			active, err := dashdev.Active(c)
			if err != nil || active != tc.active {
				t.Fatalf("active=%v err=%v", active, err)
			}
		})
	}
}

// Before an RHOAI operation the revert waits for the specs, not for pods to
// become Ready: the operation rolls them out anyway, and a release pod that
// never becomes Ready (a broken nightly) must not stop the update that
// replaces it. Everything else still refuses: an operator at 0 replicas and
// a workload whose pod template keeps the Dashboard Dev build. The
// user-facing Revert still waits for Ready.
func TestRevertForOperationWaitsForTheSpecsNotForReady(t *testing.T) {
	session := func(t *testing.T) (*dashboardDevFixture, *Client) {
		f, c := newDashboardDevFixture(t)
		mockDashboardTags(t, allFixtureTags("odh-pr-1")...)
		mustDeploy(t, c, "pr", 1, "")
		return f, c
	}
	neverReady := func(f *dashboardDevFixture, name string) {
		d := f.workloads[name]
		d.Status.ReadyReplicas = 0
		f.workloads[name] = d
	}
	t.Run("an unready release workload", func(t *testing.T) {
		f, c := session(t)
		neverReady(f, "notebooks-ui")
		if err := dashdev.RevertForOperation(c); err != nil {
			t.Fatalf("RevertForOperation: %v", err)
		}
		if f.operator.Metadata.Annotations[dashdev.SessionAnnotation] != "" || !f.owned() || len(f.changedEnv()) != 0 || fixtureImage(f, "notebooks-ui") != "release-notebooks" {
			t.Fatalf("not reverted: %+v", f.operator.Metadata)
		}
	})
	t.Run("the note names it", func(t *testing.T) {
		f, c := session(t)
		neverReady(f, "notebooks-ui")
		note, err := dashdev.RevertForOperationNote(c)
		if err != nil || !strings.HasPrefix(note, "The Dashboard Dev session ended in the specs: ") ||
			!strings.Contains(note, "Not Ready yet: notebooks-ui; until the release rolls out, their old pods may still serve the Dashboard Dev build.") || strings.Contains(note, "are ready") {
			t.Fatalf("note=%q err=%v", note, err)
		}
	})
	t.Run("an operator at 0 replicas", func(t *testing.T) {
		f, c := session(t)
		f.releaseScalesToZero = true
		err := dashdev.RevertForOperation(c)
		if err == nil || !strings.Contains(err.Error(), fixtureOperatorName+" is scaled to 0 replicas") {
			t.Fatalf("RevertForOperation: %v", err)
		}
		if f.operator.Metadata.Annotations[dashdev.SessionAnnotation] == "" {
			t.Fatal("the session was ended")
		}
	})
	t.Run("a dev image still in a spec", func(t *testing.T) {
		f, c := session(t)
		delete(f.renders, "notebooks-ui") // the operator does not render it
		err := dashdev.RevertForOperation(c)
		if err == nil || !strings.Contains(err.Error(), "notebooks-ui/notebooks-ui does not run the release image yet") || f.operator.Metadata.Annotations[dashdev.SessionAnnotation] == "" {
			t.Fatalf("RevertForOperation: %v", err)
		}
	})
	t.Run("a corrupt session annotation", func(t *testing.T) {
		// The operator is the Platform's and not opted out; a workload
		// still has the dev build in its pod template.
		f, c := newDashboardDevFixture(t)
		f.operator.Metadata.Annotations[dashdev.SessionAnnotation] = "{"
		delete(f.renders, "notebooks-ui")
		d := f.workloads["notebooks-ui"]
		d.Spec.Template.Spec.Containers[0].Image = "quay.io/opendatahub/odh-mod-arch-notebooks:odh-pr-5@sha256:" + strings.Repeat("e", 64)
		f.workloads["notebooks-ui"] = d
		if err := dashdev.RevertForOperation(c); err == nil || !strings.Contains(err.Error(), "notebooks-ui/notebooks-ui does not run the release image yet") {
			t.Fatalf("RevertForOperation: %v", err)
		}
	})
	for _, paused := range []string{"notebooks-ui", fixtureOperatorName} {
		t.Run("a paused Deployment: "+paused, func(t *testing.T) {
			f, c := session(t)
			if paused == fixtureOperatorName {
				f.operator.Spec.Paused = true
				f.noRollout = true // its pods keep the dev build
				f.operator.Status.UpdatedReplicas = 0
			} else {
				d := f.workloads[paused]
				d.Spec.Paused = true
				d.Status.UpdatedReplicas = 0
				f.workloads[paused] = d
			}
			want := "Deployment " + paused + " is paused (spec.paused), so its pods do not roll out to the release; resume it with oc rollout resume deployment/" + paused + " -n " + fixtureAppsNS
			if err := dashdev.RevertForOperation(c); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("RevertForOperation: %v", err)
			}
			if result, err := RevertDashboardImage(c); err != nil || result.Success || !strings.Contains(result.Message, want) {
				t.Fatalf("revert: %+v %v", result, err)
			}
		})
	}
	t.Run("Revert to default still waits for Ready", func(t *testing.T) {
		f, c := session(t)
		neverReady(f, "notebooks-ui")
		result, err := RevertDashboardImage(c)
		if err != nil || result.Success || !strings.Contains(result.Message, "notebooks-ui is not ready yet") || f.operator.Metadata.Annotations[dashdev.SessionAnnotation] == "" {
			t.Fatalf("revert: %+v %v", result, err)
		}
	})
}

func TestRevertDashboardDevForOperation(t *testing.T) {
	t.Run("inactive-is-a-no-op", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		if err := dashdev.RevertForOperation(c); err != nil || len(f.writes) != 0 {
			t.Fatalf("err=%v writes=%v", err, f.writes)
		}
	})
	t.Run("reverts-and-waits-until-restored", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		mockDashboardTags(t, allFixtureTags("odh-pr-1")...)
		mustDeploy(t, c, "pr", 1, "")
		if err := dashdev.RevertForOperation(c); err != nil {
			t.Fatal(err)
		}
		if !f.owned() || len(f.changedEnv()) != 0 || f.operator.Metadata.Annotations[dashdev.SessionAnnotation] != "" {
			t.Fatalf("annotations=%v env=%v", f.operator.Metadata.Annotations, f.changedEnv())
		}
		// Idempotent: nothing is left to do.
		writes := len(f.writes)
		if err := dashdev.RevertForOperation(c); err != nil || len(f.writes) != writes {
			t.Fatalf("second call err=%v writes=%v", err, f.writes[writes:])
		}
	})
	t.Run("platform-never-restores", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		mockDashboardTags(t, allFixtureTags("odh-pr-1")...)
		mustDeploy(t, c, "pr", 1, "")
		f.noRestore = true
		err := dashdev.RevertForOperation(c)
		if err == nil || !strings.Contains(err.Error(), "did not happen within") || f.operator.Metadata.Annotations[dashdev.SessionAnnotation] == "" {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("caller-cancels", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		mockDashboardTags(t, allFixtureTags("odh-pr-1")...)
		mustDeploy(t, c, "pr", 1, "")
		f.noRestore = true
		// The caller gives up after 50ms, long before the wait's bound.
		ctx, cancel := kube.Clock().WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		editTestClient(c, func(o *testClientOptions) { o.Ctx = ctx })
		start := kube.Clock().Now()
		err := dashdev.RevertForOperation(c)
		if err == nil || kube.Clock().Since(start) >= time.Minute {
			t.Fatalf("err=%v elapsed=%v", err, kube.Clock().Since(start))
		}
	})
	t.Run("opt-out-removal-rejected", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		mockDashboardTags(t, allFixtureTags("odh-pr-1")...)
		mustDeploy(t, c, "pr", 1, "")
		f.failOperatorPatch = http.StatusForbidden
		if err := dashdev.RevertForOperation(c); err == nil || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "false" || len(f.platformPatches) != 0 {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("legacy", func(t *testing.T) {
		allPRImagesPublished(t)
		c, annotations := legacyAnnotationServer(t, nil)
		if result, err := DeployPRImage(c, 42); err != nil || !result.Success {
			t.Fatalf("deploy=%+v err=%v", result, err)
		}
		if err := dashdev.RevertForOperation(c); err != nil {
			t.Fatal(err)
		}
		if _, ok := annotations()["opendatahub.io/managed"]; ok {
			t.Fatalf("annotations=%v", annotations())
		}
	})
}

// Migration: an operator left at 0 replicas by the pause of 5.0.0-alpha.2 and
// older (with its session) is scaled back up first; when it is opted out or
// detached too, it is then returned to the Platform.
func TestDashboardRevertMigratesTheOldPause(t *testing.T) {
	for _, alsoOptedOut := range []bool{false, true} {
		t.Run(map[bool]string{false: "pause-only", true: "pause-and-opt-out"}[alsoOptedOut], func(t *testing.T) {
			f, c := newDashboardDevFixture(t)
			zero := 0
			f.operator.Spec.Replicas = &zero
			f.operator.Status.Replicas, f.operator.Status.ReadyReplicas, f.operator.Status.UpdatedReplicas = 0, 0, 0
			f.operator.Metadata.Annotations[dashdev.SessionAnnotation] = `{"operatorUID":"operator-uid","replicas":3,"mode":"pr","pr":7}`
			if alsoOptedOut {
				f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] = "false"
				f.operator.Metadata.OwnerReferences = nil
			}
			override, _ := DashboardOverrideSummary(c)
			if !override.Active || !override.OperatorPaused || !override.SessionRecorded || !strings.Contains(strings.Join(override.Warnings, " "), "0 replicas") {
				t.Fatalf("override=%+v", override)
			}
			if result, err := DeployPRImage(c, 7); err != nil || result.Success || len(f.writes) != 0 {
				t.Fatalf("deploy over the old pause: %+v %v", result, err)
			}
			result, err := RevertDashboardImage(c)
			if err != nil || !result.Success {
				t.Fatalf("revert=%+v err=%v", result, err)
			}
			if *f.operator.Spec.Replicas != 3 || !f.owned() || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "" || f.operator.Metadata.Annotations[dashdev.SessionAnnotation] != "" {
				t.Fatalf("replicas=%d owned=%v annotations=%v", *f.operator.Spec.Replicas, f.owned(), f.operator.Metadata.Annotations)
			}
			if wantPlatform := alsoOptedOut; (len(f.platformPatches) > 0) != wantPlatform {
				t.Fatalf("platform patches = %v", f.platformPatches)
			}
			if override, _ := DashboardOverrideSummary(c); override.Active {
				t.Fatalf("still overridden: %+v", override)
			}
		})
	}
}

// Without a session, Revert asks the only Platform there is; with several
// it refuses and says what to run.
func TestDashboardRevertWithoutASession(t *testing.T) {
	t.Run("one-platform", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] = "false"
		f.operator.Metadata.OwnerReferences = nil
		f.operator.Spec.Template.Spec.Containers[0].Env[0].Value = "someone-elses-host"
		f.render()
		result, err := RevertDashboardImage(c)
		if err != nil || !result.Success || !f.owned() || len(f.changedEnv()) != 0 || fixtureImage(f, dashdev.DeploymentName) != "release-host" {
			t.Fatalf("revert=%+v err=%v", result, err)
		}
	})
	t.Run("two-platforms", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] = "false"
		f.operator.Metadata.OwnerReferences = nil
		f.platforms = []map[string]any{{"metadata": map[string]any{"name": "second", "uid": "second-uid"}}}
		result, err := RevertDashboardImage(c)
		if err != nil || result.Success || len(f.platformPatches) != 0 || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "false" || !strings.Contains(result.Message, "oc annotate deploy/"+fixtureOperatorName) {
			t.Fatalf("revert=%+v err=%v", result, err)
		}
	})
}

// When the DataScienceCluster removes the dashboard, the Platform deletes the
// operator Deployment with its Dashboard CR, opted out or not (live on 3.7.0-ea.1):
// the session goes with it, and nothing reads as overridden or fails.
func TestDashboardRemovedReadsAsNoOverride(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	f.removed = true
	override, err := DashboardOverrideSummary(c)
	if err != nil || override != nil {
		t.Fatalf("override=%+v err=%v", override, err)
	}
	if active, err := dashdev.Active(c); err != nil || active {
		t.Fatalf("active=%v err=%v", active, err)
	}
	if err := dashdev.RevertForOperation(c); err != nil {
		t.Fatal(err)
	}
	if result, err := RevertDashboardImage(c); err != nil || !result.Success {
		t.Fatalf("revert=%+v err=%v", result, err)
	}
	if result, err := DeployPRImage(c, 1); err != nil || result.Success || !strings.Contains(result.Message, "not deployed") {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("writes=%v", f.writes)
	}
}

func TestDashboardOverrideWarnings(t *testing.T) {
	t.Run("stale-after-an-rhoai-update", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		mockDashboardTags(t, allFixtureTags("odh-pr-1")...)
		mustDeploy(t, c, "pr", 1, "")
		if override, _ := DashboardOverrideSummary(c); override.Stale {
			t.Fatalf("stale before an update: %+v", override)
		}
		// The DataScienceCluster reports the release; the opted-out operator
		// keeps its own version annotation.
		f.release = "3.6.1"
		override, _ := DashboardOverrideSummary(c)
		if !override.Stale || len(override.Warnings) != 1 || !strings.Contains(override.Warnings[0], "3.6.0 to 3.6.1") || strings.Contains(override.Warnings[0], "runlevel") || override.ReleaseVersion != "3.6.1" {
			t.Fatalf("override=%+v", override)
		}
	})
	t.Run("opted-out-outside-the-tool", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] = "false"
		override, _ := DashboardOverrideSummary(c)
		if !override.Active || !override.OptedOut || len(override.Warnings) != 1 || !strings.Contains(override.Warnings[0], "outside Dashboard Dev") {
			t.Fatalf("override=%+v", override)
		}
	})
	t.Run("deleting-dashboard-is-no-warning", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		mockDashboardTags(t, allFixtureTags("odh-pr-1")...)
		mustDeploy(t, c, "pr", 1, "")
		f.dashboardDeleting = true
		override, _ := DashboardOverrideSummary(c)
		if len(override.Warnings) != 0 {
			t.Fatalf("override=%+v", override)
		}
	})
	t.Run("clean-has-none", func(t *testing.T) {
		_, c := newDashboardDevFixture(t)
		override, _ := DashboardOverrideSummary(c)
		if override.Active || len(override.Warnings) != 0 {
			t.Fatalf("override=%+v", override)
		}
	})
}
