package serving

import (
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
)

// The test sign-in's creates go through record.CreateTracked, as every
// create this tool records by UID does: a create that cannot be recorded
// is remembered as pending and adopted (by its create-id nonce) or
// forgotten at the next Set up or Clean up, never left as nobody's.

// KeycloakPendingPart is the test sign-in's part of the pending creates.
const KeycloakPendingPart = "keycloak"

// keycloakPendingKind is how a pending create of one kind is read (read)
// and recorded (its UID field, uid). The record is one setup per cluster,
// so an object is always adoptable into it (Within "").
func keycloakPendingKind(kind string, read func(c *kube.Client, project string) (kube.ObjectMeta, bool, error), uid func(r *KeycloakRecord) *string) record.PendingKind {
	return record.PendingKind{Part: KeycloakPendingPart, Kind: kind, RecordKey: KeycloakRecordKey,
		Read: func(c *kube.Client, project, _ string) (kube.ObjectMeta, bool, error) { return read(c, project) },
		Record: func(tc *kube.Client, p record.PendingCreate, meta kube.ObjectMeta) error {
			rec, err := ReadKeycloakRecord(tc)
			if err != nil {
				return err
			}
			*uid(&rec) = meta.UID
			if kind == "TenantSecret" {
				rec.TenantNamespace = p.Project
			}
			return writeKeycloakRecord(tc, rec)
		},
		RecordedUID: func(c *kube.Client, _, _ string) (string, error) {
			rec, err := ReadKeycloakRecord(c)
			return *uid(&rec), err
		},
	}
}

func keycloakSecretPending(name string) record.PendingKind {
	uid := func(r *KeycloakRecord) *string { return &r.DBSecretUID }
	if name == keycloakRealmSecret {
		uid = func(r *KeycloakRecord) *string { return &r.RealmSecretUID }
	}
	return keycloakPendingKind("Secret/"+name, func(c *kube.Client, _ string) (kube.ObjectMeta, bool, error) {
		meta, _, found, err := readKeycloakSecret(c, name)
		return meta, found, err
	}, uid)
}

func keycloakDBPending() record.PendingKind {
	return keycloakPendingKind("StatefulSet", func(c *kube.Client, _ string) (kube.ObjectMeta, bool, error) {
		db, found, err := readKeycloakDB(c)
		return db.Metadata, found, err
	}, func(r *KeycloakRecord) *string { return &r.DBUID })
}

func keycloakDBServicePending() record.PendingKind {
	return keycloakPendingKind("Service", func(c *kube.Client, _ string) (kube.ObjectMeta, bool, error) {
		return readKeycloakDBService(c)
	}, func(r *KeycloakRecord) *string { return &r.DBServiceUID })
}

// keycloakCRPending and keycloakImportPending read at the version the API
// server serves now ("" not served: not found).
func keycloakCRPending() record.PendingKind {
	return keycloakPendingKind("Keycloak", func(c *kube.Client, _ string) (kube.ObjectMeta, bool, error) {
		api, err := keycloakServedVersion(c)
		if err != nil || api == "" {
			return kube.ObjectMeta{}, false, err
		}
		k, found, err := readKeycloakCR(c, api)
		return k.Metadata, found, err
	}, func(r *KeycloakRecord) *string { return &r.KeycloakUID })
}

func keycloakImportPending() record.PendingKind {
	return keycloakPendingKind("KeycloakRealmImport", func(c *kube.Client, _ string) (kube.ObjectMeta, bool, error) {
		api, err := keycloakServedVersion(c)
		if err != nil || api == "" {
			return kube.ObjectMeta{}, false, err
		}
		k, found, err := readKeycloakRealmImport(c, api)
		return k.Metadata, found, err
	}, func(r *KeycloakRecord) *string { return &r.RealmImportUID })
}

func keycloakTenantSecretPending() record.PendingKind {
	return keycloakPendingKind("TenantSecret", readKeycloakTenantSecret, func(r *KeycloakRecord) *string { return &r.TenantSecretUID })
}

// resolveKeycloakPending resolves every pending create of the test
// sign-in, at the start of Set up and Clean up, under the cluster lock.
func resolveKeycloakPending(c *kube.Client) {
	record.ResolvePending(c, "", keycloakSecretPending(keycloakDBSecret), keycloakSecretPending(keycloakRealmSecret), keycloakDBPending(),
		keycloakDBServicePending(), keycloakCRPending(), keycloakImportPending(), keycloakTenantSecretPending())
}

// KeycloakPendingNote is the status's pending line ("" without one).
func KeycloakPendingNote(c *kube.Client) string {
	return record.PendingNote(c, KeycloakPendingPart, nil)
}
