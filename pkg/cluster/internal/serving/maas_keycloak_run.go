package serving

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/envkit"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Set up and Clean up of the test sign-in, one streamed operation each, with
// the signed-in admin's own client. Each wait polls what the operator, OLM
// or MaaS reports and is bounded; a cancel or the operation's end is honoured
// between steps (record.CancelRequested and the context).
//
// Set up steps: keycloak-check, keycloak-operator, keycloak-secrets,
// keycloak-database, keycloak-server, keycloak-realm, keycloak-tenant.
// Clean up steps: keycloak-check, keycloak-keys, keycloak-tenant,
// keycloak-tenant-secret, keycloak-server.

var (
	// keycloakAPITimeout bounds the wait for k8s.keycloak.org to be served
	// once the CSV succeeded (the CRDs come with it).
	keycloakAPITimeout = 2 * time.Minute
	// keycloakDBTimeout bounds the wait for PostgreSQL's pod (the spike:
	// Ready at once once the image was pulled).
	keycloakDBTimeout = 5 * time.Minute
	// keycloakServerTimeout bounds the wait for the Keycloak CR's Ready.
	keycloakServerTimeout = 10 * time.Minute
	// keycloakRealmTimeout bounds the realm import (the spike: under 75 s).
	keycloakRealmTimeout = 5 * time.Minute
	// keycloakAuthTimeout bounds the wait for maas-controller to put the
	// issuer on the gateway's AuthPolicy, or take it off (the spike: within
	// 40 s).
	keycloakAuthTimeout = 3 * time.Minute
	keycloakGoneTimeout = 3 * time.Minute
)

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

func keycloakCode(err error) string {
	var foreign *envkit.ForeignObjectError
	if errors.As(err, &foreign) {
		return "not_managed"
	}
	return record.ErrorCode(err)
}

// RunKeycloak sets up (action "setup") or cleans up ("teardown") the test
// sign-in. c must act with the signed-in admin's own token.
func RunKeycloak(c *kube.Client, req types.KeycloakRequest, onStep func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
	m := &Run{Client: c, Emit: onStep, Activity: req.Action + "-maas-keycloak", Target: "MaaS test sign-in (Keycloak)"}
	if msg := ValidateKeycloakRequest(req); msg != "" {
		return m.Fail("keycloak-check", msg, "validation", "invalid request")
	}
	if err := keycloakUserOnly(c); err != nil {
		return m.Fail("keycloak-check", err.Error()+" Nothing was changed.", "internal", "not the user's client")
	}
	if req.Action == "setup" {
		return keycloakSetup(m)
	}
	return keycloakTeardown(m)
}

// keycloakStopped is the run's end at a safe point: a cancel was requested
// or the operation's context ended.
func keycloakStopped(m *Run, step, next string) (*types.OperationResponse, bool) {
	if cancel := record.CancelRequested(m.Client); cancel != nil {
		res, _ := m.Fail(step, cancel.Reason()+". "+next, "cancelled", "cancelled")
		return res, true
	}
	if err := m.Client.Context().Err(); err != nil {
		res, _ := m.Fail(step, "The operation ended ("+err.Error()+"). "+next, "cancelled", "stopped")
		return res, true
	}
	return nil, false
}

// keycloakFieldManager is the query of every write: the tool's field manager.
func keycloakFieldManager() url.Values {
	return url.Values{"fieldManager": {envkit.ToolFieldManager}}
}

// keycloakCreate creates obj in collection under the tool's field manager.
func keycloakCreate(c *kube.Client, collection string, obj map[string]any) (kube.ObjectMeta, error) {
	data, err := json.Marshal(obj)
	if err != nil {
		return kube.ObjectMeta{}, err
	}
	body, _, err := c.Do(http.MethodPost, collection, "application/json", data, keycloakFieldManager())
	if err != nil {
		return kube.ObjectMeta{}, err
	}
	return kube.ParseObjectMeta(body)
}

// keycloakEnsure keeps an object Set up recorded (same UID), refuses one of
// that name someone else made, and creates a missing one through
// record.CreateTracked (kind, in namespace project, name; its manifest from
// obj, sent to collection, deleted again at path by UID when it cannot be
// recorded). It returns the object's UID.
func keycloakEnsure(c *kube.Client, desc string, cur kube.ObjectMeta, found bool, recorded string, kind record.PendingKind, project, name, collection, path string, obj func() (map[string]any, error)) (string, error) {
	if found {
		if recorded != "" && cur.UID == recorded {
			return recorded, nil
		}
		return "", &envkit.ForeignObjectError{Desc: desc}
	}
	manifest, err := obj()
	if err != nil {
		return "", err
	}
	res := record.CreateTracked(c, record.TrackedCreate{Kind: kind, Project: project, Name: name, Entry: KeycloakRecordKey, Object: manifest,
		Create: func(o map[string]any) (kube.ObjectMeta, bool, error) {
			meta, err := keycloakCreate(c, collection, o)
			return meta, err == nil, err
		},
		Undo: func(uid string) error {
			_, err := kube.DeleteWithUID(c, path, uid)
			return err
		},
	})
	switch res.Outcome {
	case record.TrackedRecorded, record.TrackedChanged:
		return res.Meta.UID, nil
	case record.TrackedNotStarted:
		return "", &keycloakCreateError{"cannot create " + desc + ": " + record.ErrorSentence(c, res.Err), res.Err}
	case record.TrackedCreateFailed:
		msg := fmt.Sprintf("create %s: %v.", desc, res.Err)
		if res.Kept {
			msg += record.PendingKeptNote
		}
		return "", &keycloakCreateError{msg, res.Err}
	case record.TrackedKept:
		return "", &keycloakCreateError{record.NotRecordedNorUndone(desc, res.Err, res.UndoErr), res.Err}
	}
	return "", &keycloakCreateError{fmt.Sprintf("%s was created, but this tool could not record it as its own (%v), so it was deleted again", desc, res.Err), res.Err}
}

