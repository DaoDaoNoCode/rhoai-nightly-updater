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

// The "Webhook Services" check: admission webhooks of any operator that call
// a Service which no longer exists (seen during the RHCL 1.5 upgrade, where
// webhooks left pointing at deleted Services rejected API calls).
//
// It reads every ValidatingWebhookConfiguration and
// MutatingWebhookConfiguration, and for each webhook that calls a Service
// (clientConfig.service) reads that Service. A webhook called through
// clientConfig.url is not checked: the tool cannot prove a URL down. RHOAI's
// own configurations are left to "Stale webhooks", which also judges their
// owner and offers their deletion. For a configuration labelled olm.owner it
// reads that CSV, which tells a leftover (CSV gone) from an operator that
// should bring its Service back (CSV present): OLM applies the Service of a
// CSV's webhooks while it installs the CSV
// (operator-lifecycle-manager pkg/controller/install/certresources.go,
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
}

// olmOwnerState is what the CSV named by a configuration's olm.owner label
// says about it.
type olmOwnerState struct {
	csv     string // namespace/name, "" when the configuration has no olm.owner
	present bool
	phase   string
	err     error
}

func (o olmOwnerState) describe() string {
	switch {
	case o.csv == "":
		return ""
	case o.err != nil:
		return fmt.Sprintf("its operator's CSV %s could not be read: %v", o.csv, o.err)
	case o.present:
		return fmt.Sprintf("its operator's CSV %s still exists (phase %s)", o.csv, kube.NonEmpty(o.phase, "not set"))
	}
	return fmt.Sprintf("its operator's CSV %s no longer exists, so it is a leftover", o.csv)
}

// webhookServiceExists reads one Service; found is false on NotFound.
func webhookServiceExists(c *kube.Client, ref string) (bool, error) {
	ns, name, _ := strings.Cut(ref, "/")
	_, found, err := c.GetOptional(rhoai.NamespacedPath("v1", "services", ns, name))
	return found, err
}

// readOLMOwner reads the CSV a configuration's olm.owner labels name. A
// CSV being deleted counts as gone: it is never installed again.
func readOLMOwner(c *kube.Client, labels map[string]string) olmOwnerState {
	name, ns := labels["olm.owner"], labels["olm.owner.namespace"]
	if name == "" || ns == "" {
		return olmOwnerState{}
	}
	st := olmOwnerState{csv: ns + "/" + name}
	body, found, err := c.GetOptional(rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "clusterserviceversions", ns, name))
	if err != nil || !found {
		st.err = err
		return st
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
		st.err = fmt.Errorf("parse: %w", err)
		return st
	}
	st.present, st.phase = csv.Metadata.DeletionTimestamp == nil, csv.Status.Phase
	return st
}

// configKindName is the oc resource name of a configuration's kind.
func configKindName(cfg components.AdmissionConfig) string {
	return strings.ToLower(cfg.Kind)
}

