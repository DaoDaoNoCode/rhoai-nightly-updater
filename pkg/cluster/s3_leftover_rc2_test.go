package cluster

import (
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/storage"
)

// rc.2 B1: Remove leftover keys deletes a user's access keys before the
// user. When DeleteUser then fails, the keys are gone: the message says so
// and never "Nothing was changed".
func TestRemoveLeftoverKeys_KeysRemovedBeforeAFailedUserDeleteAreNamed(t *testing.T) {
	f, c := newResourceFake(t)
	putManagedDSC(f)
	putReadyManagedS3(f)
	f.sw.giveScopedKey("gone")
	user := storage.ScopedUserName("gone")
	f.sw.failDeleteUser = user
	resp, _ := RemoveLeftoverS3Keys(c, []string{user})
	if resp.Success || strings.Contains(resp.Message, "Nothing was changed") {
		t.Fatalf("a run that removed the keys claims nothing changed: %+v", resp)
	}
	if !strings.Contains(resp.Message, "The access keys of "+user+" are removed") {
		t.Errorf("message does not name the removed keys: %q", resp.Message)
	}
}

// rc.2 B1: a key delete that fails without a refusal (a 5xx) may have
// removed it: not "Nothing was changed".
func TestRemoveLeftoverKeys_AmbiguousKeyDeleteFailureIsNotNothingChanged(t *testing.T) {
	f, c := newResourceFake(t)
	putManagedDSC(f)
	putReadyManagedS3(f)
	f.sw.giveScopedKey("gone")
	user := storage.ScopedUserName("gone")
	f.sw.failIAM["DeleteAccessKey"] = 503
	resp, _ := RemoveLeftoverS3Keys(c, []string{user})
	if resp.Success || strings.Contains(resp.Message, "Nothing was changed") {
		t.Fatalf("an ambiguous key delete claims nothing changed: %+v", resp)
	}
	if !strings.Contains(resp.Message, "may be removed already") {
		t.Errorf("message does not say the keys may be removed: %q", resp.Message)
	}
}

// rc.2 B1: the first write refused (a 4xx) changed nothing, and says so.
func TestRemoveLeftoverKeys_RefusedFirstKeyDeleteIsNothingChanged(t *testing.T) {
	f, c := newResourceFake(t)
	putManagedDSC(f)
	putReadyManagedS3(f)
	f.sw.giveScopedKey("gone")
	user := storage.ScopedUserName("gone")
	f.sw.failIAM["DeleteAccessKey"] = 403
	resp, _ := RemoveLeftoverS3Keys(c, []string{user})
	if resp.Success || !strings.Contains(resp.Message, "Nothing was changed.") {
		t.Errorf("a refused first write should say nothing changed: %+v", resp)
	}
}