// keycloakCreateError is a tracked create's outcome in words, with the
// error it came from (for its code).
type keycloakCreateError struct {
	msg string
	err error
}

func (e *keycloakCreateError) Error() string { return e.msg }
func (e *keycloakCreateError) Unwrap() error { return e.err }

// keycloakOperatorProgress is one read of Subscription rhbk-operator.
type keycloakOperatorProgress struct {
	csv, text, failed string
	done              bool
}

// keycloakWaitOperator waits until OLM has installed the Subscription's
// current CSV and it Succeeded, or reports why it cannot, as
// envkit.WaitForSubscriptionWithin does (the same timeout and grace for a
// resolution failure while a catalog refreshes), with the user-token reads
// of this file.
func keycloakWaitOperator(c *kube.Client, progress func(string)) (keycloakOperatorProgress, error) {
	var last keycloakOperatorProgress
	var failedSince time.Time
	_, err := keycloakWait(c, envkit.OperatorTimeout, func(cc *kube.Client) (bool, error) {
		sub, found, err := readKeycloakSubscription(cc)
		if err != nil {
			return false, err
		}
		if !found {
			return false, fmt.Errorf("subscription %s/%s is gone", KeycloakNamespace, keycloakSubName)
		}
		p := keycloakOperatorProgress{csv: sub.Status.InstalledCSV}
		if cond, ok := kube.FindCondition(sub.Status.Conditions, "ResolutionFailed"); ok && cond.Status == "True" {
			p.failed = "OLM cannot resolve it: " + kube.TruncateText(kube.FirstNonEmpty(cond.Message, cond.Reason), 300)
		}
		if p.csv == "" {
			p.text = "OLM is resolving the Subscription (" + kube.FirstNonEmpty(sub.Status.State, "no state yet") + ")"
		} else {
			phase, err := readKeycloakCSVPhase(cc, p.csv)
			if err != nil {
				return false, err
			}
			switch {
			case phase == "Failed":
				p.failed = "CSV " + p.csv + " failed"
			case phase == "Succeeded" && (sub.Status.CurrentCSV == "" || sub.Status.CurrentCSV == p.csv):
				p.done = true
			}
			p.text = p.csv + ": " + kube.FirstNonEmpty(phase, "being created")
		}
		if p.text != last.text && progress != nil {
			progress(p.text)
		}
		last = p
		if p.done {
			return true, nil
		}
		if p.failed != "" {
			if failedSince.IsZero() {
				failedSince = kube.Clock().Now()
			}
			return kube.Clock().Since(failedSince) >= envkit.OperatorResolveGrace, nil
		}
		failedSince = time.Time{}
		return false, nil
	})
	return last, err
}

// keycloakWait polls ready until it reports done, an error, or timeout.
func keycloakWait(c *kube.Client, timeout time.Duration, ready func(cc *kube.Client) (bool, error)) (bool, error) {
	return kube.WaitForGone(c, timeout, envkit.PollInterval, ready)
}

