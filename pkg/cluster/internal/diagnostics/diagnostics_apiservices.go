package diagnostics

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/report"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

// The "Aggregated APIs" check: APIServices (apiregistration.k8s.io/v1)
// whose backing Service the API server reports unavailable. It is a check
// of its own, not part of "Webhook Services": an APIService is not an
// admission webhook, a down one does not reject requests but leaves API
// discovery incomplete, and the check judges availability from what the
// API server already decided. It reads a Service (the get on Services the
// app already has) only to decide whether to suggest removing an
// APIService (removalCandidate).
//
// It lists the APIServices once and reads their Available condition, which
// kube-aggregator's availability controller sets for every APIService
// with spec.service, in
// staging/src/k8s.io/kube-aggregator/pkg/controllers/status/remote/remote_available_controller.go.
// Lines are given for kubernetes release-1.35 d0adbc4d (OpenShift 4.22's
// Kubernetes; openshift/kubernetes release-4.22 has the same reasons and
// statuses), then release-1.33 b6c43fca:
//   - 1.35 :169 (1.33 :162) an APIService without spec.service is served by
//     the API server itself and left to the local controller: not checked
//     here;
//   - False: ServiceNotFound 1.35 :214 (1.33 :207), ServicePortError :242
//     (:235), EndpointsNotFound :259 (:245; from 1.34 "no EndpointSlices"),
//     MissingEndpoints :287 (:273, no address with the port),
//     FailedDiscoveryCheck :365 (:351, the discovery call through the
//     Service failed);
//   - Unknown: ServiceAccessError :221 (:214) and EndpointsAccessError :252
//     (:252), the aggregator could not read the Service or its endpoints.
//
// A reason it does not know is still reported, with fixed text. The raw
// reason and message are never shown: the message can carry addresses
// (FailedDiscoveryCheck quotes the URL it called).
//
// Why it matters: while a group's discovery fails, the namespace
// controller cannot finish deleting any namespace (kubernetes release-1.33
// pkg/controller/namespace/deletion/namespaced_resources_deleter.go:512-517,
// deleteAllContent keeps the discovery error, so the namespace stays
// Terminating with NamespaceDeletionDiscoveryFailure), and oc api-resources
// and other discovery clients report errors for that group.
//
// Owners: OLM labels the APIServices of a CSV with olm.owner
// (operator-lifecycle-manager 3c70ed26 pkg/controller/install/apiservice.go:72,
// ownerutil.AddOwnerLabels); that CSV is read as for "Webhook Services".
// Otherwise the app.kubernetes.io labels, the Helm release annotations
// and the owner references are shown when present. Removing a stale
// APIService is suggested only when its Service is gone and the CSV that
// made it is absent, never for one OpenShift manages. It only reads; it
// never deletes or changes anything.

const APIServicesCheckName = "Aggregated APIs"

// apiServiceObject is the part of an APIService the check decodes. The
// caBundle, insecureSkipTLSVerify, priorities and the condition's message
// are not decoded.
type apiServiceObject struct {
	Metadata kube.ObjectMeta `json:"metadata"`
	Spec     struct {
		Group   string `json:"group"`
		Version string `json:"version"`
		Service *struct {
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
		} `json:"service"`
	} `json:"spec"`
	Status struct {
		Conditions []struct {
			Type               string `json:"type"`
			Status             string `json:"status"`
			Reason             string `json:"reason"`
			LastTransitionTime string `json:"lastTransitionTime"`
		} `json:"conditions"`
	} `json:"status"`
}

// unavailableAPI is one APIService whose Available condition is not True.
type unavailableAPI struct {
	name, group, version string
	service              string // namespace/name
	serviceNS, svcName   string
	status               string // False, Unknown, or "" when the condition is absent
	reason               string
	since                string
	labels               map[string]string
	annotations          map[string]string
	owners               []string
	uid                  string
}

