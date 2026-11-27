package diagnostics

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/report"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

// The "Webhook Services" check: admission webhooks that call a Service
// which no longer exists (seen during the RHCL 1.5 upgrade, where webhooks
// left pointing at deleted Services rejected API calls).
//
// It reads every ValidatingWebhookConfiguration and
// MutatingWebhookConfiguration, and for each webhook that calls a Service
// (clientConfig.service) reads that Service. A webhook called through
// clientConfig.url is not checked: the tool cannot prove a URL down.
// RHOAI's own configurations are left to "Stale webhooks", which also
// judges their owner and offers their deletion, except while an RHOAI
// install is in flight: that check evaluates nothing then, so this one
// checks them too and says so. For a configuration labelled olm.owner it
// reads that CSV and reports it as present, terminating or absent. It does
// not conclude more: an absent CSV may have been replaced by a newer CSV of
// the same operator. OLM applies the Service of a CSV's webhooks while it
// installs the CSV (operator-lifecycle-manager
// pkg/controller/install/certresources.go,
// installCertRequirementsForDeployment).
//
// It only reads; it never deletes or changes anything. A webhook whose
// failurePolicy is Ignore is reported as info: the API server skips it when
// it cannot be called (admissionregistration.k8s.io/v1 failurePolicy), so
// it only loses its effect.

const WebhookServicesCheckName = "Webhook Services"

// goneServiceHook is one webhook whose Service is NotFound.
type goneServiceHook struct {
	Config   components.AdmissionConfig
	Webhook  string
	Service  string // namespace/name
	Blocking bool   // failurePolicy Fail (the default)
	RHOAI    bool   // checked here only because an RHOAI install is in flight
}

// csvRef is the CSV a configuration's olm.owner labels name.
type csvRef struct{ ns, name string }

func (r csvRef) String() string { return r.ns + "/" + r.name }

func olmOwnerRef(labels map[string]string) (csvRef, bool) {
	r := csvRef{ns: labels["olm.owner.namespace"], name: labels["olm.owner"]}
	return r, r.ns != "" && r.name != ""
}

type csvPresence int

const (
	csvUnread csvPresence = iota
	csvPresent
	csvTerminating
	csvAbsent
)

// csvState is what the API server says about one CSV.
type csvState struct {
	presence csvPresence
	phase    string
	err      error
}

func (s csvState) describe(ref csvRef) string {
	switch s.presence {
	case csvPresent:
		return fmt.Sprintf("the CSV named in olm.owner, %s, is present (phase %s)", ref, kube.NonEmpty(s.phase, "not set"))
	case csvTerminating:
		return fmt.Sprintf("the CSV named in olm.owner, %s, is terminating (deletionTimestamp set)", ref)
	case csvAbsent:
		return fmt.Sprintf("the CSV named in olm.owner, %s, is absent; if no newer CSV of that operator exists in %s, the configuration is a leftover", ref, ref.ns)
	}
	return fmt.Sprintf("the CSV named in olm.owner, %s, could not be read: %v", ref, s.err)
}

// webhookServiceExists reads one Service; found is false on NotFound.
func webhookServiceExists(c *kube.Client, ref string) (bool, error) {
	ns, name, _ := strings.Cut(ref, "/")
	_, found, err := c.GetOptional(rhoai.NamespacedPath("v1", "services", ns, name))
	return found, err
}

// readWebhookCSV reads one CSV.
func readWebhookCSV(c *kube.Client, ref csvRef) csvState {
	body, found, err := c.GetOptional(rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "clusterserviceversions", ref.ns, ref.name))
	switch {
	case err != nil:
		return csvState{err: err}
	case !found:
		return csvState{presence: csvAbsent}
	}
	var csv struct {
		Metadata struct {
			DeletionTimestamp *string `json:"deletionTimestamp"`
		} `json:"metadata"`
		Status struct {
			Phase string `json:"phase"`
		} `json:"status"`
	}
	if err := json.Unmarshal(body, &csv); err != nil {
		return csvState{err: fmt.Errorf("parse: %w", err)}
	}
	if csv.Metadata.DeletionTimestamp != nil {
		return csvState{presence: csvTerminating, phase: csv.Status.Phase}
	}
	return csvState{presence: csvPresent, phase: csv.Status.Phase}
}