func keycloakSetup(m *Run) (*types.OperationResponse, error) {
	c := m.Client
	const next = "What was made so far is recorded: Set up again goes on, Clean up removes it."
	m.Step("keycloak-check", "running", "Checking MaaS's tenant and what this tool set up before")
	// Under the cluster lock: a create that could not be recorded is
	// adopted (or forgotten) before the record is read.
	resolveKeycloakPending(c)
	rec, err := ReadKeycloakRecord(c)
	if err != nil {
		return m.Fail("keycloak-check", err.Error()+" Nothing was changed.", keycloakCode(err), "record read failed")
	}
	ten, found, err := readKeycloakTenant(c)
	switch {
	case err != nil:
		return m.Fail("keycloak-check", fmt.Sprintf("Cannot read AITenant %s/%s: %v. Nothing was changed.", maasAITenantNamespace, keycloakAITenant, err), keycloakCode(err), "tenant read failed")
	case !found:
		return m.Fail("keycloak-check", "MaaS has no tenant (AITenant "+maasAITenantNamespace+"/"+keycloakAITenant+"). Set up MaaS first. Nothing was changed.", "prerequisites", "no tenant")
	}
	if ok, msg := ten.ready(); !ok {
		return m.Fail("keycloak-check", "MaaS's tenant is not Ready ("+kube.TruncateText(msg, 300)+"). Nothing was changed.", "prerequisites", "tenant not ready")
	}
	if why := keycloakTenantRefusal(ten, rec.Issuer); why != "" {
		return m.Fail("keycloak-check", why+" Nothing was changed.", "not_managed", "foreign oidc")
	}
	legacy, err := readLegacyTenantOIDC(c)
	if err != nil {
		return m.Fail("keycloak-check", fmt.Sprintf("Cannot read the legacy Tenant %s/default-tenant, so this tool cannot tell whether someone set its external OIDC: %v. Nothing was changed.", MaaSTenantNamespace, err), keycloakCode(err), "legacy tenant read failed")
	}
	if legacy {
		return m.Fail("keycloak-check", "The legacy Tenant "+MaaSTenantNamespace+"/default-tenant has spec.externalOIDC, which MaaS migrates to the AITenant; this tool does not change another sign-in setup. Nothing was changed.", "not_managed", "legacy oidc")
	}
	tns := ten.Status.TenantNamespace
	if !dnsLabel.MatchString(tns) {
		return m.Fail("keycloak-check", fmt.Sprintf("The tenant reports no usable namespace (status.tenantNamespace %q) for the client secret's copy. Nothing was changed.", tns), "prerequisites", "no tenant namespace")
	}
	host, err := keycloakGatewayHost(c)
	if err != nil {
		return m.Fail("keycloak-check", fmt.Sprintf("Cannot read Gateway %s/%s: %v. Nothing was changed.", inferenceGatewayNamespace, MaaSGatewayName, err), keycloakCode(err), "gateway read failed")
	}
	if _, err := keycloakHTTPS(host, "/"); err != nil {
		return m.Fail("keycloak-check", "The MaaS gateway has no host name, which the client's redirect needs. Nothing was changed.", "prerequisites", "no gateway host")
	}
	ns, nsFound, err := readKeycloakNamespace(c)
	switch {
	case err != nil:
		return m.Fail("keycloak-check", fmt.Sprintf("Cannot read namespace %s: %v. Nothing was changed.", KeycloakNamespace, err), keycloakCode(err), "namespace read failed")
	case nsFound && !ns.HasToolLabel():
		return m.Fail("keycloak-check", "Namespace "+KeycloakNamespace+" exists and was not created by this tool, so Set up does not use it. Nothing was changed.", "not_managed", "foreign namespace")
	case nsFound && ns.Terminating():
		return m.Fail("keycloak-check", "Namespace "+KeycloakNamespace+" is being deleted. Set up again once it is gone. Nothing was changed.", "terminating", "namespace terminating")
	}
	m.Step("keycloak-check", "success", "MaaS's tenant is Ready and its sign-in is free for this realm. Set up changes sign-in for the whole tenant: every MaaS user can also sign in with the realm's test users.")

	// The operator.
	if res, stop := keycloakStopped(m, "keycloak-operator", "Nothing was changed."); stop {
		return res, nil
	}
	m.Step("keycloak-operator", "running", "Installing the Red Hat build of Keycloak operator in "+KeycloakNamespace)
	subFound := false
	var sub keycloakSubscription
	if nsFound {
		if sub, subFound, err = readKeycloakSubscription(c); err != nil {
			return m.Fail("keycloak-operator", fmt.Sprintf("Cannot read Subscription %s/%s: %v. Nothing was changed.", KeycloakNamespace, keycloakSubName, err), keycloakCode(err), "subscription read failed")
		}
	}
	if subFound && !sub.Metadata.HasToolLabel() {
		return m.Fail("keycloak-operator", "Subscription "+KeycloakNamespace+"/"+keycloakSubName+" was not created by this tool. Nothing was changed.", "not_managed", "foreign subscription")
	}
	if !subFound {
		plan, why, code := envkit.PlanOperatorInstall(c, keycloakOperator)
		if plan == nil {
			return m.Fail("keycloak-operator", why, code, "operator plan refused")
		}
		made, err := envkit.CreateOperatorObjects(c, plan, false)
		if err != nil {
			return m.Fail("keycloak-operator", fmt.Sprintf("%v. Created: %s. %s", err, kube.FirstNonEmpty(strings.Join(made, ", "), "nothing"), next), keycloakCode(err), "operator install failed")
		}
		if plan.NSMissing {
			if meta, ok, err := readKeycloakNamespace(c); err == nil && ok {
				rec.NamespaceUID = meta.UID
			}
		}
		if s, ok, err := readKeycloakSubscription(c); err == nil && ok {
			rec.SubscriptionUID = s.Metadata.UID
		}
		if err := writeKeycloakRecord(c, rec); err != nil {
			return m.Fail("keycloak-operator", err.Error(), keycloakCode(err), "record write failed")
		}
		m.Step("keycloak-operator", "running", "Created "+strings.Join(made, ", ")+" (channel "+plan.Channel+")")
	}
	progress, err := keycloakWaitOperator(c, func(text string) {
		m.Step("keycloak-operator", "running", text)
	})
	if err != nil || !progress.done {
		why := kube.FirstNonEmpty(progress.failed, fmt.Sprintf("OLM did not finish within %s (%s)", envkit.OperatorTimeout, kube.FirstNonEmpty(progress.text, "no progress")))
		if err != nil {
			why = err.Error()
		}
		return m.Fail("keycloak-operator", "The RHBK operator is not installed: "+why+". "+next, "timeout", "operator wait")
	}
	var api string
	ok, err := keycloakWait(c, keycloakAPITimeout, func(cc *kube.Client) (bool, error) {
		v, err := keycloakServedVersion(cc)
		api = v
		return v != "", err
	})
	if err != nil || !ok {
		return m.Fail("keycloak-operator", fmt.Sprintf("%s is installed, but the API server does not serve %s%s. %s", progress.csv, keycloakGroup, errSuffixText(err), next), "timeout", "keycloak api wait")
	}
	m.Step("keycloak-operator", "success", progress.csv+" is installed; Keycloak's API is "+api)

	// The Secrets.
	if res, stop := keycloakStopped(m, "keycloak-secrets", next); stop {
		return res, nil
	}
	m.Step("keycloak-secrets", "running", "Generating the database login, the client secret and the test users' passwords")
	if rec.OrgID == "" {
		if rec.OrgID, err = newKeycloakOrgID(); err != nil {
			return m.Fail("keycloak-secrets", err.Error(), "internal", "random failed")
		}
	}
	for _, s := range []struct {
		name, path string
		keys       []string
		uid        *string
	}{
		{keycloakDBSecret, rhoai.NamespacedPath("v1", "secrets", KeycloakNamespace, keycloakDBSecret), []string{"password"}, &rec.DBSecretUID},
		{keycloakRealmSecret, rhoai.NamespacedPath("v1", "secrets", KeycloakNamespace, keycloakRealmSecret), []string{keycloakClientSecretKey, keycloakUsers[0].Key, keycloakUsers[1].Key, keycloakUsers[2].Key}, &rec.RealmSecretUID},
	} {
		meta, _, found, err := readKeycloakSecret(c, s.name)
		if err != nil {
			return m.Fail("keycloak-secrets", fmt.Sprintf("Cannot read Secret %s/%s: %v. %s", KeycloakNamespace, s.name, err, next), keycloakCode(err), "secret read failed")
		}
		uid, err := keycloakEnsure(c, "Secret "+KeycloakNamespace+"/"+s.name, meta, found, *s.uid, keycloakSecretPending(s.name), KeycloakNamespace, s.name,
			rhoai.NamespacedPath("v1", "secrets", KeycloakNamespace, ""), s.path, func() (map[string]any, error) {
				data := map[string]string{}
				if s.name == keycloakDBSecret {
					data["username"] = keycloakDBUser
				}
				for _, k := range s.keys {
					v, err := newKeycloakSecret()
					if err != nil {
						return nil, err
					}
					data[k] = v
				}
				return keycloakSecretObject(KeycloakNamespace, s.name, data), nil
			})
		if err != nil {
			return m.Fail("keycloak-secrets", err.Error()+". "+next, keycloakCode(err), "secret")
		}
		*s.uid = uid
		if err := writeKeycloakRecord(c, rec); err != nil {
			return m.Fail("keycloak-secrets", err.Error(), keycloakCode(err), "record write failed")
		}
	}
	m.Step("keycloak-secrets", "success", "Secrets "+keycloakDBSecret+" and "+keycloakRealmSecret+" are ready (read them only with your own token)")

	// The database.
	if res, stop := keycloakStopped(m, "keycloak-database", next); stop {
		return res, nil
	}
	image, how := maasPOCImage(c)
	m.Step("keycloak-database", "running", "Starting PostgreSQL ("+image+", "+how+")")
	db, found, err := readKeycloakDB(c)
	if err != nil {
		return m.Fail("keycloak-database", fmt.Sprintf("Cannot read StatefulSet %s/%s: %v. %s", KeycloakNamespace, keycloakDBName, err, next), keycloakCode(err), "db read failed")
	}
	if rec.DBUID, err = keycloakEnsure(c, "StatefulSet "+KeycloakNamespace+"/"+keycloakDBName, db.Metadata, found, rec.DBUID, keycloakDBPending(), KeycloakNamespace, keycloakDBName,
		rhoai.NamespacedPath("apps/v1", "statefulsets", KeycloakNamespace, ""), rhoai.NamespacedPath("apps/v1", "statefulsets", KeycloakNamespace, keycloakDBName),
		func() (map[string]any, error) { return keycloakDBObject(image), nil }); err != nil {
		return m.Fail("keycloak-database", err.Error()+". "+next, keycloakCode(err), "db")
	}
	if err := writeKeycloakRecord(c, rec); err != nil {
		return m.Fail("keycloak-database", err.Error(), keycloakCode(err), "record write failed")
	}
	svc, found, err := readKeycloakDBService(c)
	if err != nil {
		return m.Fail("keycloak-database", fmt.Sprintf("Cannot read Service %s/%s: %v. %s", KeycloakNamespace, keycloakDBName, err, next), keycloakCode(err), "db service read failed")
	}
	if rec.DBServiceUID, err = keycloakEnsure(c, "Service "+KeycloakNamespace+"/"+keycloakDBName, svc, found, rec.DBServiceUID, keycloakDBServicePending(), KeycloakNamespace, keycloakDBName,
		rhoai.NamespacedPath("v1", "services", KeycloakNamespace, ""), rhoai.NamespacedPath("v1", "services", KeycloakNamespace, keycloakDBName),
		func() (map[string]any, error) { return keycloakDBServiceObject(), nil }); err != nil {
		return m.Fail("keycloak-database", err.Error()+". "+next, keycloakCode(err), "db service")
	}
	if err := writeKeycloakRecord(c, rec); err != nil {
		return m.Fail("keycloak-database", err.Error(), keycloakCode(err), "record write failed")
	}
	ok, err = keycloakWait(c, keycloakDBTimeout, func(cc *kube.Client) (bool, error) {
		db, found, err := readKeycloakDB(cc)
		return found && db.Status.ReadyReplicas > 0, err
	})
	if err != nil || !ok {
		return m.Fail("keycloak-database", fmt.Sprintf("PostgreSQL is not ready within %s%s. %s", keycloakDBTimeout, errSuffixText(err), next), "timeout", "db wait")
	}
	m.Step("keycloak-database", "success", "PostgreSQL is running, with a "+keycloakDBStorage+" volume")

	// Keycloak.
	if res, stop := keycloakStopped(m, "keycloak-server", next); stop {
		return res, nil
	}
	m.Step("keycloak-server", "running", "Starting Keycloak")
	kc, found, err := readKeycloakCR(c, api)
	if err != nil {
		return m.Fail("keycloak-server", fmt.Sprintf("Cannot read Keycloak %s/%s: %v. %s", KeycloakNamespace, keycloakCRName, err, next), keycloakCode(err), "keycloak read failed")
	}
	if rec.KeycloakUID, err = keycloakEnsure(c, "Keycloak "+KeycloakNamespace+"/"+keycloakCRName, kc.Metadata, found, rec.KeycloakUID, keycloakCRPending(), KeycloakNamespace, keycloakCRName,
		rhoai.NamespacedPath(keycloakGroup+"/"+api, "keycloaks", KeycloakNamespace, ""), rhoai.NamespacedPath(keycloakGroup+"/"+api, "keycloaks", KeycloakNamespace, keycloakCRName),
		func() (map[string]any, error) { return keycloakObject(api), nil }); err != nil {
		return m.Fail("keycloak-server", err.Error()+". "+next, keycloakCode(err), "keycloak")
	}
	rec.KeycloakAPI = api
	if err := writeKeycloakRecord(c, rec); err != nil {
		return m.Fail("keycloak-server", err.Error(), keycloakCode(err), "record write failed")
	}
	var problem string
	ok, err = keycloakWait(c, keycloakServerTimeout, func(cc *kube.Client) (bool, error) {
		k, found, err := readKeycloakCR(cc, api)
		if err != nil || !found {
			return false, err
		}
		kc, problem = k, k.errorText()
		s, _ := k.condition("Ready")
		return s == "True" || problem != "", nil
	})
	switch {
	case err != nil:
		return m.Fail("keycloak-server", "Cannot read Keycloak's state: "+err.Error()+". "+next, keycloakCode(err), "keycloak wait")
	case problem != "":
		return m.Fail("keycloak-server", "Keycloak reports errors: "+kube.TruncateText(problem, 300)+". "+next, "prerequisites", "keycloak errors")
	case !ok:
		return m.Fail("keycloak-server", fmt.Sprintf("Keycloak is not Ready within %s. %s", keycloakServerTimeout, next), "timeout", "keycloak wait")
	}
	issuer := keycloakIssuer(kc.Spec.Hostname.Hostname)
	if _, err := keycloakIssuerHost(issuer); err != nil || kc.Spec.Hostname.Hostname == "" {
		return m.Fail("keycloak-server", "Keycloak is Ready but its operator set no usable host name (spec.hostname.hostname). "+next, "prerequisites", "no keycloak host")
	}
	if rec.TenantPatched && rec.Issuer != "" && rec.Issuer != issuer {
		return m.Fail("keycloak-server", "Keycloak's host changed since the tenant was connected ("+rec.Issuer+" is in spec.oidc). Clean up, then set up again. "+next, "conflict", "issuer changed")
	}
	rec.Issuer = issuer
	rec.TrustWarning = keycloakTrustWarning(c.Context(), issuer)
	if err := writeKeycloakRecord(c, rec); err != nil {
		return m.Fail("keycloak-server", err.Error(), keycloakCode(err), "record write failed")
	}
	msg := "Keycloak is Ready at https://" + kc.Spec.Hostname.Hostname
	if rec.TrustWarning != "" {
		msg += ". Warning: " + rec.TrustWarning
	}
	m.Step("keycloak-server", "success", msg)

	// The realm.
	if res, stop := keycloakStopped(m, "keycloak-realm", next); stop {
		return res, nil
	}
	if rec.RealmDone {
		m.Step("keycloak-realm", "success", "Realm "+keycloakRealm+" was imported before")
	} else {
		m.Step("keycloak-realm", "running", "Importing realm "+keycloakRealm)
		imp, found, err := readKeycloakRealmImport(c, api)
		if err != nil {
			return m.Fail("keycloak-realm", fmt.Sprintf("Cannot read KeycloakRealmImport %s/%s: %v. %s", KeycloakNamespace, keycloakImportCR, err, next), keycloakCode(err), "import read failed")
		}
		if rec.RealmImportUID, err = keycloakEnsure(c, "KeycloakRealmImport "+KeycloakNamespace+"/"+keycloakImportCR, imp.Metadata, found, rec.RealmImportUID, keycloakImportPending(), KeycloakNamespace, keycloakImportCR,
			rhoai.NamespacedPath(keycloakGroup+"/"+api, "keycloakrealmimports", KeycloakNamespace, ""), rhoai.NamespacedPath(keycloakGroup+"/"+api, "keycloakrealmimports", KeycloakNamespace, keycloakImportCR),
			func() (map[string]any, error) { return keycloakRealmImportObject(api, host, rec.OrgID), nil }); err != nil {
			return m.Fail("keycloak-realm", err.Error()+". "+next, keycloakCode(err), "import")
		}
		if err := writeKeycloakRecord(c, rec); err != nil {
			return m.Fail("keycloak-realm", err.Error(), keycloakCode(err), "record write failed")
		}
		problem = ""
		ok, err := keycloakWait(c, keycloakRealmTimeout, func(cc *kube.Client) (bool, error) {
			k, found, err := readKeycloakRealmImport(cc, api)
			if err != nil || !found {
				return false, err
			}
			problem = k.errorText()
			s, _ := k.condition("Done")
			return s == "True" || problem != "", nil
		})
		switch {
		case err != nil:
			return m.Fail("keycloak-realm", "Cannot read the realm import's state: "+err.Error()+". "+next, keycloakCode(err), "import wait")
		case problem != "":
			return m.Fail("keycloak-realm", "The realm import failed: "+kube.TruncateText(problem, 300)+". "+next, "prerequisites", "import errors")
		case !ok:
			return m.Fail("keycloak-realm", fmt.Sprintf("The realm import is not Done within %s. %s", keycloakRealmTimeout, next), "timeout", "import wait")
		}
		// The import is done once: its CR is deleted, as the realm import
		// guide advises (the realm stays; a changed CR would not update it).
		if _, err := kube.DeleteWithUID(c, rhoai.NamespacedPath(keycloakGroup+"/"+api, "keycloakrealmimports", KeycloakNamespace, keycloakImportCR), rec.RealmImportUID); err != nil && !kube.IsK8sNotFound(err) {
			return m.Fail("keycloak-realm", "The realm is imported, but its KeycloakRealmImport could not be deleted: "+err.Error()+". "+next, keycloakCode(err), "import delete failed")
		}
		rec.RealmImportUID, rec.RealmDone = "", true
		if err := writeKeycloakRecord(c, rec); err != nil {
			return m.Fail("keycloak-realm", err.Error(), keycloakCode(err), "record write failed")
		}
		m.Step("keycloak-realm", "success", "Realm "+keycloakRealm+" is imported, with client "+KeycloakClientID+" and users "+strings.Join(keycloakUserNames(), ", ")+"; its import is deleted")
	}

	// The tenant.
	if res, stop := keycloakStopped(m, "keycloak-tenant", next); stop {
		return res, nil
	}
	m.Step("keycloak-tenant", "running", "Connecting MaaS's tenant to the realm")
	if res := keycloakConnectTenant(m, &rec, issuer, next); res != nil {
		return res, nil
	}
	ok, err = keycloakWait(c, keycloakAuthTimeout, func(cc *kube.Client) (bool, error) {
		has, err := readKeycloakGatewayAuth(cc, issuer)
		return has, err
	})
	if err != nil || !ok {
		return m.Fail("keycloak-tenant", fmt.Sprintf("spec.oidc is set, but the MaaS gateway's AuthPolicy did not take the realm within %s%s. Check the tenant's conditions. %s", keycloakAuthTimeout, errSuffixText(err), next), "timeout", "authpolicy wait")
	}
	m.Step("keycloak-tenant", "success", "The MaaS gateway accepts the realm's tokens next to OpenShift sign-in and API keys")
	done := "The test sign-in is set up: realm " + keycloakRealm + " (issuer " + issuer + ") with users " + strings.Join(keycloakUserNames(), ", ") +
		". Check each user on the MaaS tab; Show password reveals one. It is a test identity provider, not a supported production setup. MaaS API keys a test user makes bind to the catch-all subscription with organization null."
	if rec.TrustWarning != "" {
		done += " Warning: " + rec.TrustWarning
	}
	return m.Done(done)
}