// apiServiceReasonText words the aggregator's reasons for Available=False.
// A reason not listed gets the generic text.
var apiServiceReasonText = map[string]string{
	"ServiceNotFound":      "its Service %s no longer exists",
	"ServicePortError":     "its Service %s does not listen on the port the APIService names",
	"EndpointsNotFound":    "its Service %s has no ready endpoints (no pod serves it)",
	"MissingEndpoints":     "its Service %s has no ready endpoints (no pod serves it)",
	"FailedDiscoveryCheck": "the API server cannot reach it through its Service %s",
}

// Copyable commands: the API server checks an APIService's spec.service
// for presence only (kube-aggregator pkg/apis/apiregistration/validation),
// so whoever may write an APIService chooses those strings. A name goes
// into a command only when it is a valid Kubernetes name (DNS-1123, which
// has no character a shell treats specially); otherwise the command is
// left out and the text says the reference is malformed.

func validObjectName(s string) bool {
	return len(s) <= 253 && components.DNS1123Subdomain.MatchString(s)
}

func validNamespace(s string) bool {
	return len(s) <= 63 && components.DNS1123Label.MatchString(s)
}

// nameOK: the APIService's own name can go into a command.
func (a unavailableAPI) nameOK() bool { return validObjectName(a.name) }

// serviceOK: its Service reference can go into a command (a Service name
// is a DNS-1035 label, so at most 63 characters).
func (a unavailableAPI) serviceOK() bool {
	return validNamespace(a.serviceNS) && validNamespace(a.svcName)
}

// shown is s for text: as it is when valid, quoted when not.
func shown(s string, valid bool) string {
	if valid {
		return s
	}
	return strconv.Quote(s)
}

func (a unavailableAPI) shownName() string    { return shown(a.name, a.nameOK()) }
func (a unavailableAPI) shownService() string { return shown(a.service, a.serviceOK()) }
func (a unavailableAPI) shownNS() string      { return shown(a.serviceNS, validNamespace(a.serviceNS)) }

// csvRefOK: the olm.owner labels name a CSV that can be read and named in
// a command.
func csvRefOK(r csvRef) bool { return validNamespace(r.ns) && validObjectName(r.name) }

func (a unavailableAPI) what() string {
	if a.status == "False" {
		if t, ok := apiServiceReasonText[a.reason]; ok {
			return fmt.Sprintf(t, a.shownService())
		}
		return "the API server reports it unavailable through its Service " + a.shownService()
	}
	if a.status == "Unknown" {
		return "the API server could not tell whether it is available through its Service " + a.shownService()
	}
	return "the API server has not reported whether it is available through its Service " + a.shownService()
}

// sinceText is when the condition last changed status, and how long ago.
func (a unavailableAPI) sinceText(now time.Time) string {
	t, err := time.Parse(time.RFC3339, a.since)
	if err != nil {
		return ""
	}
	return fmt.Sprintf(", since %s (%s ago)", t.UTC().Format(time.RFC3339), components.FormatDuration(now.Sub(t)))
}

// platformManaged: OpenShift serves the group (*.openshift.io), or the
// Service lives in a platform namespace (openshift-*, kube-*), except
// openshift-operators, where OLM installs operators for all namespaces.
// Their removal is never suggested.
func (a unavailableAPI) platformManaged() bool {
	if strings.HasSuffix(a.group, ".openshift.io") || a.group == "openshift.io" {
		return true
	}
	for _, ns := range []string{a.serviceNS, a.labels["olm.owner.namespace"]} {
		if ns != "openshift-operators" && (strings.HasPrefix(ns, "openshift-") || strings.HasPrefix(ns, "kube-")) {
			return true
		}
	}
	return false
}

// ownerHints are the labels, annotations and owner references that say
// who made an APIService without olm.owner.
func (a unavailableAPI) ownerHints() []string {
	var out []string
	for _, k := range []string{"app.kubernetes.io/managed-by", "app.kubernetes.io/part-of", "app.kubernetes.io/name"} {
		if v := a.labels[k]; v != "" {
			out = append(out, fmt.Sprintf("label %s=%s", k, v))
		}
	}
	if rel := a.annotations["meta.helm.sh/release-name"]; rel != "" {
		out = append(out, "Helm release "+kube.NonEmpty(a.annotations["meta.helm.sh/release-namespace"], "?")+"/"+rel)
	}
	for _, o := range a.owners {
		out = append(out, "owned by "+o)
	}
	return out
}