func CheckWebhookServices(c *kube.Client) CheckOutput {
	out := CheckOutput{Check: report.CheckResult{Name: WebhookServicesCheckName, Status: "pass"}}
	configs, errs := components.ListAllAdmissionConfigs(c)

	// Stale webhooks evaluates RHOAI's configurations unless an install is
	// in flight; then they are checked here. If the probe fails, Stale
	// webhooks still evaluates them (it only deletes nothing).
	installing, _ := components.RHOAIInstallInFlight(c)

	var checked, rhoaiSkipped, rhoaiChecked, urlHooks, svcHooks int
	var refs []string
	var candidates []components.AdmissionConfig
	for _, cfg := range configs {
		if cfg.IsRHOAI() {
			if installing == "" {
				rhoaiSkipped++
				continue
			}
			rhoaiChecked++
		}
		checked++
		candidates = append(candidates, cfg)
		for _, wh := range cfg.Webhooks {
			svc := wh.ClientConfig.Service
			if svc == nil || svc.Name == "" || svc.Namespace == "" {
				urlHooks++
				continue
			}
			svcHooks++
			if ref := svc.Namespace + "/" + svc.Name; !slices.Contains(refs, ref) {
				refs = append(refs, ref)
			}
		}
	}
	sort.Strings(refs)

	found := make([]bool, len(refs))
	lookupErrs := make([]error, len(refs))
	kube.ParallelFor(len(refs), 8, func(i int) { found[i], lookupErrs[i] = webhookServiceExists(c, refs[i]) })
	gone := map[string]bool{}
	readRefs := 0
	for i, ref := range refs {
		switch {
		case lookupErrs[i] != nil:
			errs = append(errs, fmt.Sprintf("Service %s: %v", ref, lookupErrs[i]))
		case !found[i]:
			readRefs++
			gone[ref] = true
		default:
			readRefs++
		}
	}

	var hooks []goneServiceHook
	for _, cfg := range candidates {
		for _, wh := range cfg.Webhooks {
			svc := wh.ClientConfig.Service
			if svc == nil || !gone[svc.Namespace+"/"+svc.Name] {
				continue
			}
			// admissionregistration/v1 defaults failurePolicy to Fail.
			blocking := wh.FailurePolicy == nil || *wh.FailurePolicy == "Fail"
			hooks = append(hooks, goneServiceHook{Config: cfg, Webhook: wh.Name, Service: svc.Namespace + "/" + svc.Name, Blocking: blocking, RHOAI: cfg.IsRHOAI()})
		}
	}

	// The CSVs of the affected configurations, each read once, as
	// concurrently as the Services.
	var csvRefs []csvRef
	for _, h := range hooks {
		if r, ok := olmOwnerRef(h.Config.Metadata.Labels); ok && !slices.Contains(csvRefs, r) {
			csvRefs = append(csvRefs, r)
		}
	}
	states := make([]csvState, len(csvRefs))
	kube.ParallelFor(len(csvRefs), 8, func(i int) { states[i] = readWebhookCSV(c, csvRefs[i]) })
	csvs := make(map[csvRef]csvState, len(csvRefs))
	for i, r := range csvRefs {
		csvs[r] = states[i]
	}

	var blocking, ignored []goneServiceHook
	for _, h := range hooks {
		if h.Blocking {
			blocking = append(blocking, h)
		} else {
			ignored = append(ignored, h)
		}
	}
	if len(blocking) > 0 {
		evidence, affected, cmd := goneServiceEvidence(blocking, csvs, installing)
		out.Problems = append(out.Problems, report.Problem{
			ID:       "webhook-service-gone",
			Severity: "critical",
			Title:    fmt.Sprintf("%s %s a Service that does not exist", kube.CountNoun(len(blocking), "admission webhook", "admission webhooks"), kube.Verb(len(blocking), "calls", "call")),
			Description: "The API server calls these webhooks for every request they match. Their Service does not exist, and their failurePolicy is Fail (the default), " +
				"so every request they match is rejected until the Service is back or the webhook configuration is removed. " +
				"If the operator that owns one is being installed or upgraded right now, run Diagnostics again when it is done.",
			Evidence:        evidence,
			AffectedObjects: affected,
			Fix:             goneServiceFix,
			LearnMore:       goneServiceLearnMore,
			TechnicalCmd:    cmd,
		})
	}
	if len(ignored) > 0 {
		evidence, affected, cmd := goneServiceEvidence(ignored, csvs, installing)
		out.Problems = append(out.Problems, report.Problem{
			ID:       "webhook-service-gone-ignored",
			Severity: "info",
			Title:    fmt.Sprintf("%s with failurePolicy Ignore %s a Service that does not exist", kube.CountNoun(len(ignored), "admission webhook", "admission webhooks"), kube.Verb(len(ignored), "calls", "call")),
			Description: "The API server skips a webhook with failurePolicy Ignore when it cannot call it, so these block no request, " +
				"but they have no effect (they do not validate or default what they match) until the Service is back.",
			Evidence:        evidence,
			AffectedObjects: affected,
			Fix:             goneServiceFix,
			LearnMore:       goneServiceLearnMore,
			TechnicalCmd:    cmd,
		})
	}

	scope := "outside RHOAI"
	if installing != "" {
		scope = "(RHOAI's included)"
	}
	var details []string
	switch {
	case len(blocking) > 0:
		out.Check.Status = "fail"
		details = append(details, fmt.Sprintf("%s with failurePolicy Fail %s a Service that does not exist", kube.CountNoun(len(blocking), "webhook", "webhooks"), kube.Verb(len(blocking), "calls", "call")))
	case checked == 0 && len(errs) == 0:
		details = append(details, "No webhook configuration "+scope)
	case len(refs) == 0 && len(errs) == 0:
		details = append(details, fmt.Sprintf("No Service to check: no webhook in %s %s calls a Service", kube.CountNoun(checked, "webhook configuration", "webhook configurations"), scope))
	case readRefs == 0:
		details = append(details, "No Service could be read")
	default:
		line := fmt.Sprintf("Checked %s called by %s in %s %s", kube.CountNoun(readRefs, "Service", "Services"),
			kube.CountNoun(svcHooks, "webhook", "webhooks"), kube.CountNoun(checked, "webhook configuration", "webhook configurations"), scope)
		if len(ignored) > 0 {
			line += ": none called by a webhook with failurePolicy Fail is missing"
		} else {
			line += ": " + kube.Verb(readRefs, "it exists", "all exist")
		}
		details = append(details, line)
	}
	if len(ignored) > 0 {
		details = append(details, fmt.Sprintf("%s with failurePolicy Ignore %s a Service that does not exist (skipped by the API server)", kube.CountNoun(len(ignored), "webhook", "webhooks"), kube.Verb(len(ignored), "calls", "call")))
	}
	if urlHooks > 0 {
		details = append(details, fmt.Sprintf("%s %s a URL, which cannot be checked", kube.CountNoun(urlHooks, "webhook", "webhooks"), kube.Verb(urlHooks, "calls", "call")))
	}
	switch {
	case installing != "":
		details = append(details, fmt.Sprintf("RHOAI's %s checked here because Stale webhooks skips them while an RHOAI install is in progress (%s)",
			kube.CountNoun(rhoaiChecked, "webhook configuration is", "webhook configurations are"), installing))
	case rhoaiSkipped > 0:
		details = append(details, "RHOAI's own webhooks are checked by Stale webhooks")
	}
	if len(errs) > 0 {
		details = append(details, "could not verify: "+strings.Join(errs, "; "))
		if out.Check.Status == "pass" {
			out.Check.Status = "warn"
		}
	}
	out.Check.Detail = strings.Join(details, "; ")
	return out
}