func CheckWebhookServices(c *kube.Client) CheckOutput {
	out := CheckOutput{Check: report.CheckResult{Name: WebhookServicesCheckName, Status: "pass"}}
	configs, errs := components.ListAllAdmissionConfigs(c)

	var checked, rhoaiConfigs, urlHooks int
	var refs []string
	var candidates []components.AdmissionConfig
	for _, cfg := range configs {
		if cfg.IsRHOAI() {
			rhoaiConfigs++
			continue
		}
		checked++
		candidates = append(candidates, cfg)
		for _, wh := range cfg.Webhooks {
			svc := wh.ClientConfig.Service
			if svc == nil || svc.Name == "" || svc.Namespace == "" {
				urlHooks++
				continue
			}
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
	for i, ref := range refs {
		switch {
		case lookupErrs[i] != nil:
			errs = append(errs, fmt.Sprintf("Service %s: %v", ref, lookupErrs[i]))
		case !found[i]:
			gone[ref] = true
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
			hooks = append(hooks, goneServiceHook{Config: cfg, Webhook: wh.Name, Service: svc.Namespace + "/" + svc.Name, Blocking: blocking})
		}
	}

	// The CSVs of the affected configurations, each read once.
	owners := map[string]olmOwnerState{}
	for _, h := range hooks {
		if _, ok := owners[h.Config.Ref()]; !ok {
			owners[h.Config.Ref()] = readOLMOwner(c, h.Config.Metadata.Labels)
		}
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
		evidence, affected, cmd := goneServiceEvidence(blocking, owners)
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
		evidence, affected, cmd := goneServiceEvidence(ignored, owners)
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

	var details []string
	switch {
	case len(blocking) > 0:
		out.Check.Status = "fail"
		details = append(details, fmt.Sprintf("%s with failurePolicy Fail %s a Service that does not exist", kube.CountNoun(len(blocking), "webhook", "webhooks"), kube.Verb(len(blocking), "calls", "call")))
	case checked == 0 && len(errs) == 0:
		details = append(details, "No webhook configuration outside RHOAI")
	case len(errs) > 0:
		details = append(details, fmt.Sprintf("No missing Service found for the webhooks with failurePolicy Fail in %s outside RHOAI that could be read", kube.CountNoun(checked, "webhook configuration", "webhook configurations")))
	default:
		details = append(details, fmt.Sprintf("Every webhook with failurePolicy Fail in %s outside RHOAI calls a Service that exists", kube.CountNoun(checked, "webhook configuration", "webhook configurations")))
	}
	if len(ignored) > 0 {
		details = append(details, fmt.Sprintf("%s with failurePolicy Ignore %s a Service that does not exist (skipped by the API server)", kube.CountNoun(len(ignored), "webhook", "webhooks"), kube.Verb(len(ignored), "calls", "call")))
	}
	if urlHooks > 0 {
		details = append(details, fmt.Sprintf("%s called by URL not checked", kube.CountNoun(urlHooks, "webhook", "webhooks")))
	}
	if rhoaiConfigs > 0 {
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

const goneServiceFix = "For each configuration, find what made it. For an operator installed by OLM (label olm.owner), Observed says whether its CSV still exists. " +
	"If the operator is still installed, get it serving again: check its CSV status and its pods (OLM applies the Service of a CSV's webhooks when it installs the CSV). " +
	"If the operator or component was uninstalled and left the configuration behind, delete the configuration yourself once you have checked that nothing still needs it: " +
	"oc delete validatingwebhookconfiguration <name> (or mutatingwebhookconfiguration <name>)."

const goneServiceLearnMore = "With failurePolicy Fail, a webhook the API server cannot call rejects the request; with Ignore, the request goes on without it " +
	"(admissionregistration.k8s.io/v1, failurePolicy). OLM deletes the webhooks of a CSV when the CSV is deleted, and recreates them, with their Service, while the CSV exists."

// goneServiceEvidence renders one line per webhook, the configurations
// affected, and the commands that inspect each configuration and Service.
func goneServiceEvidence(hooks []goneServiceHook, owners map[string]olmOwnerState) (evidence, affected []string, cmd string) {
	var cmds []string
	for _, h := range hooks {
		line := fmt.Sprintf("%s, webhook %s: Service %s not found", h.Config.Ref(), h.Webhook, h.Service)
		if o := owners[h.Config.Ref()].describe(); o != "" {
			line += "; " + o
		}
		evidence = append(evidence, line)
		if !slices.Contains(affected, h.Config.Ref()) {
			affected = append(affected, h.Config.Ref())
			cmds = append(cmds, fmt.Sprintf("oc get %s %s -o yaml", configKindName(h.Config), h.Config.Metadata.Name))
		}
		ns, name, _ := strings.Cut(h.Service, "/")
		if c := fmt.Sprintf("oc get service %s -n %s", name, ns); !slices.Contains(cmds, c) {
			cmds = append(cmds, c)
		}
	}
	return evidence, affected, strings.Join(cmds, "\n")
}