// apiServicesListFailure is the check's detail when the list fails: the
// check cannot evaluate, which is not a pass. No API error text is shown.
func apiServicesListFailure(err error) string {
	var ke *kube.K8sError
	switch {
	case kube.IsK8sError(err, 403):
		return "Cannot evaluate: the updater's ServiceAccount may not list APIServices. Its ClusterRole lacks that rule, which the deployment template has since 5.0.0: " +
			"redeploy the updater from the current template (make upgrade, or on a GitOps install the chart's new release), then run Diagnostics again"
	case errors.As(err, &ke):
		return fmt.Sprintf("Cannot evaluate: listing the APIServices failed (HTTP %d)", ke.Status)
	case kube.IsDecodeError(err):
		return "Cannot evaluate: the API server's list of APIServices could not be read"
	}
	return "Cannot evaluate: the API server did not answer the list of APIServices"
}

func CheckAPIServices(c *kube.Client) CheckOutput {
	out := CheckOutput{Check: report.CheckResult{Name: APIServicesCheckName, Status: "pass"}}
	var items []apiServiceObject
	if err := c.ListInto(rhoai.ClusterPath("apiregistration.k8s.io/v1", "apiservices", ""), &items); err != nil {
		out.Check.Status, out.Check.Detail = "warn", apiServicesListFailure(err)
		return out
	}
	if len(items) == 0 {
		// Every API server registers its built-in groups as APIServices:
		// an empty answer is not "nothing is down".
		out.Check.Status, out.Check.Detail = "warn", "Cannot evaluate: the API server listed no APIService, not even its built-in ones"
		return out
	}

	var local, remote int
	var down, unknown []unavailableAPI
	for _, it := range items {
		svc := it.Spec.Service
		if svc == nil || svc.Name == "" || svc.Namespace == "" {
			local++
			continue
		}
		remote++
		a := unavailableAPI{
			name: it.Metadata.Name, group: it.Spec.Group, version: it.Spec.Version,
			service: svc.Namespace + "/" + svc.Name, serviceNS: svc.Namespace, svcName: svc.Name,
			labels: it.Metadata.Labels, annotations: it.Metadata.Annotations, uid: it.Metadata.UID,
		}
		for _, o := range it.Metadata.OwnerReferences {
			a.owners = append(a.owners, o.Kind+" "+o.Name)
		}
		for _, cond := range it.Status.Conditions {
			if cond.Type == "Available" {
				a.status, a.reason, a.since = cond.Status, cond.Reason, cond.LastTransitionTime
			}
		}
		switch a.status {
		case "True":
		case "False":
			down = append(down, a)
		default:
			unknown = append(unknown, a)
		}
	}
	byName := func(s []unavailableAPI) {
		sort.Slice(s, func(i, j int) bool { return s[i].name < s[j].name })
	}
	byName(down)
	byName(unknown)

	// The CSVs named by the down APIServices' olm.owner, each read once;
	// not for those OpenShift manages, whose removal is never suggested.
	var csvRefs []csvRef
	for _, a := range down {
		if r, ok := olmOwnerRef(a.labels); ok && csvRefOK(r) && !a.platformManaged() && !slices.Contains(csvRefs, r) {
			csvRefs = append(csvRefs, r)
		}
	}
	states := make([]csvState, len(csvRefs))
	kube.ParallelFor(len(csvRefs), 8, func(i int) { states[i] = readWebhookCSV(c, csvRefs[i]) })
	csvs := make(map[csvRef]csvState, len(csvRefs))
	for i, r := range csvRefs {
		csvs[r] = states[i]
	}

	// Removal is suggested only on evidence read now (removalCandidate):
	// the Service is read again, as the condition may be older than a
	// Service made again since.
	var fresh []string
	for _, a := range down {
		if (a.removalCandidate(csvs) || a.goneUnowned()) && !slices.Contains(fresh, a.service) {
			fresh = append(fresh, a.service)
		}
	}
	exists := make([]bool, len(fresh))
	freshErrs := make([]error, len(fresh))
	kube.ParallelFor(len(fresh), 8, func(i int) { exists[i], freshErrs[i] = webhookServiceExists(c, fresh[i]) })
	services := make(map[string]serviceNow, len(fresh))
	for i, ref := range fresh {
		services[ref] = serviceNow{exists: exists[i], err: freshErrs[i]}
	}

	now := wallNow()
	if len(down) > 0 {
		evidence, affected, cmd := apiServiceEvidence(down, csvs, services, now)
		out.Problems = append(out.Problems, report.Problem{
			ID:       "apiservice-unavailable",
			Severity: "warning",
			Title:    fmt.Sprintf("%s unavailable%s", kube.CountNoun(len(down), "APIService is", "APIServices are"), apiServiceNames(down)),
			Description: "The API server forwards requests for these API groups to a Service, and reports that it cannot reach them. " +
				"While they are unavailable, API discovery is incomplete: oc api-resources and other clients report errors for these groups, " +
				"and a namespace being deleted stays Terminating until every group can be discovered again. " +
				"If one became unavailable only minutes ago (see since), its operator may be restarting or upgrading: run Diagnostics again in a few minutes.",
			Evidence:        evidence,
			AffectedObjects: affected,
			Fix:             apiServiceFix,
			LearnMore:       apiServiceLearnMore,
			TechnicalCmd:    cmd,
		})
	}
	if len(unknown) > 0 {
		evidence, affected, cmd := apiServiceEvidence(unknown, nil, nil, now)
		out.Problems = append(out.Problems, report.Problem{
			ID:              "apiservice-availability-unknown",
			Severity:        "info",
			Title:           fmt.Sprintf("The API server has not decided whether %s available", kube.CountNoun(len(unknown), "APIService is", "APIServices are")),
			Description:     "These APIServices are served by a Service, and the API server has not confirmed that it can reach it (Available is Unknown or not set yet). This is not a failure by itself; it is listed so that a lasting state can be looked at.",
			Evidence:        evidence,
			AffectedObjects: affected,
			LearnMore:       apiServiceLearnMore,
			TechnicalCmd:    cmd,
		})
	}

	var details []string
	switch {
	case len(down) > 0:
		out.Check.Status = "fail"
		details = append(details, fmt.Sprintf("%d of %s served by a Service %s unavailable", len(down), kube.CountNoun(remote, "APIService", "APIServices"), kube.Verb(len(down), "is", "are")))
	case remote == 0:
		details = append(details, "No APIService is served by a Service")
	case len(unknown) == 0:
		details = append(details, fmt.Sprintf("Checked %s served by a Service: %s", kube.CountNoun(remote, "APIService", "APIServices"), kube.Verb(remote, "it is available", "all are available")))
	default:
		details = append(details, fmt.Sprintf("Checked %s served by a Service: none is reported unavailable", kube.CountNoun(remote, "APIService", "APIServices")))
	}
	if len(unknown) > 0 {
		details = append(details, fmt.Sprintf("%d %s not confirmed available yet", len(unknown), kube.Verb(len(unknown), "is", "are")))
	}
	details = append(details, fmt.Sprintf("%s served by the API server itself %s not checked", kube.CountNoun(local, "APIService", "APIServices"), kube.Verb(local, "is", "are")))
	out.Check.Detail = strings.Join(details, "; ")
	return out
}

