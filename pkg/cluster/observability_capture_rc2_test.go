package cluster

import (
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// rc.2 B3: Clean up (usage logs) puts the user IDs setting back after it
// removed the usage logs. A failed tenant patch there never says "Nothing
// was changed" (the steps before it changed things): a refusal says the
// setting was not changed, an unanswered patch that it may have been.
func TestObservability_CleanUpUserIDsFailureDoesNotSayNothingChanged(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   string
	}{
		{"refused", http.StatusUnprocessableEntity, "The user IDs setting was not changed."},
		{"ambiguous", http.StatusServiceUnavailable, "The user IDs setting may or may not have been changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oc := newObsCluster(t, true)
			oc.f.putJSON(obsTenant, `{"metadata":{"name":"default-tenant","resourceVersion":"3"},"spec":{}}`)
			if res, _ := obsRun(t, oc.c, "setup"); !res.Success {
				t.Fatalf("setup: %+v", res)
			}
			if res := obsMaaSRun(t, oc.c, types.MaaSRequest{Action: "capture-user-on"}); !res.Success {
				t.Fatalf("on: %+v", res)
			}
			oc.f.fail[http.MethodPatch+" "+obsTenant] = tc.status
			res, _ := obsRun(t, oc.c, "teardown")
			if res.Success || strings.Contains(res.Message, "Nothing was changed") || !strings.Contains(res.Message, tc.want) {
				t.Fatalf("teardown: %+v", res)
			}
		})
	}
}

// rc.2 B4: Clean up's first write (the DSCInitialization fields and the
// record's Restored) says "Nothing was changed." only for a refusal; a
// patch that got no answer may have been applied, and Clean up again
// checks and continues.
func TestObservability_CleanUpSettingsPatchOutcome(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		nothing bool
	}{
		{"refused", http.StatusUnprocessableEntity, true},
		{"ambiguous", http.StatusServiceUnavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oc := newObsCluster(t, true)
			if res, _ := obsRun(t, oc.c, "setup"); !res.Success {
				t.Fatalf("setup: %+v", res)
			}
			oc.f.fail[http.MethodPatch+" "+obsDSCI] = tc.status
			res, _ := obsRun(t, oc.c, "teardown")
			if res.Success || strings.Contains(res.Message, "Nothing was changed.") != tc.nothing {
				t.Fatalf("teardown: %+v", res)
			}
			if !tc.nothing && !strings.Contains(res.Message, "Clean up again checks and continues") {
				t.Fatalf("teardown: %+v", res)
			}
		})
	}
}