// keycloakTenantRefusal says why Set up must not touch the tenant's
// spec.oidc: someone else set it, or it carries this tool's mark but names
// another issuer.
func keycloakTenantRefusal(ten keycloakTenant, issuer string) string {
	switch ten.oidcOwner(issuer) {
	case "foreign":
		return "The tenant's spec.oidc was set by someone else (issuer " + ten.issuer() + "). This tool does not change another sign-in setup; remove it first if it is not needed."
	case "drifted":
		return "The tenant's spec.oidc carries this tool's mark but names issuer " + ten.issuer() + ": someone changed it since. This tool leaves it as it is."
	}
	return ""
}

// keycloakConnectTenant copies the client secret into the tenant namespace
// and sets spec.oidc and the mark in one merge patch at the resourceVersion
// just read (re-checked: nobody set spec.oidc in between). It returns the
// failed result, or nil.
func keycloakConnectTenant(m *Run, rec *KeycloakRecord, issuer, next string) *types.OperationResponse {
	c := m.Client
	ten, found, err := readKeycloakTenant(c)
	if err != nil || !found {
		res, _ := m.Fail("keycloak-tenant", fmt.Sprintf("Cannot read AITenant %s/%s again%s. %s", maasAITenantNamespace, keycloakAITenant, errSuffixText(err), next), keycloakCode(err), "tenant read failed")
		return res
	}
	if why := keycloakTenantRefusal(ten, issuer); why != "" {
		res, _ := m.Fail("keycloak-tenant", why+" "+next, "not_managed", "foreign oidc")
		return res
	}
	tns := ten.Status.TenantNamespace
	if !dnsLabel.MatchString(tns) || (rec.TenantNamespace != "" && rec.TenantNamespace != tns && rec.TenantSecretUID != "") {
		res, _ := m.Fail("keycloak-tenant", fmt.Sprintf("The tenant's namespace %q is not the one this tool recorded (%q). Clean up, then set up again. %s", tns, rec.TenantNamespace, next), "conflict", "tenant namespace changed")
		return res
	}
	meta, found, err := readKeycloakTenantSecret(c, tns)
	if err != nil {
		res, _ := m.Fail("keycloak-tenant", fmt.Sprintf("Cannot read Secret %s/%s: %v. %s", tns, keycloakTenantSecret, err, next), keycloakCode(err), "tenant secret read failed")
		return res
	}
	uid, err := keycloakEnsure(c, "Secret "+tns+"/"+keycloakTenantSecret, meta, found, rec.TenantSecretUID, keycloakTenantSecretPending(), tns, keycloakTenantSecret,
		rhoai.NamespacedPath("v1", "secrets", tns, ""), rhoai.NamespacedPath("v1", "secrets", tns, keycloakTenantSecret), func() (map[string]any, error) {
			_, data, ok, err := readKeycloakSecret(c, keycloakRealmSecret)
			if err != nil {
				return nil, err
			}
			if !ok || data[keycloakClientSecretKey] == "" {
				return nil, errors.New("secret " + KeycloakNamespace + "/" + keycloakRealmSecret + " has no client secret")
			}
			return keycloakSecretObject(tns, keycloakTenantSecret, map[string]string{keycloakClientSecretKey: data[keycloakClientSecretKey]}), nil
		})
	if err != nil {
		res, _ := m.Fail("keycloak-tenant", err.Error()+". "+next, keycloakCode(err), "tenant secret")
		return res
	}
	rec.TenantSecretUID, rec.TenantNamespace = uid, tns
	if err := writeKeycloakRecord(c, *rec); err != nil {
		res, _ := m.Fail("keycloak-tenant", err.Error(), keycloakCode(err), "record write failed")
		return res
	}
	if ten.oidcOwner(issuer) == "ours" && ten.issuer() == issuer {
		return nil
	}
	path := rhoai.NamespacedPath(MaaSAPI(c), "aitenants", maasAITenantNamespace, keycloakAITenant)
	if _, _, err := c.Do(http.MethodPatch, path, "application/merge-patch+json", keycloakTenantPatch(issuer, ten.Metadata.ResourceVersion, false), keycloakFieldManager()); err != nil {
		why := err.Error()
		if kube.IsK8sConflict(err) {
			why = "the tenant changed while Set up read it; set up again"
		}
		res, _ := m.Fail("keycloak-tenant", "Cannot set the tenant's spec.oidc: "+why+". "+next, keycloakCode(err), "tenant patch failed")
		return res
	}
	rec.TenantPatched = true
	if err := writeKeycloakRecord(c, *rec); err != nil {
		res, _ := m.Fail("keycloak-tenant", err.Error(), keycloakCode(err), "record write failed")
		return res
	}
	m.Step("keycloak-tenant", "running", "AITenant "+maasAITenantNamespace+"/"+keycloakAITenant+": spec.oidc names the realm; waiting for the MaaS gateway's AuthPolicy")
	return nil
}