// apiServiceNames names the APIServices for a title when there are few.
func apiServiceNames(as []unavailableAPI) string {
	if len(as) > 3 {
		return ""
	}
	var names []string
	for _, a := range as {
		names = append(names, a.shownName())
	}
	return ": " + strings.Join(names, ", ")
}

const apiServiceFix = "For each APIService, Observed says what the API server reports, since when, who made it and what to do. " +
	"Most often the operator that serves the API is not running: check its pods and, for an operator installed by OLM, its CSV. " +
	"Delete an APIService yourself only when Observed says it is likely left over (its Service is still gone when read again, the CSV that made it is absent and nothing else owns it), after checking that no newer CSV of that operator exists: " +
	"oc delete apiservice <name>. Never delete an APIService that OpenShift manages; Observed says so for those. This check deletes nothing."

const apiServiceLearnMore = "An APIService registers an API group and version with the API server. When it names a Service, the API server forwards that group's requests there " +
	"and checks the Service, its endpoints and a discovery call; its Available condition and reason say what failed. " +
	"Removing an APIService removes its API group from the cluster, so do it only when the operator that served it is gone."

// serviceNow is a Service read again right now.
type serviceNow struct {
	exists bool
	err    error
}

// removalCandidate: what the condition and the CSV say allows a removal,
// so the Service is read again before suggesting it. The aggregator says
// the Service is gone, the APIService was made by a CSV that is absent, no
// owner reference names another owner, OpenShift does not manage it, and
// every name is valid.
func (a unavailableAPI) removalCandidate(csvs map[csvRef]csvState) bool {
	ref, owned := olmOwnerRef(a.labels)
	return csvs != nil && a.reason == "ServiceNotFound" && owned && csvRefOK(ref) && csvs[ref].presence == csvAbsent &&
		len(a.owners) == 0 && !a.platformManaged() && a.nameOK() && a.serviceOK()
}

