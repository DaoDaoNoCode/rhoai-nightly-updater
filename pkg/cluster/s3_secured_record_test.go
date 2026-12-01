package cluster

import (
	"slices"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/storage"
)

// templateAnnotations are the pod template annotations of the storage's
// Deployment in the fake.
func templateAnnotations(f *resourceFake) map[string]any {
	tmpl := f.get(s3DeployPath)["spec"].(map[string]any)["template"].(map[string]any)
	meta, _ := tmpl["metadata"].(map[string]any)
	a, _ := meta["annotations"].(map[string]any)
	return a
}

// deploymentArgs are the storage container's args in the fake.
func deploymentArgs(f *resourceFake) []string {
	tmpl := f.get(s3DeployPath)["spec"].(map[string]any)["template"].(map[string]any)
	var out []string
	for _, ctr := range tmpl["spec"].(map[string]any)["containers"].([]any) {
		for _, a := range ctr.(map[string]any)["args"].([]any) {
			out = append(out, a.(string))
		}
	}
	return out
}

// putHandSecuredStorage is storage an earlier version set up (its admin
// key in every recorded project) on which someone added the two IAM flags
// by hand: the flags, but not this tool's record of securing it.
func putHandSecuredStorage(f *resourceFake) {
	putUnsecuredStorage(f)
	putS3DeploymentArgs(f, 1, securedArgsJSON)
	d := f.get(s3DeployPath)
	meta := d["spec"].(map[string]any)["template"].(map[string]any)["metadata"].(map[string]any)
	delete(meta["annotations"].(map[string]any), storage.S3SecuredAnnotation)
	f.put(s3DeployPath, d)
}

// S2 (rc.1 audit, part 2): IAM flags added by hand are not "secured": the
// admin key was never rotated, so the status does not say so, and Secure
// S3 storage rolls out a new admin key instead of skipping it.
func TestS3Secured_FlagsAddedByHandAreNotSecured(t *testing.T) {
	fastS3Timings(t)
	f, c := newResourceFake(t)
	putHandSecuredStorage(f)
	if _, ep, _ := storage.S3StatusAndEndpoints(c); ep.Secured {
		t.Fatal("storage with hand-added IAM flags reads secured")
	}
	readyAfterApply(f)
	resp, _ := secureRun(t, c)
	if !resp.Success || !slices.Contains(lastStatuses(), "rollout=success") {
		t.Fatalf("got %+v, steps %v", resp, lastStatuses())
	}
	keys, _, _ := storage.ReadS3Keys(c)
	if keys.AccessKey == oldAdminID {
		t.Error("the admin key was not rotated")
	}
	a := templateAnnotations(f)
	if a[storage.S3SecuredAnnotation] == nil || a[storage.S3SecuredAnnotation] != a[storage.S3KeyChecksumAnnotation] {
		t.Errorf("template annotations after Secure S3 storage = %v", a)
	}
	if _, ep, _ := storage.S3StatusAndEndpoints(c); !ep.Secured {
		t.Error("storage reads not secured after Secure S3 storage")
	}
}

// S2: Repair keeps the IAM flags it finds but writes the record only for
// storage that carries it: hand-added flags stay not secured, storage this
// tool secured stays secured.
func TestS3Secured_RepairWritesTheRecordOnlyWhereItWas(t *testing.T) {
	t.Run("flags added by hand", func(t *testing.T) {
		fastS3Timings(t)
		f, c := newResourceFake(t)
		putHandSecuredStorage(f)
		readyAfterApply(f)
		if resp, _ := SetupS3Storage(c); !resp.Success {
			t.Fatalf("repair: %+v", resp)
		}
		if !storage.ArgsSecured(deploymentArgs(f)) {
			t.Errorf("Repair dropped the IAM flags: %v", deploymentArgs(f))
		}
		if a := templateAnnotations(f); a[storage.S3SecuredAnnotation] != nil {
			t.Errorf("Repair wrote the record: %v", a)
		}
		if _, ep, _ := storage.S3StatusAndEndpoints(c); ep.Secured {
			t.Error("Repair made hand-added flags secured")
		}
	})
	t.Run("secured by this tool", func(t *testing.T) {
		fastS3Timings(t)
		f, c := newResourceFake(t)
		putReadyManagedS3(f)
		readyAfterApply(f)
		if resp, _ := SetupS3Storage(c); !resp.Success {
			t.Fatalf("repair: %+v", resp)
		}
		if _, ep, _ := storage.S3StatusAndEndpoints(c); !ep.Secured {
			t.Errorf("Repair dropped the record: %v", templateAnnotations(f))
		}
	})
}