// keycloakDelete deletes the object at path when it still has the recorded
// UID: gone (deleted or not there) or kept (it is another object now).
func keycloakDelete(c *kube.Client, path, uid string) (gone bool, err error) {
	if uid == "" {
		return true, nil
	}
	_, err = kube.DeleteWithUID(c, path, uid)
	switch {
	case err == nil, kube.IsK8sNotFound(err):
		return true, nil
	case kube.IsK8sConflict(err):
		return false, nil
	}
	return false, err
}

func keycloakTeardown(m *Run) (*types.OperationResponse, error) {
	c := m.Client
	const next = "What is left stays recorded: Clean up again goes on."
	m.Step("keycloak-check", "running", "Checking what this tool's Set up created")
	resolveKeycloakPending(c)
	rec, err := ReadKeycloakRecord(c)
	if err != nil {
		return m.Fail("keycloak-check", err.Error()+" Nothing was changed.", keycloakCode(err), "record read failed")
	}
	ten, tenFound, err := readKeycloakTenant(c)
	if err != nil {
		return m.Fail("keycloak-check", fmt.Sprintf("Cannot read AITenant %s/%s, so this tool cannot tell whether its sign-in is still this tool's: %v. Nothing was changed.", maasAITenantNamespace, keycloakAITenant, err), keycloakCode(err), "tenant read failed")
	}
	owner := "none"
	if tenFound {
		owner = ten.oidcOwner(rec.Issuer)
	}
	staleMark := tenFound && owner == "none" && ten.mark() != ""
	if rec.Empty() && owner != "ours" && !staleMark {
		m.Step("keycloak-check", "success", "Nothing to clean up")
		return m.Done("This tool's record names nothing of a test sign-in to clean up.")
	}
	m.Step("keycloak-check", "success", "Found what Set up created")
	var kept []string

	// 1. The test users' API keys, with their own tokens, while MaaS still
	// accepts the realm.
	m.Step("keycloak-keys", "running", "Revoking the test users' MaaS API keys, each with its own Keycloak token")
	switch {
	case owner != "ours" || rec.Issuer == "" || !rec.RealmDone:
		m.Step("keycloak-keys", "skipped", "The tenant does not accept the realm's tokens, so no test user could have made a key since")
	default:
		host, herr := keycloakGatewayHost(c)
		_, data, found, serr := readKeycloakSecret(c, keycloakRealmSecret)
		var lines, commands []string
		for _, u := range keycloakUsers {
			var left keycloakKeysLeft
			switch {
			case herr != nil || host == "":
				left = keycloakKeysLeft{user: u.Username, problem: "the MaaS gateway has no host name" + errSuffixText(herr)}
			case serr != nil || !found:
				left = keycloakKeysLeft{user: u.Username, problem: "the realm's Secret is unreadable" + errSuffixText(serr)}
			default:
				left = revokeKeycloakUserKeys(c.Context(), host, rec.Issuer, data[keycloakClientSecretKey], u, data[u.Key])
			}
			line := fmt.Sprintf("%s: %d revoked", u.Username, left.revoked)
			if left.problem != "" {
				line += "; not finished (" + left.problem + ")"
				commands = append(commands, KeycloakAdminKeyCommands(host, u.Username))
				kept = append(kept, "MaaS API keys of "+u.Username+" may be left (they keep working after the realm is gone); the run's log has the commands that revoke them")
			}
			lines = append(lines, line)
		}
		if len(commands) > 0 {
			msg := "Some keys may be left: " + strings.Join(lines, ". ") + ". Clean up goes on. A cluster-admin can revoke them:\n" + strings.Join(commands, "\n")
			m.Logs = append(m.Logs, msg)
			if m.Emit != nil {
				m.Emit(types.UpdateStepEvent{Step: "keycloak-keys", Status: "success", Message: "Some keys may be left: " + strings.Join(lines, ". "), Detail: strings.Join(commands, "\n")})
			}
		} else {
			m.Step("keycloak-keys", "success", strings.Join(lines, ". "))
		}
	}
	if res, stop := keycloakStopped(m, "keycloak-tenant", next); stop {
		return res, nil
	}

	// 2. The tenant's spec.oidc and the mark, only while they are this tool's.
	m.Step("keycloak-tenant", "running", "Removing the realm from MaaS's tenant")
	path := rhoai.NamespacedPath(MaaSAPI(c), "aitenants", maasAITenantNamespace, keycloakAITenant)
	switch {
	case owner == "ours" || staleMark:
		if _, _, err := c.Do(http.MethodPatch, path, "application/merge-patch+json", keycloakTenantPatch("", ten.Metadata.ResourceVersion, true), keycloakFieldManager()); err != nil {
			why := err.Error()
			if kube.IsK8sConflict(err) {
				why = "the tenant changed while Clean up read it; clean up again"
			}
			return m.Fail("keycloak-tenant", "Cannot remove the tenant's spec.oidc: "+why+". "+next, keycloakCode(err), "tenant patch failed")
		}
		rec.TenantPatched = false
		if err := writeKeycloakRecord(c, rec); err != nil {
			return m.Fail("keycloak-tenant", err.Error(), keycloakCode(err), "record write failed")
		}
		if owner == "ours" {
			issuer := ten.issuer()
			ok, err := keycloakWait(c, keycloakAuthTimeout, func(cc *kube.Client) (bool, error) {
				has, err := readKeycloakGatewayAuth(cc, issuer)
				return !has, err
			})
			if err != nil || !ok {
				return m.Fail("keycloak-tenant", fmt.Sprintf("spec.oidc is removed, but the MaaS gateway's AuthPolicy still names the realm after %s%s. %s", keycloakAuthTimeout, errSuffixText(err), next), "timeout", "authpolicy wait")
			}
		}
		m.Step("keycloak-tenant", "success", "MaaS's tenant has no external OIDC sign-in again; OpenShift sign-in and API keys are as before")
	case owner == "drifted":
		kept = append(kept, "The tenant's spec.oidc: it carries this tool's mark but names issuer "+ten.issuer()+", so someone changed it; it is left as it is")
		m.Step("keycloak-tenant", "skipped", "The tenant's spec.oidc names issuer "+ten.issuer()+", not this tool's: left as it is")
	default:
		rec.TenantPatched = false
		m.Step("keycloak-tenant", "skipped", "The tenant's spec.oidc is not this tool's: nothing to remove")
	}

	// 3. The client secret's copy in the tenant namespace.
	m.Step("keycloak-tenant-secret", "running", "Deleting the client secret's copy in the tenant namespace")
	switch {
	case rec.TenantSecretUID == "":
		m.Step("keycloak-tenant-secret", "skipped", "This tool recorded no copy")
	case owner == "drifted":
		kept = append(kept, "Secret "+rec.TenantNamespace+"/"+keycloakTenantSecret+", which the changed spec.oidc may still name")
		m.Step("keycloak-tenant-secret", "skipped", "Kept: the changed spec.oidc may still name it")
	default:
		gone, err := keycloakDelete(c, rhoai.NamespacedPath("v1", "secrets", rec.TenantNamespace, keycloakTenantSecret), rec.TenantSecretUID)
		if err != nil {
			return m.Fail("keycloak-tenant-secret", "Cannot delete Secret "+rec.TenantNamespace+"/"+keycloakTenantSecret+": "+err.Error()+". "+next, keycloakCode(err), "tenant secret delete failed")
		}
		if !gone {
			kept = append(kept, "Secret "+rec.TenantNamespace+"/"+keycloakTenantSecret+" (another object of that name now)")
		}
		rec.TenantSecretUID = ""
		if err := writeKeycloakRecord(c, rec); err != nil {
			return m.Fail("keycloak-tenant-secret", err.Error(), keycloakCode(err), "record write failed")
		}
		m.Step("keycloak-tenant-secret", "success", "Deleted Secret "+rec.TenantNamespace+"/"+keycloakTenantSecret)
	}
	if res, stop := keycloakStopped(m, "keycloak-server", next); stop {
		return res, nil
	}

	// 4. Keycloak (and any realm import left), then the database and the Secrets.
	m.Step("keycloak-server", "running", "Deleting Keycloak, its database and the Secrets")
	api, err := keycloakServedVersion(c)
	if err != nil {
		return m.Fail("keycloak-server", err.Error()+". "+next, keycloakCode(err), "keycloak api read failed")
	}
	if api != "" {
		gone, err := keycloakDelete(c, rhoai.NamespacedPath(keycloakGroup+"/"+api, "keycloakrealmimports", KeycloakNamespace, keycloakImportCR), rec.RealmImportUID)
		if err != nil {
			return m.Fail("keycloak-server", "Cannot delete KeycloakRealmImport "+keycloakImportCR+": "+err.Error()+". "+next, keycloakCode(err), "import delete failed")
		}
		if !gone {
			kept = append(kept, "KeycloakRealmImport "+KeycloakNamespace+"/"+keycloakImportCR+" (another object of that name now)")
		}
		rec.RealmImportUID = ""
		if rec.KeycloakUID != "" {
			gone, err := keycloakDelete(c, rhoai.NamespacedPath(keycloakGroup+"/"+api, "keycloaks", KeycloakNamespace, keycloakCRName), rec.KeycloakUID)
			if err != nil {
				return m.Fail("keycloak-server", "Cannot delete Keycloak "+keycloakCRName+": "+err.Error()+". "+next, keycloakCode(err), "keycloak delete failed")
			}
			if gone {
				uid := rec.KeycloakUID
				ok, err := keycloakWait(c, keycloakGoneTimeout, func(cc *kube.Client) (bool, error) {
					k, found, err := readKeycloakCR(cc, api)
					return err == nil && (!found || k.Metadata.UID != uid), err
				})
				if err != nil || !ok {
					return m.Fail("keycloak-server", fmt.Sprintf("Keycloak %s is still being deleted after %s%s. %s", keycloakCRName, keycloakGoneTimeout, errSuffixText(err), next), "timeout", "keycloak gone wait")
				}
			} else {
				kept = append(kept, "Keycloak "+KeycloakNamespace+"/"+keycloakCRName+" (another object of that name now)")
			}
		}
	}
	rec.KeycloakUID, rec.KeycloakAPI = "", ""
	if err := writeKeycloakRecord(c, rec); err != nil {
		return m.Fail("keycloak-server", err.Error(), keycloakCode(err), "record write failed")
	}
	for _, o := range []struct {
		desc, path string
		uid        *string
	}{
		{"StatefulSet " + keycloakDBName + " (its volume goes with it)", rhoai.NamespacedPath("apps/v1", "statefulsets", KeycloakNamespace, keycloakDBName), &rec.DBUID},
		{"Service " + keycloakDBName, rhoai.NamespacedPath("v1", "services", KeycloakNamespace, keycloakDBName), &rec.DBServiceUID},
		{"Secret " + keycloakDBSecret, rhoai.NamespacedPath("v1", "secrets", KeycloakNamespace, keycloakDBSecret), &rec.DBSecretUID},
		{"Secret " + keycloakRealmSecret, rhoai.NamespacedPath("v1", "secrets", KeycloakNamespace, keycloakRealmSecret), &rec.RealmSecretUID},
	} {
		gone, err := keycloakDelete(c, o.path, *o.uid)
		if err != nil {
			return m.Fail("keycloak-server", "Cannot delete "+o.desc+": "+err.Error()+". "+next, keycloakCode(err), "delete failed")
		}
		if !gone {
			kept = append(kept, o.desc+" in "+KeycloakNamespace+" (another object of that name now)")
		}
		*o.uid = ""
		if err := writeKeycloakRecord(c, rec); err != nil {
			return m.Fail("keycloak-server", err.Error(), keycloakCode(err), "record write failed")
		}
	}
	rec.RealmDone, rec.Issuer, rec.TrustWarning, rec.OrgID, rec.TenantNamespace = false, "", "", "", ""
	if err := writeKeycloakRecord(c, rec); err != nil {
		return m.Fail("keycloak-server", err.Error(), keycloakCode(err), "record write failed")
	}
	m.Step("keycloak-server", "success", "Deleted Keycloak, its database with its volume, and the Secrets")
	done := "The test sign-in is cleaned up. Kept: namespace " + KeycloakNamespace + " with the RHBK operator (like this tool's other prerequisite operators), and the Keycloak CRDs with OLM's ClusterRoles, which OLM always leaves."
	if len(kept) > 0 {
		done += " Also left: " + strings.Join(kept, ". ") + "."
	}
	done += " To remove the operator by hand: oc delete namespace " + KeycloakNamespace + "."
	return m.Done(done)
}