// goneUnowned: the aggregator says the Service is gone and no olm.owner
// names who made the APIService, outside what OpenShift manages. Its
// Service is read again before the text says it is gone.
func (a unavailableAPI) goneUnowned() bool {
	_, owned := olmOwnerRef(a.labels)
	return a.reason == "ServiceNotFound" && !owned && !a.platformManaged() && a.serviceOK()
}

// apiServiceRemedy is what to do about an unavailable APIService.
// Deleting it is suggested only when the Service is NotFound now too
// (removalCandidate and services); otherwise the text investigates.
func (a unavailableAPI) apiServiceRemedy(csvs map[csvRef]csvState, services map[string]serviceNow) string {
	ref, owned := olmOwnerRef(a.labels)
	pods := "; the backing service is down: check its pods in " + a.shownNS()
	if a.reason == "ServiceNotFound" && !owned {
		// Only a Service read again as gone counts as gone: the condition
		// can be older than a Service made again since.
		now, read := services[a.service]
		switch {
		case !read || now.err != nil:
			return "; its Service could not be read just now, so this check cannot tell whether it is still gone: run Diagnostics again, and check its pods in " + a.shownNS()
		case now.exists:
			return "; its Service exists again, so the API server has not checked it since and it may be recovering: run Diagnostics again in a minute"
		}
		// The Service does not exist, so its pods say nothing; without
		// olm.owner no CSV can be checked either.
		if len(a.ownerHints()) > 0 {
			return "; that may still manage it, so check it before removing anything"
		}
		find := "; find out which operator or install created it before removing anything"
		if a.nameOK() {
			find += " (" + apiServiceRecheckCmd(a.name) + " shows its uid, Service reference, owner references and olm.owner labels)"
		}
		return find
	}
	if a.reason != "ServiceNotFound" || !owned || csvs[ref].presence != csvAbsent {
		return pods
	}
	switch {
	case len(a.owners) > 0:
		return "; owned by " + strings.Join(a.owners, ", ") + ": that owner may still manage it, so check it before removing anything"
	case !a.removalCandidate(csvs):
		return "; its references are not valid Kubernetes names, so no removal is suggested: inspect it by hand"
	}
	now := services[a.service]
	switch {
	case now.err != nil:
		return "; its Service could not be read just now, so no removal is suggested: check its pods in " + a.shownNS()
	case now.exists:
		return "; its Service exists again, so the API server has not checked it since: run Diagnostics again in a minute (no removal is suggested)"
	}
	return "; its Service is still gone and nothing else owns it, so it is likely left over: if oc get csv -n " + ref.ns +
		" shows no newer CSV of that operator, check right before deleting that its uid (" + shown(a.uid, uidPattern.MatchString(a.uid)) +
		"), Service reference, owner references and olm.owner labels are still the ones Observed shows (" +
		apiServiceRecheckCmd(a.name) + "), then delete it yourself with oc delete apiservice " + a.name
}

