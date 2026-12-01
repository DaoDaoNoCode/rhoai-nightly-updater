package serving

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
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
	// keycloakRouteTimeout bounds the wait for the default router to admit
	// the Route of Keycloak's Ingress.
	keycloakRouteTimeout = 2 * time.Minute
	keycloakGoneTimeout  = 3 * time.Minute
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
	return keycloakTeardown(m, req)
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
//
// secret: the object holds generated values (a Secret): an error of its
// create is said by its HTTP status or category only, since the API
// server's message can quote the object sent (as maasDBPlan.Redact guards
// the database URL).
func keycloakEnsure(c *kube.Client, desc string, cur kube.ObjectMeta, found bool, recorded string, kind record.PendingKind, project, name, collection, path string, secret bool, obj func() (map[string]any, error)) (string, error) {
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
	errText := func(err error) string {
		if secret {
			return kube.FactReadProblem(err)
		}
		return err.Error()
	}
	switch res.Outcome {
	case record.TrackedRecorded, record.TrackedChanged:
		return res.Meta.UID, nil
	case record.TrackedNotStarted:
		return "", &keycloakCreateError{"cannot create " + desc + ": " + record.ErrorSentence(c, res.Err), res.Err}
	case record.TrackedCreateFailed:
		msg := fmt.Sprintf("create %s: %s.", desc, errText(res.Err))
		if res.Kept {
			msg += record.PendingKeptNote
		}
		return "", &keycloakCreateError{msg, res.Err}
	case record.TrackedKept:
		return "", &keycloakCreateError{record.NotRecordedNorUndone(desc, res.Err, res.UndoErr), res.Err}
	}
	return "", &keycloakCreateError{fmt.Sprintf("%s was created, but this tool could not record it as its own (%s), so it was deleted again", desc, kube.FactReadProblem(res.Err)), res.Err}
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
			phase, msg, err := readKeycloakCSVPhase(cc, p.csv)
			if err != nil {
				return false, err
			}
			switch {
			case phase == "Failed":
				p.failed = "CSV " + p.csv + " failed: " + kube.TruncateText(kube.FirstNonEmpty(msg, "no message"), 300)
			case phase == "Succeeded" && (sub.Status.CurrentCSV == "" || sub.Status.CurrentCSV == p.csv):
				p.done = true
			}
			p.text = p.csv + ": " + kube.FirstNonEmpty(phase, "being created")
			if msg != "" && !p.done {
				p.text += " (" + kube.TruncateText(msg, 200) + ")"
			}
			if sub.Status.CurrentCSV != "" && sub.Status.CurrentCSV != p.csv {
				p.text += "; upgrading to " + sub.Status.CurrentCSV
			}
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
	// Set up never undoes a Clean up: what it waits for is checked before
	// anything is written, also before a pending create is adopted (a
	// second tab, a dialog left open, a direct request).
	connected := rec.Issuer != "" && ten.oidcOwner(rec.Issuer) == "ours"
	var gatewayNames bool
	var gatewayErr error
	if !connected && rec.Issuer != "" && len(rec.KeysUnverified) == 0 && rec.AuthIssuerPending == "" {
		gatewayNames, gatewayErr = keycloakGatewayNames(c, rec.Issuer)
	}
	if why := keycloakSetupWait(rec, connected, gatewayNames, gatewayErr); why != "" {
		return m.Fail("keycloak-check", why+" Nothing was changed.", "cleanup_unfinished", "setup waits for clean-up")
	}
	// Under the cluster lock: a create that could not be recorded is
	// adopted (or forgotten) before the record is read again.
	resolveKeycloakPending(c)
	if rec, err = ReadKeycloakRecord(c); err != nil {
		return m.Fail("keycloak-check", err.Error()+" Nothing was changed.", keycloakCode(err), "record read failed")
	}
	if keycloakLegacyRealm(rec) {
		return m.Fail("keycloak-check", "The realm was imported by an earlier build of this tool, whose test users are named rnu-kc-<kind> (a name an OpenShift user can also have). Clean up, then set up again. Nothing was changed.", "conflict", "legacy realm")
	}
	rec.UserScheme = keycloakUserPrefix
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
	switch n, err := readKeycloakAccessPolicies(c); {
	case err != nil:
		return m.Fail("keycloak-check", "Cannot read MaaS's access policies ("+kube.FactReadProblem(err)+"), so this tool cannot tell whether MaaS would add the sign-in to its gateway. Nothing was changed.", keycloakCode(err), "access policies read failed")
	case n == 0:
		return m.Fail("keycloak-check", keycloakNoAccessPolicy+" Nothing was changed.", "prerequisites", "no access policy")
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
	switch {
	case err != nil:
		return m.Fail("keycloak-operator", "Stopped waiting for the RHBK operator: "+err.Error()+". "+next, kube.FirstNonEmpty(kube.ErrorCodeFromK8sErr(err), "cancelled"), "operator wait failed")
	case progress.failed != "":
		return m.Fail("keycloak-operator", "The RHBK operator does not install: "+progress.failed+". Its Subscription "+KeycloakNamespace+"/"+keycloakSubName+" stays; a cluster-admin checks it (oc describe subscription "+keycloakSubName+" -n "+KeycloakNamespace+"). "+next, "prerequisites", "operator install failed")
	case !progress.done:
		return m.Fail("keycloak-operator", fmt.Sprintf("The RHBK operator is not installed after %s (%s). %s", envkit.OperatorTimeout, kube.FirstNonEmpty(progress.text, "no progress"), next), "timeout", "operator not ready")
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
			rhoai.NamespacedPath("v1", "secrets", KeycloakNamespace, ""), s.path, true, func() (map[string]any, error) {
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
		rhoai.NamespacedPath("apps/v1", "statefulsets", KeycloakNamespace, ""), rhoai.NamespacedPath("apps/v1", "statefulsets", KeycloakNamespace, keycloakDBName), false,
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
		rhoai.NamespacedPath("v1", "services", KeycloakNamespace, ""), rhoai.NamespacedPath("v1", "services", KeycloakNamespace, keycloakDBName), false,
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
		rhoai.NamespacedPath(keycloakGroup+"/"+api, "keycloaks", KeycloakNamespace, ""), rhoai.NamespacedPath(keycloakGroup+"/"+api, "keycloaks", KeycloakNamespace, keycloakCRName), false,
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
	if err := keycloakIssuerCheck(issuer); err != nil || kc.Spec.Hostname.Hostname == "" {
		return m.Fail("keycloak-server", "Keycloak is Ready but its operator set no usable host name (spec.hostname.hostname). "+next, "prerequisites", "no keycloak host")
	}
	// The host must be this tool's: the default router admitted the Route
	// of Keycloak's Ingress for it, not one someone else made first
	// (keycloakLiveIssuer).
	var routeWhy string
	ok, err = keycloakWait(c, keycloakRouteTimeout, func(cc *kube.Client) (bool, error) {
		why, err := readKeycloakRoute(cc, kc.Spec.Hostname.Hostname)
		if err == nil {
			// The last poll may fail on the ended deadline: the reason
			// before it stays.
			routeWhy = why
		}
		return err == nil && why == "", err
	})
	switch {
	case err != nil:
		return m.Fail("keycloak-server", "Cannot read Keycloak's Route: "+err.Error()+". "+next, keycloakCode(err), "route read failed")
	case !ok:
		return m.Fail("keycloak-server", "Keycloak's host is not this tool's: "+routeWhy+". MaaS is not pointed at it. "+next, "not_managed", "route not admitted")
	}
	if rec.TenantPatched && rec.Issuer != "" && rec.Issuer != issuer {
		return m.Fail("keycloak-server", "Keycloak's host changed since the tenant was connected ("+rec.Issuer+" is in spec.oidc). Clean up, then set up again. "+next, "conflict", "issuer changed")
	}
	rec.Issuer = issuer
	if err := writeKeycloakRecord(c, rec); err != nil {
		return m.Fail("keycloak-server", err.Error(), keycloakCode(err), "record write failed")
	}
	m.Step("keycloak-server", "success", "Keycloak is Ready at https://"+kc.Spec.Hostname.Hostname)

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
			rhoai.NamespacedPath(keycloakGroup+"/"+api, "keycloakrealmimports", KeycloakNamespace, ""), rhoai.NamespacedPath(keycloakGroup+"/"+api, "keycloakrealmimports", KeycloakNamespace, keycloakImportCR), false,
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
	// The public-trust check, once the realm exists: before its import the
	// issuer's discovery document is a 404, which says nothing about trust.
	rec.TrustWarning = keycloakTrustWarning(c.Context(), issuer)
	if err := writeKeycloakRecord(c, rec); err != nil {
		return m.Fail("keycloak-realm", err.Error(), keycloakCode(err), "record write failed")
	}
	if rec.TrustWarning != "" {
		m.Step("keycloak-realm", "success", "Realm "+keycloakRealm+" is there. Warning: "+rec.TrustWarning)
	}

	// The tenant.
	if res, stop := keycloakStopped(m, "keycloak-tenant", next); stop {
		return res, nil
	}
	m.Step("keycloak-tenant", "running", "Connecting MaaS's tenant to the realm")
	if res := keycloakConnectTenant(m, &rec, issuer, next); res != nil {
		return res, nil
	}
	// The AuthPolicy naming the realm is configuration; Kuadrant reporting
	// it Enforced for its current generation is what this tool can observe
	// of the gateway taking it. Whether a token gets through is what Check
	// on a user tries (keycloakModelsCall).
	var last keycloakGatewayAuth
	ok, err = keycloakWait(c, keycloakAuthTimeout, func(cc *kube.Client) (bool, error) {
		ga, err := readKeycloakGatewayAuth(cc, []string{issuer})
		if err == nil {
			last = ga
		}
		return ga.names && ga.enforced, err
	})
	if err != nil || !ok {
		why := "Check the tenant's conditions."
		if n, rerr := readKeycloakAccessPolicies(c); rerr == nil && n == 0 {
			why = keycloakNoAccessPolicy
		}
		if last.names {
			return m.Fail("keycloak-tenant", fmt.Sprintf("spec.oidc is set and the MaaS gateway's AuthPolicy names the realm, but Kuadrant did not report it enforced within %s%s. %s", keycloakAuthTimeout, errSuffixText(err), next), "timeout", "authpolicy enforcement wait")
		}
		return m.Fail("keycloak-tenant", fmt.Sprintf("spec.oidc is set, but the MaaS gateway's AuthPolicy did not take the realm within %s%s. %s %s", keycloakAuthTimeout, errSuffixText(err), why, next), "timeout", "authpolicy wait")
	}
	m.Step("keycloak-tenant", "success", "The MaaS gateway's AuthPolicy takes the realm's tokens next to OpenShift sign-in and API keys, and Kuadrant enforces it. Check on a user makes a real call.")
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
		rhoai.NamespacedPath("v1", "secrets", tns, ""), rhoai.NamespacedPath("v1", "secrets", tns, keycloakTenantSecret), true, func() (map[string]any, error) {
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
	// Right before the patch: the legacy Tenant again (MaaS migrates its
	// externalOIDC to the AITenant), and the issuer from the live CR and
	// its admitted Route.
	legacy, err := readLegacyTenantOIDC(c)
	switch {
	case err != nil:
		res, _ := m.Fail("keycloak-tenant", fmt.Sprintf("Cannot read the legacy Tenant %s/default-tenant again, so this tool cannot tell whether someone set its external OIDC: %v. %s", MaaSTenantNamespace, err, next), keycloakCode(err), "legacy tenant read failed")
		return res
	case legacy:
		res, _ := m.Fail("keycloak-tenant", "The legacy Tenant "+MaaSTenantNamespace+"/default-tenant has spec.externalOIDC now, which MaaS migrates to the AITenant; this tool does not change another sign-in setup. "+next, "not_managed", "legacy oidc")
		return res
	}
	live, why, err := keycloakLiveIssuer(c, *rec, &ten)
	switch {
	case err != nil:
		res, _ := m.Fail("keycloak-tenant", "Cannot check Keycloak's issuer: "+err.Error()+". "+next, keycloakCode(err), "issuer check failed")
		return res
	case why != "" || live != issuer:
		res, _ := m.Fail("keycloak-tenant", "MaaS is not pointed at the realm: "+kube.FirstNonEmpty(why, "the issuer changed")+". "+next, "not_managed", "issuer check refused")
		return res
	}
	// Keys may exist from the patch on: recorded before it.
	rec.WasConnected, rec.DropVerified = true, ""
	if err := writeKeycloakRecord(c, *rec); err != nil {
		res, _ := m.Fail("keycloak-tenant", err.Error(), keycloakCode(err), "record write failed")
		return res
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

// keycloakDeleteOutcome is what keycloakDelete did with a recorded object.
type keycloakDeleteOutcome int

const (
	// keycloakDeleted: this run deleted it.
	keycloakDeleted keycloakDeleteOutcome = iota
	// keycloakAlreadyGone: it was not there (or nothing was recorded).
	keycloakAlreadyGone
	// keycloakReplaced: another object of that name is there now; kept.
	keycloakReplaced
)

// keycloakDelete deletes the object at path when it still has the recorded
// UID: deleted, already gone (not there), or kept (it is another object
// now).
func keycloakDelete(c *kube.Client, path, uid string) (keycloakDeleteOutcome, error) {
	if uid == "" {
		return keycloakAlreadyGone, nil
	}
	_, err := kube.DeleteWithUID(c, path, uid)
	switch {
	case err == nil:
		return keycloakDeleted, nil
	case kube.IsK8sNotFound(err):
		return keycloakAlreadyGone, nil
	case kube.IsK8sConflict(err):
		return keycloakReplaced, nil
	}
	return keycloakReplaced, err
}

// keycloakTenantRefersTo says whether ten's spec.oidc names the client
// secret's copy in namespace ns (clientSecretRef, read in the tenant
// namespace).
func keycloakTenantRefersTo(ten keycloakTenant, found bool, ns string) bool {
	if !found || len(ten.Spec.OIDC) == 0 || ten.Status.TenantNamespace != ns {
		return false
	}
	ref, _ := ten.Spec.OIDC["clientSecretRef"].(map[string]any)
	name, _ := ref["name"].(string)
	return name == keycloakTenantSecret
}

// keycloakExpectedIssuer is the issuer Clean up holds as this tool's: the
// recorded one, else the tenant's mark when it is this realm's issuer.
func keycloakExpectedIssuer(rec KeycloakRecord, ten keycloakTenant, found bool) string {
	if rec.Issuer != "" {
		return rec.Issuer
	}
	if found && ten.mark() != "" {
		if err := keycloakIssuerCheck(ten.mark()); err == nil {
			return ten.mark()
		}
	}
	return ""
}

func keycloakTeardown(m *Run, req types.KeycloakRequest) (*types.OperationResponse, error) {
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
	expected := keycloakExpectedIssuer(rec, ten, tenFound)
	marked := tenFound && ten.mark() != ""
	if rec.Empty() && !marked {
		m.Step("keycloak-check", "success", "Nothing to clean up")
		return m.Done("This tool's record names nothing of a test sign-in to clean up.")
	}
	// An issuer recovered from the tenant's mark is recorded: what the
	// gateway wait and the key commands check stays known on a retry.
	if rec.Issuer == "" && expected != "" {
		rec.Issuer = expected
		if err := writeKeycloakRecord(c, rec); err != nil {
			return m.Fail("keycloak-check", err.Error()+" Nothing was changed.", keycloakCode(err), "record write failed")
		}
	}
	m.Step("keycloak-check", "success", "Found what Set up created")
	var kept []string

	// 1. The test users' API keys, each with its own token, while MaaS
	// still accepts the realm. Never assumed revoked: what cannot be
	// verified is reported, with the commands that list and revoke it by
	// hand. While MaaS accepts the realm, a test user can still make a key
	// after this sweep, until the gateway stops accepting the realm's
	// tokens (step 2); no gateway call can list that key afterwards, and
	// MaaS has no control that stops key creation for one issuer first. So
	// a sweep that ran while the tenant accepted the realm leaves every
	// test user unverified, and only the admin's confirmation, once the
	// gateway no longer accepts the realm, clears them.
	m.Step("keycloak-keys", "running", "Revoking the test users' MaaS API keys, each with its own Keycloak token")
	var keyLines string
	// sweptAt: when a sweep ended while the tenant accepted the realm.
	var sweptAt time.Time
	// probeBaseline: the gateway accepted the probe user's token in this
	// run's sweep, so its later refusals mean the realm was dropped.
	probeBaseline := false
	tenantNames := tenFound && expected != "" && len(ten.Spec.OIDC) > 0 && ten.issuer() == expected
	confirmWhy := ""
	if req.ConfirmKeysRevoked {
		confirmWhy = keycloakConfirmRefusal(c, rec, tenantNames, expected)
	}
	switch {
	case req.ConfirmKeysRevoked && confirmWhy == "":
		rec.KeysUnverified, rec.WasConnected, rec.LegacyUsers = nil, false, false
		if err := writeKeycloakRecord(c, rec); err != nil {
			return m.Fail("keycloak-keys", err.Error(), keycloakCode(err), "record write failed")
		}
		m.Step("keycloak-keys", "skipped", "You confirmed that the test users' keys are revoked")
	case !rec.WasConnected && len(rec.KeysUnverified) == 0 && !marked:
		m.Step("keycloak-keys", "skipped", "The tenant never accepted the realm's tokens, so no test user made a key")
	default:
		if req.ConfirmKeysRevoked {
			m.Step("keycloak-keys", "running", "Your confirmation is not used: "+confirmWhy+", so a key made after you listed them cannot be ruled out. The keys are checked again.")
		}
		var why, issuer string
		switch {
		case expected == "":
			why = "no issuer of this tool's realm is recorded"
		case !tenantNames:
			why = "the tenant's spec.oidc no longer accepts the realm's tokens"
		default:
			tp := ten
			if ten.mark() == "" {
				// Its mark was removed, but spec.oidc still names the
				// realm: the gateway still accepts its tokens.
				tp.Metadata.Annotations = map[string]string{KeycloakIssuerAnnotation: expected}
			}
			var err error
			issuer, why, err = keycloakLiveIssuer(c, rec, &tp)
			if err != nil {
				why = "Keycloak's issuer cannot be checked (" + kube.FactReadProblem(err) + ")"
			}
		}
		host, herr := keycloakGatewayHost(c)
		_, data, found, serr := readKeycloakSecret(c, keycloakRealmSecret)
		var lines, outstanding []string
		problems := false
		legacy := keycloakLegacyRealm(rec)
		for _, u := range keycloakUsers {
			// A realm an earlier build imported has the legacy names: their
			// keys are listed, never revoked (revokeKeycloakUserKeys).
			name := u.Username
			if legacy {
				name = keycloakLegacyName(u)
			}
			var left keycloakKeysLeft
			switch {
			case why != "":
				left = keycloakKeysLeft{user: name, problem: why}
			case herr != nil || host == "":
				left = keycloakKeysLeft{user: name, problem: "the MaaS gateway has no host name" + errSuffixText(herr)}
			case serr != nil || !found:
				left = keycloakKeysLeft{user: name, problem: "the realm's Secret is unreadable"}
			default:
				left = revokeKeycloakUserKeys(c.Context(), host, issuer, data[keycloakClientSecretKey], name, data[u.Key], legacy)
			}
			if u.Kind == keycloakUsers[0].Kind && left.accepted {
				probeBaseline = true
			}
			line := fmt.Sprintf("%s: %d revoked", name, left.revoked)
			if left.problem != "" {
				line += "; not verified (" + left.problem + ")"
				problems = true
			}
			if left.problem != "" || tenantNames {
				outstanding = append(outstanding, name)
			}
			lines = append(lines, line)
		}
		if tenantNames {
			sweptAt = kube.Clock().Now()
		}
		// A legacy name an earlier build recorded (rnu-kc-<kind>) stays
		// until confirmed; nothing else from the record is carried over, so
		// only these exact names reach the printed commands.
		for _, name := range rec.KeysUnverified {
			if keycloakIsLegacyName(name) && !slices.Contains(outstanding, name) {
				outstanding = append(outstanding, name)
			}
		}
		keyLines = strings.Join(lines, ". ")
		rec.KeysUnverified = outstanding
		rec.WasConnected = len(outstanding) > 0
		rec.LegacyUsers = legacy && len(outstanding) > 0
		if err := writeKeycloakRecord(c, rec); err != nil {
			return m.Fail("keycloak-keys", err.Error(), keycloakCode(err), "record write failed")
		}
		if len(outstanding) > 0 {
			// The commands come only at the end, once the gateway was seen
			// to stop accepting the realm: a listing before that proves
			// nothing.
			msg := keyLines + ". MaaS accepts the realm's tokens until Clean up removes the realm from the tenant, so a key made after this cannot be ruled out"
			if problems || !tenantNames {
				msg = "Not verified: " + keyLines
			}
			msg += ". Clean up goes on: it waits until the MaaS gateway no longer accepts the realm, then gives the commands that list the keys"
			m.Logs = append(m.Logs, msg)
			if m.Emit != nil {
				m.Emit(types.UpdateStepEvent{Step: "keycloak-keys", Status: "failed", Message: msg, ErrorCode: "keys_unverified"})
			}
		} else {
			m.Step("keycloak-keys", "success", keyLines)
		}
	}
	if len(rec.KeysUnverified) > 0 && expected == "" {
		return m.Fail("keycloak-tenant", "The test users' MaaS API keys are not verified, and no issuer of the realm is recorded or marked on the tenant, so this tool cannot check whether MaaS still accepts the realm. Keycloak and the rest are kept, and no key commands are given: a listing could not be trusted. "+next, "keys_unverified", "no issuer")
	}
	if res, stop := keycloakStopped(m, "keycloak-tenant", next); stop {
		return res, nil
	}

	// 2. The tenant's spec.oidc and the mark, only while they are this
	// tool's, at the resourceVersion read after the keys step.
	m.Step("keycloak-tenant", "running", "Removing the realm from MaaS's tenant")
	ten, tenFound, err = readKeycloakTenant(c)
	if err != nil {
		return m.Fail("keycloak-tenant", fmt.Sprintf("Cannot read AITenant %s/%s again: %v. %s", maasAITenantNamespace, keycloakAITenant, err, next), keycloakCode(err), "tenant read failed")
	}
	owner := "none"
	if tenFound {
		owner = ten.oidcOwner(expected)
	}
	staleMark := tenFound && owner == "none" && ten.mark() != ""
	switch {
	case owner == "ours" || staleMark:
		if owner == "ours" {
			rec.AuthIssuerPending = ten.issuer()
			if err := writeKeycloakRecord(c, rec); err != nil {
				return m.Fail("keycloak-tenant", err.Error(), keycloakCode(err), "record write failed")
			}
		}
		path := rhoai.NamespacedPath(MaaSAPI(c), "aitenants", maasAITenantNamespace, keycloakAITenant)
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
		ten.Spec.OIDC = nil
	case owner == "drifted":
		kept = append(kept, "The tenant's spec.oidc: it carries this tool's mark but names issuer "+ten.issuer()+", so someone changed it; it is left as it is")
	}
	// Every attempt observes the realm's issuer gone from the gateway's
	// AuthPolicy before Keycloak is deleted: also when an earlier Clean up
	// removed spec.oidc and stopped before it saw that.
	var issuers []string
	for _, i := range []string{rec.AuthIssuerPending, expected} {
		if i != "" && !slices.Contains(issuers, i) {
			issuers = append(issuers, i)
		}
	}
	if tenFound && len(ten.Spec.OIDC) > 0 && slices.Contains(issuers, ten.issuer()) {
		return m.Fail("keycloak-tenant", "The tenant's spec.oidc still names this realm ("+ten.issuer()+") but is no longer this tool's (its mark "+KeycloakIssuerAnnotation+" is gone), so this tool does not remove it, and Keycloak stays while MaaS trusts it. Remove spec.oidc (or put the mark back), then Clean up again. "+next, "not_managed", "tenant still names the realm")
	}
	var droppedAt time.Time
	var dropNote string
	wasPending := rec.AuthIssuerPending != ""
	if len(issuers) > 0 {
		evidence := wasPending || rec.WasConnected || len(rec.KeysUnverified) > 0
		ok, drop, err := keycloakWaitGatewayDrop(c, rec, expected, issuers, evidence, probeBaseline)
		if err != nil || !ok {
			msg := drop.timeoutText(keycloakAuthTimeout, err)
			if n, rerr := readKeycloakAccessPolicies(c); rerr == nil && n == 0 {
				msg += " MaaS has not re-applied its gateway policy: it does so when it reconciles an access policy (MaaSAuthPolicy), and it has none now. Publishing or unpublishing a model through MaaS makes it do so."
			}
			return m.Fail("keycloak-tenant", msg+" "+next, "timeout", "authpolicy wait")
		}
		droppedAt, dropNote = kube.Clock().Now(), drop.evidence()
		if evidence && expected != "" && rec.DropVerified != expected {
			rec.DropVerified = expected
			if err := writeKeycloakRecord(c, rec); err != nil {
				return m.Fail("keycloak-tenant", err.Error(), keycloakCode(err), "record write failed")
			}
		}
		if rec.AuthIssuerPending != "" {
			rec.AuthIssuerPending = ""
			if err := writeKeycloakRecord(c, rec); err != nil {
				return m.Fail("keycloak-tenant", err.Error(), keycloakCode(err), "record write failed")
			}
		}
	}
	switch {
	case owner == "drifted":
		m.Step("keycloak-tenant", "skipped", "The tenant's spec.oidc names issuer "+ten.issuer()+", not this tool's: left as it is")
	case owner == "ours" || staleMark || wasPending:
		m.Step("keycloak-tenant", "success", "MaaS's tenant has no external OIDC sign-in again, and its gateway no longer accepts the realm"+dropNote+"; OpenShift sign-in and API keys are as before")
	default:
		m.Step("keycloak-tenant", "skipped", "The tenant's spec.oidc is not this tool's: nothing to remove")
	}

	// 3. The client secret's copy in the tenant namespace, unless the live
	// spec.oidc still names it.
	m.Step("keycloak-tenant-secret", "running", "Deleting the client secret's copy in the tenant namespace")
	switch {
	case rec.TenantSecretUID == "":
		m.Step("keycloak-tenant-secret", "skipped", "This tool recorded no copy")
	case keycloakTenantRefersTo(ten, tenFound, rec.TenantNamespace):
		kept = append(kept, "Secret "+rec.TenantNamespace+"/"+keycloakTenantSecret+", which the tenant's spec.oidc still names")
		m.Step("keycloak-tenant-secret", "skipped", "Kept: the tenant's spec.oidc still names it")
	default:
		desc := "Secret " + rec.TenantNamespace + "/" + keycloakTenantSecret
		out, err := keycloakDelete(c, rhoai.NamespacedPath("v1", "secrets", rec.TenantNamespace, keycloakTenantSecret), rec.TenantSecretUID)
		if err != nil {
			return m.Fail("keycloak-tenant-secret", "Cannot delete "+desc+": "+err.Error()+". "+next, keycloakCode(err), "tenant secret delete failed")
		}
		done := "Deleted " + desc
		switch out {
		case keycloakReplaced:
			kept = append(kept, desc+" (another object of that name now)")
			done = "Kept " + desc + ": another object of that name is there now"
		case keycloakAlreadyGone:
			done = desc + " was already gone"
		}
		// The namespace, the UID and the evidence go together.
		rec.TenantSecretUID, rec.TenantNamespace = "", ""
		if err := writeKeycloakRecord(c, rec); err != nil {
			return m.Fail("keycloak-tenant-secret", err.Error(), keycloakCode(err), "record write failed")
		}
		m.Step("keycloak-tenant-secret", "success", done)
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
	// deleted: what this step removed (its recorded object, not one of the
	// same name made since), for the summaries; alreadyGone: what it
	// recorded but found gone.
	var deleted, alreadyGone []string
	if api != "" {
		out, err := keycloakDelete(c, rhoai.NamespacedPath(keycloakGroup+"/"+api, "keycloakrealmimports", KeycloakNamespace, keycloakImportCR), rec.RealmImportUID)
		if err != nil {
			return m.Fail("keycloak-server", "Cannot delete KeycloakRealmImport "+keycloakImportCR+": "+err.Error()+". "+next, keycloakCode(err), "import delete failed")
		}
		switch {
		case out == keycloakReplaced:
			kept = append(kept, "KeycloakRealmImport "+KeycloakNamespace+"/"+keycloakImportCR+" (another object of that name now)")
		case rec.RealmImportUID == "":
		case out == keycloakAlreadyGone:
			alreadyGone = append(alreadyGone, "KeycloakRealmImport "+keycloakImportCR)
		default:
			deleted = append(deleted, "KeycloakRealmImport "+keycloakImportCR)
		}
		rec.RealmImportUID = ""
		if rec.KeycloakUID != "" {
			out, err := keycloakDelete(c, rhoai.NamespacedPath(keycloakGroup+"/"+api, "keycloaks", KeycloakNamespace, keycloakCRName), rec.KeycloakUID)
			if err != nil {
				return m.Fail("keycloak-server", "Cannot delete Keycloak "+keycloakCRName+": "+err.Error()+". "+next, keycloakCode(err), "keycloak delete failed")
			}
			if out != keycloakReplaced {
				uid := rec.KeycloakUID
				ok, err := keycloakWait(c, keycloakGoneTimeout, func(cc *kube.Client) (bool, error) {
					k, found, err := readKeycloakCR(cc, api)
					return err == nil && (!found || k.Metadata.UID != uid), err
				})
				if err != nil || !ok {
					return m.Fail("keycloak-server", fmt.Sprintf("Keycloak %s is still being deleted after %s%s; its database stays until it is gone. %s", keycloakCRName, keycloakGoneTimeout, errSuffixText(err), next), "timeout", "keycloak gone wait")
				}
				if out == keycloakDeleted {
					deleted = append(deleted, "Keycloak "+keycloakCRName)
				} else {
					alreadyGone = append(alreadyGone, "Keycloak "+keycloakCRName)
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
		name, note, path string
		uid              *string
	}{
		{"StatefulSet " + keycloakDBName, " (its volume goes with it)", rhoai.NamespacedPath("apps/v1", "statefulsets", KeycloakNamespace, keycloakDBName), &rec.DBUID},
		{"Service " + keycloakDBName, "", rhoai.NamespacedPath("v1", "services", KeycloakNamespace, keycloakDBName), &rec.DBServiceUID},
		{"Secret " + keycloakDBSecret, "", rhoai.NamespacedPath("v1", "secrets", KeycloakNamespace, keycloakDBSecret), &rec.DBSecretUID},
		{"Secret " + keycloakRealmSecret, "", rhoai.NamespacedPath("v1", "secrets", KeycloakNamespace, keycloakRealmSecret), &rec.RealmSecretUID},
	} {
		out, err := keycloakDelete(c, o.path, *o.uid)
		if err != nil {
			return m.Fail("keycloak-server", "Cannot delete "+o.name+": "+err.Error()+". "+next, keycloakCode(err), "delete failed")
		}
		switch {
		case out == keycloakReplaced:
			kept = append(kept, o.name+" in "+KeycloakNamespace+" (another object of that name now)")
		case *o.uid == "":
		case out == keycloakAlreadyGone:
			alreadyGone = append(alreadyGone, o.name)
		default:
			deleted = append(deleted, o.name+o.note)
		}
		*o.uid = ""
		if err := writeKeycloakRecord(c, rec); err != nil {
			return m.Fail("keycloak-server", err.Error(), keycloakCode(err), "record write failed")
		}
	}
	// The realm is gone; its issuer stays recorded while anything still
	// needs it (keys to verify, the tenant Secret kept).
	rec.RealmDone, rec.TrustWarning, rec.OrgID = false, "", ""
	if len(rec.KeysUnverified) == 0 && rec.TenantSecretUID == "" {
		rec.Issuer = ""
	}
	if err := writeKeycloakRecord(c, rec); err != nil {
		return m.Fail("keycloak-server", err.Error(), keycloakCode(err), "record write failed")
	}
	var removedParts []string
	if len(deleted) > 0 {
		removedParts = append(removedParts, "Deleted "+strings.Join(deleted, ", "))
	}
	if len(alreadyGone) > 0 {
		removedParts = append(removedParts, "Already gone: "+strings.Join(alreadyGone, ", "))
	}
	removed := "Nothing of Keycloak was left to delete"
	if len(removedParts) > 0 {
		removed = strings.Join(removedParts, ". ")
	}
	m.Step("keycloak-server", "success", removed)
	left := "Kept: namespace " + KeycloakNamespace + " with the RHBK operator (like this tool's other prerequisite operators), and the Keycloak CRDs with OLM's ClusterRoles, which OLM always leaves."
	if len(kept) > 0 {
		left += " Also left: " + strings.Join(kept, ". ") + "."
	}
	left += " To remove the operator by hand: oc delete namespace " + KeycloakNamespace + "."
	if len(rec.KeysUnverified) > 0 {
		// What the admin still has to do comes first, then what this run
		// revoked, then what stays.
		cmds, noCmds := keycloakKeyCommands(c, rec.KeysUnverified)
		users := strings.Join(rec.KeysUnverified, ", ")
		var msg string
		if noCmds != "" {
			// Without the commands the confirmation is not offered (the
			// MaaS tab enables only Run Clean up again): say the blocker.
			msg = "Not finished: the MaaS API keys of " + users + " may still work (keys outlive the realm), and the commands that list them cannot be given: " + noCmds + ". Run Clean up again once that is fixed: it gives the commands, and you then confirm that the keys are revoked."
		} else {
			msg = "One step left: confirm that the MaaS API keys of " + users + " are revoked, because keys outlive the realm."
			msg += " The MaaS gateway no longer accepts the realm: list their keys with the commands on the MaaS tab, under Test sign-in (they do not cross the MaaS gateway, and page through more than 100), revoke only keys you can attribute to the test user (made after the realm was connected), then choose \"I revoked them, finish clean-up\" there."
		}
		if caution := keycloakLegacyCaution(rec.KeysUnverified); caution != "" {
			msg += " " + caution
		}
		if !sweptAt.IsZero() {
			when := "before MaaS stopped accepting the realm"
			if !droppedAt.IsZero() {
				when = fmt.Sprintf("in the %s between these revocations and MaaS no longer accepting the realm", droppedAt.Sub(sweptAt).Round(time.Second))
			}
			msg += " So far: " + keyLines + ". A key made " + when + " cannot be ruled out."
		}
		if len(deleted) > 0 {
			msg += " Deleted: " + strings.Join(deleted, ", ") + "."
		}
		if len(alreadyGone) > 0 {
			msg += " Already gone: " + strings.Join(alreadyGone, ", ") + "."
		}
		msg += " " + left
		res, _ := m.Fail("keycloak-keys", msg, "keys_unverified", "keys not verified")
		if cmds != "" {
			res.Logs = append(res.Logs, cmds)
		}
		return res, nil
	}
	return m.Done("The test sign-in is cleaned up. " + left)
}

// keycloakConfirmRefusal says why the admin's confirmation that the test
// users' keys are revoked is not used ("" when it is): it counts only once
// an earlier Clean up saw the MaaS gateway stop accepting the realm with
// the same evidence its wait needs (DropVerified), since until then a test
// user can still make a key after the admin listed them, and the commands
// are given only after that. A failed read refuses it.
func keycloakConfirmRefusal(c *kube.Client, rec KeycloakRecord, tenantNames bool, expected string) string {
	switch {
	case tenantNames:
		return "the tenant still accepts the realm's tokens"
	case rec.AuthIssuerPending != "" || (expected != "" && rec.DropVerified != expected):
		return "the MaaS gateway was not yet seen to stop accepting the realm"
	case expected == "":
		return "no issuer of the realm is recorded, so this tool cannot check that MaaS dropped it"
	}
	auth, err := readKeycloakGatewayAuth(c, []string{expected})
	switch {
	case err != nil:
		return "the MaaS gateway's AuthPolicy cannot be read (" + kube.FactReadProblem(err) + ")"
	case auth.names:
		return "the MaaS gateway's AuthPolicy still names the realm"
	}
	return ""
}

// keycloakGatewayDrop is what the wait for the MaaS gateway to stop
// accepting the realm last saw.
type keycloakGatewayDrop struct {
	auth  keycloakGatewayAuth
	probe keycloakProbe
	// rejections: consecutive polls whose probe got 401.
	rejections int
}

// evidence says how the gateway was seen to stop accepting the realm,
// beyond its AuthPolicy no longer naming it.
func (d keycloakGatewayDrop) evidence() string {
	switch {
	case d.auth.enforced:
		return " (Kuadrant reports its AuthPolicy enforced without the realm)"
	case d.rejections >= 2:
		return " (it refused a test user's token twice in a row, and its AuthPolicy still does not name the realm)"
	}
	return ""
}

// timeoutText says what the wait saw last when it ended without the
// gateway dropping the realm.
func (d keycloakGatewayDrop) timeoutText(timeout time.Duration, err error) string {
	switch {
	case err != nil || d.auth.names:
		read := ""
		if err != nil {
			read = " (or cannot be read: " + kube.FactReadProblem(err) + ")"
		}
		return fmt.Sprintf("The MaaS gateway's AuthPolicy still names the realm after %s%s, so Keycloak is kept (MaaS would still trust it).", timeout, read)
	case d.probe.state == "accepted":
		return fmt.Sprintf("The MaaS gateway's AuthPolicy no longer names the realm, but after %s the gateway still accepts a test user's token (%s), so Keycloak is kept (MaaS still trusts it).", timeout, d.probe.why)
	}
	return fmt.Sprintf("The MaaS gateway's AuthPolicy no longer names the realm, but after %s Kuadrant does not report it enforced for its current generation, and the gateway did not refuse a test user's token twice in a row (%s), so Keycloak is kept (MaaS may still trust it). Check oc get authpolicy -n %s -o jsonpath='{.items[*].status.conditions}'.", timeout, kube.FirstNonEmpty(d.probe.why, "not tried"), inferenceGatewayNamespace)
}

// keycloakWaitGatewayDrop waits, bounded by keycloakAuthTimeout on the
// injected clock, until the MaaS gateway no longer accepts the realm: its
// AuthPolicy names none of issuers and, with evidence (the realm was ever
// connected, or this tool removed it), more than that spec: no test user's
// token is accepted (200 or 403 keep it waiting) and either Kuadrant
// reports the policy Enforced at its generation, or, without that status,
// the gateway refused a test user's token on two consecutive polls (a poll
// interval apart) and a read of the AuthPolicy right after still does not
// name the realm. Enforced at a generation means Kuadrant saw the
// AuthConfigs built from that policy Ready; Authorino's AuthConfig status
// has no generation of its own, so this is Kuadrant's word, not proof that
// every gateway replica applied it, and a single 401 (one route, one
// replica) is not taken as proof either. The token is asked for once per
// wait, from the live and admitted issuer only (keycloakLiveIssuer), and
// goes only to the read-only GET /maas-api/v1/api-keys/config: no key is
// ever made.
//
// baseline: the gateway accepted the probe user's token in this run's
// sweep. Without it the refusals may be the gateway's answer to that token
// from before the removal, so only Kuadrant's status can verify the drop.
func keycloakWaitGatewayDrop(c *kube.Client, rec KeycloakRecord, expected string, issuers []string, evidence, baseline bool) (bool, keycloakGatewayDrop, error) {
	var last keycloakGatewayDrop
	var host, token string
	tried := false
	ok, err := keycloakWait(c, keycloakAuthTimeout, func(cc *kube.Client) (bool, error) {
		auth, err := readKeycloakGatewayAuth(cc, issuers)
		if err != nil {
			return false, err
		}
		last.auth = auth
		if auth.names {
			last.rejections = 0
			return false, nil
		}
		if !evidence {
			return true, nil
		}
		if !tried {
			tried = true
			var why string
			host, token, why = keycloakProbeToken(cc, rec, expected)
			last.probe = keycloakProbe{"unknown", why}
		}
		if token != "" {
			last.probe = keycloakGatewayProbe(cc.Context(), host, token)
		}
		switch last.probe.state {
		case "accepted":
			last.rejections = 0
			return false, nil
		case "rejected":
			last.rejections++
		default:
			last.rejections = 0
		}
		if auth.enforced {
			return true, nil
		}
		if !baseline || last.rejections < 2 {
			return false, nil
		}
		again, err := readKeycloakGatewayAuth(cc, issuers)
		if err != nil {
			return false, err
		}
		last.auth = again
		if again.names {
			// The AuthPolicy names the realm again: the refusals before
			// count for nothing.
			last.rejections = 0
			return false, nil
		}
		return true, nil
	})
	return ok, last, err
}

// keycloakProbeToken gets a test user's token for the gateway probe, from
// the live and admitted issuer only; why says why there is none.
func keycloakProbeToken(c *kube.Client, rec KeycloakRecord, expected string) (host, token, why string) {
	if expected == "" {
		return "", "", "no issuer of this tool's realm is recorded"
	}
	r := rec
	r.Issuer = expected
	issuer, why, err := keycloakLiveIssuer(c, r, nil)
	switch {
	case err != nil:
		return "", "", "Keycloak's issuer cannot be checked (" + kube.FactReadProblem(err) + ")"
	case why != "":
		return "", "", why
	}
	host, err = keycloakGatewayHost(c)
	if err != nil || host == "" {
		return "", "", "the MaaS gateway has no host name" + errSuffixText(err)
	}
	u := keycloakUsers[0]
	name := u.Username
	if keycloakLegacyRealm(rec) {
		name = keycloakLegacyName(u)
	}
	clientSecret, password, err := keycloakSecrets(c, u)
	if err != nil {
		return "", "", "the realm's Secret is unreadable"
	}
	token, err = keycloakPasswordToken(c.Context(), issuer, clientSecret, name, password)
	if err != nil {
		return "", "", err.Error()
	}
	return host, token, ""
}
