package cluster

import (
	"strings"
	"testing"
)

// rc.2 A1: while the old storage's server is not running, or none is left,
// the status says why Migrate storage cannot copy, in the words its run
// refuses with: the page does not offer an action that can only fail.
func TestLegacyStorage_MigrateBlockedWhileTheOldServerDoesNotRun(t *testing.T) {
	cases := []struct {
		name string
		put  func(f *resourceFake)
		want string
	}{
		{"server not running", func(f *resourceFake) {
			f.putJSON(legacyS3DeployPath, `{"metadata":{"labels":`+toolLabelJSON+`,"generation":1},"spec":{"template":{"spec":{"containers":[{"name":"seaweedfs","image":"x"}]}}},"status":{"observedGeneration":1,"replicas":1,"readyReplicas":0}}`)
		}, "SeaweedFS in namespace minio is not running, so its objects cannot be copied."},
		{"no server left", func(f *resourceFake) { f.deleteObject(legacyS3DeployPath) },
			"No server runs in namespace minio any more, so its objects cannot be copied."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newResourceFake(t)
			putLegacySeaweedFS(f)
			tc.put(f)
			st, err := GetResourcesStatus(c)
			if err != nil {
				t.Fatal(err)
			}
			l := st.LegacyStorage
			if l == nil || l.Stage != "migrate" || !strings.HasPrefix(l.MigrateBlockedReason, tc.want) {
				t.Fatalf("legacy = %+v, want the reason %q", l, tc.want)
			}
			ok, msg, code, _ := runMigrate(t, c, MigrateOptions{})
			if ok || code != "prerequisites" || !strings.HasPrefix(msg, tc.want) {
				t.Errorf("run = %v %s %q, want the same refusal", ok, code, msg)
			}
		})
	}
}

// A running old server gives no reason.
func TestLegacyStorage_MigrateNotBlockedWhileTheOldServerRuns(t *testing.T) {
	f, c := newResourceFake(t)
	putLegacySeaweedFS(f)
	st, err := GetResourcesStatus(c)
	if err != nil {
		t.Fatal(err)
	}
	if l := st.LegacyStorage; l == nil || l.MigrateBlockedReason != "" {
		t.Fatalf("legacy = %+v", l)
	}
}