// apiServiceRecheckCmd shows an APIService's spec.service and owner
// references (name already validated by the caller).
func apiServiceRecheckCmd(name string) string {
	return "oc get apiservice " + name + ` -o jsonpath='{.metadata.uid}{"\n"}{.spec.service}{"\n"}{.metadata.ownerReferences}{"\n"}` +
		`{.metadata.labels.olm\.owner}{"\n"}{.metadata.labels.olm\.owner\.namespace}{"\n"}'`
}

// uidPattern is a Kubernetes UID (a UUID).
var uidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// apiServiceEvidence renders one line per APIService (what the API server
// reports, since when, its owner and what to do), the objects affected and
// the commands that inspect them. csvs is nil for the Unknown list, which
// gets no remedy. Only valid names go into commands.
func apiServiceEvidence(as []unavailableAPI, csvs map[csvRef]csvState, services map[string]serviceNow, now time.Time) (evidence, affected []string, cmd string) {
	var cmds []string
	add := func(c string) {
		if !slices.Contains(cmds, c) {
			cmds = append(cmds, c)
		}
	}
	for _, a := range as {
		line := fmt.Sprintf("APIService %s: %s%s", a.shownName(), a.what(), a.sinceText(now))
		ref, owned := olmOwnerRef(a.labels)
		platform := a.platformManaged()
		switch {
		case platform:
			line += "; OpenShift manages it: do not delete it, check its cluster operator and the pods of " + a.shownNS()
		case owned:
			line += "; made by the CSV " + shown(ref.String(), csvRefOK(ref)) + " (olm.owner)" + apiServiceCSVText(csvs, ref)
		default:
			if hints := a.ownerHints(); len(hints) > 0 {
				line += "; " + strings.Join(hints, ", ")
			} else {
				line += "; no label or owner reference says who made it"
			}
		}
		if csvs != nil && !platform {
			line += a.apiServiceRemedy(csvs, services)
		}
		if !a.nameOK() {
			line += "; its name is not a valid Kubernetes name, so no command is shown for it"
		}
		if !a.serviceOK() {
			line += "; its Service reference is malformed (not a valid Kubernetes name), so no command is shown for it"
		}
		evidence = append(evidence, line)
		affected = append(affected, "APIService "+a.shownName())
		if a.nameOK() {
			add(fmt.Sprintf("oc get apiservice %s -o yaml", a.name))
		}
		if a.serviceOK() {
			add(fmt.Sprintf("oc get service %s -n %s", a.svcName, a.serviceNS))
			add("oc get pods -n " + a.serviceNS)
		}
		if owned && validNamespace(ref.ns) {
			add("oc get csv -n " + ref.ns)
		}
		if platform {
			add("oc get clusteroperators")
		}
	}
	return evidence, affected, strings.Join(cmds, "\n")
}

// apiServiceCSVText says what the API server answered for the CSV named in
// olm.owner; "" when it was not read (the Unknown list). A read that
// failed is said without its error text.
func apiServiceCSVText(csvs map[csvRef]csvState, ref csvRef) string {
	st, ok := csvs[ref]
	if !ok {
		return ""
	}
	switch st.presence {
	case csvPresent:
		return fmt.Sprintf(", which is present (phase %s)", kube.NonEmpty(st.phase, "not set"))
	case csvTerminating:
		return ", which is being deleted"
	case csvAbsent:
		return ", which no longer exists"
	}
	return ", which could not be read"
}