const goneServiceFix = "For each configuration, find what made it. For an operator installed by OLM (label olm.owner), Observed says whether the CSV named there is present, terminating or absent. " +
	"While that CSV is present, get the operator serving again: check its CSV status and its pods (OLM applies the Service of a CSV's webhooks when it installs the CSV). " +
	"An absent or terminating CSV may have been replaced by a newer CSV of the same operator: list the CSVs of its namespace (oc get csv -n <namespace>). " +
	"Only when no CSV or other component of that operator still owns the configuration is it a leftover: then delete it yourself once you have checked that nothing still needs it, " +
	"with oc delete validatingwebhookconfiguration <name> (or mutatingwebhookconfiguration <name>)."

const goneServiceLearnMore = "With failurePolicy Fail, a webhook the API server cannot call rejects the request; with Ignore, the request goes on without it " +
	"(admissionregistration.k8s.io/v1, failurePolicy). OLM deletes the webhooks of a CSV when the CSV is deleted, and recreates them, with their Service, while the CSV exists."

// goneServiceEvidence renders one line per webhook, the configurations
// affected, and the commands that inspect each configuration, Service and
// the CSVs of each olm.owner namespace.
func goneServiceEvidence(hooks []goneServiceHook, csvs map[csvRef]csvState, installing string) (evidence, affected []string, cmd string) {
	var cmds []string
	add := func(c string) {
		if !slices.Contains(cmds, c) {
			cmds = append(cmds, c)
		}
	}
	for _, h := range hooks {
		line := fmt.Sprintf("%s, webhook %s: Service %s not found", h.Config.Ref(), h.Webhook, h.Service)
		ref, owned := olmOwnerRef(h.Config.Metadata.Labels)
		if owned {
			line += "; " + csvs[ref].describe(ref)
		}
		if h.RHOAI {
			line += "; an RHOAI install is in progress (" + installing + "), which may bring the Service back"
		}
		evidence = append(evidence, line)
		if !slices.Contains(affected, h.Config.Ref()) {
			affected = append(affected, h.Config.Ref())
			add(fmt.Sprintf("oc get %s %s -o yaml", strings.ToLower(h.Config.Kind), h.Config.Metadata.Name))
		}
		ns, name, _ := strings.Cut(h.Service, "/")
		add(fmt.Sprintf("oc get service %s -n %s", name, ns))
		if owned {
			add("oc get csv -n " + ref.ns)
		}
	}
	return evidence, affected, strings.Join(cmds, "\n")
}
