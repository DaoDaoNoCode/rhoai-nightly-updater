package diagnostics

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/catalog"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dashdev"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dsc"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/registry"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/report"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

// moduleDeletionGrace is how long a module CR may be deleting before
// diagnostics reports it.
var moduleDeletionGrace = 5 * time.Minute

func CheckPlatformModules(c *kube.Client) CheckOutput {
	const name = "Platform modules"
	out := CheckOutput{Check: report.CheckResult{Name: name, Status: "pass"}}
	var details []string

	// Platform provisioning gates (rhods-operator rhoai-3.6
	// docs/upgrade-ordering.md "Admin ack gates", pkg/controller/provision).
	r, err := rhoai.ListServed(c, rhoai.PlatformGroup, rhoai.PlatformListFmt, nil, rhoai.PlatformFallbackVersions)
	body := r.Body
	switch {
	case kube.IsK8sNotFound(err), err == nil && r.Version == "":
		details = append(details, "no Platform API (operator older than 3.6 or not installed)")
	case kube.IsK8sError(err, http.StatusForbidden):
		details = append(details, "Platform not checked: this app cannot read platforms (RBAC)")
		out.Check.Status = "warn"
	case err != nil:
		details = append(details, fmt.Sprintf("could not read the Platform: %v", err))
		out.Check.Status = "warn"
	default:
		var list struct {
			Items []rhoai.DSCObject `json:"items"`
		}
		if json.Unmarshal(body, &list) == nil && len(list.Items) > 0 {
			pl := list.Items[0]
			for _, cond := range pl.Status.Conditions {
				if cond.Type != "ProvisioningProgress" || cond.Status != "False" {
					continue
				}
				switch cond.Reason {
				case "AdminAckRequired":
					out.Check.Status = "fail"
					evidence := []string{fmt.Sprintf("Platform %s: ProvisioningProgress=False (AdminAckRequired): %s", pl.Metadata.Name, kube.TruncateText(cond.Message, 400))}
					keys, values, keysErr := components.PendingUpgradeAckKeys(c)
					cmd := components.UpgradeAckCommand("<key>")
					fix := "Read what the gate is about, then acknowledge it in the OpenShift console or with the command below (replace <key>)."
					switch {
					case keysErr != nil:
						evidence = append(evidence, fmt.Sprintf("ConfigMap %s/odh-upgrade-acks: %v", rhoai.SubNS, keysErr))
					case len(keys) > 0:
						var cmds []string
						for _, k := range keys {
							evidence = append(evidence, fmt.Sprintf("Not acknowledged: %s=%q", k, values[k]))
							cmds = append(cmds, components.UpgradeAckCommand(k))
						}
						cmd = strings.Join(cmds, "\n")
						fix = fmt.Sprintf("Read what each gate is about (the operator's release notes name it), then acknowledge %s with the commands below.", kube.Verb(len(keys), "it", "them"))
					}
					out.Problems = append(out.Problems, report.Problem{
						ID:              "platform-admin-ack-required",
						Severity:        "critical",
						Title:           "The operator waits for an administrator to acknowledge an upgrade step",
						Description:     "Before provisioning a new version, the operator checks upgrade gates. An unacknowledged gate blocks all component provisioning until an administrator sets its key to \"true\" in ConfigMap odh-upgrade-acks. This is a deliberate manual step, not a bug.",
						Evidence:        evidence,
						AffectedObjects: []string{"ConfigMap " + rhoai.SubNS + "/odh-upgrade-acks"},
						Fix:             fix,
						TechnicalCmd:    cmd,
					})
				case "RunlevelTimeoutExceeded":
					if out.Check.Status == "pass" {
						out.Check.Status = "warn"
					}
					out.Problems = append(out.Problems, report.Problem{
						ID:          "platform-runlevel-timeout",
						Severity:    "warning",
						Title:       "Some modules were provisioned before the modules they wait for became ready",
						Description: "The operator provisions modules in run levels and waits up to 10 minutes for each level. It moved on because a module of an earlier level did not become ready; modules that depend on it may not work.",
						Evidence:    []string{fmt.Sprintf("Platform %s: ProvisioningProgress=False (RunlevelTimeoutExceeded): %s", pl.Metadata.Name, kube.TruncateText(cond.Message, 400))},
						Fix:         "Fix the module named in the message (see the DataScienceCluster and RHOAI pods results).",
					})
				}
			}
			// The phase is the Platform's own state, not this check's result:
			// label it, and point to where a non-Ready phase is explained.
			phase := kube.NonEmpty(pl.Status.Phase, "unknown")
			platform := fmt.Sprintf("Platform %s phase: %s", pl.Metadata.Name, phase)
			if phase != "Ready" {
				platform += " (the DataScienceCluster check shows why)"
			}
			details = append(details, platform)
		}
	}

	// What this check is about (modules stuck in deletion) comes first.
	var moduleDetails []string
	stuck, err := StuckModuleCRs(c, wallNow())
	if err != nil {
		moduleDetails = append(moduleDetails, fmt.Sprintf("Module CRs not checked: %v", err))
		if out.Check.Status == "pass" {
			out.Check.Status = "warn"
		}
	}
	operators := components.NewModuleOperatorFinder(c, nil)
	for _, m := range stuck {
		out.Check.Status = "fail"
		out.Problems = append(out.Problems, StuckModuleProblem(c, operators, m))
	}
	if len(stuck) == 0 && err == nil {
		moduleDetails = append(moduleDetails, "No module is stuck in deletion")
	}
	out.Check.Detail = strings.Join(append(moduleDetails, details...), "; ")
	return out
}

type StuckModule struct {
	Module     string
	Name       string
	Finalizers []string
	Since      time.Duration
	// CRD names the kind for the oc command (<plural>.<group>).
	CRD string
	// Blocked is the condition in which the CR says why its deletion does
	// not finish (ModuleCRItem.DeletionCondition), when it reports one;
	// BlockedActive when it is a block that holds now, not only a False
	// Ready condition.
	Blocked       kube.Condition
	HasBlocked    bool
	BlockedActive bool
}

func StuckModuleCRs(c *kube.Client, now time.Time) ([]StuckModule, error) {
	api, err := rhoai.DiscoverComponentAPI(c)
	if err != nil {
		return nil, err
	}
	type listResult struct {
		items []components.ModuleCRItem
		err   error
	}
	results := make([]listResult, len(api.Kinds))
	kube.ParallelFor(len(api.Kinds), 6, func(i int) {
		results[i].items, results[i].err = components.ListKindCRs(c, api.Kinds[i])
	})
	var out []StuckModule
	var errs []string
	for i, k := range api.Kinds {
		if results[i].err != nil {
			errs = append(errs, results[i].err.Error())
			continue
		}
		for _, it := range results[i].items {
			t, ok := components.ParseK8sTime(it.Metadata.DeletionTimestamp)
			if !ok || now.Sub(t) < moduleDeletionGrace {
				continue
			}
			blocked, active, hasBlocked := it.DeletionCondition()
			out = append(out, StuckModule{Module: k.Module(), Name: it.Metadata.Name, Finalizers: it.Metadata.Finalizers, Since: now.Sub(t), CRD: k.CRD(), Blocked: blocked, HasBlocked: hasBlocked, BlockedActive: active})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Module < out[j].Module })
	if len(errs) > 0 {
		return out, fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return out, nil
}

func StuckModuleProblem(c *kube.Client, operators *components.ModuleOperatorFinder, m StuckModule) report.Problem {
	evidence := []string{fmt.Sprintf("%s %s has been deleting for %s; finalizers: %s", m.Module, m.Name, components.FormatDuration(m.Since), kube.NonEmpty(strings.Join(m.Finalizers, ", "), "none"))}
	fix := "The finalizer is removed by the module's operator; make sure it is running and read its logs."
	// What the module CR itself says it waits for, in its own words.
	blockedFix := ""
	switch {
	case m.HasBlocked && !m.BlockedActive:
		// A False Ready condition may not be about the deletion: evidence
		// only, the operator's logs stay the guidance.
		evidence = append(evidence, "Its Ready condition: "+components.ConditionText(m.Blocked, 1000))
	case m.HasBlocked:
		evidence = append(evidence, "Its status says why: "+components.ConditionText(m.Blocked, 1000))
		blockedFix = fmt.Sprintf("The module's %s condition (%s) says what it waits for: remove what it names (for example the models or the instances it lists), and the deletion then completes.", m.Blocked.Type, kube.NonEmpty(m.Blocked.Reason, "no reason"))
	}
	op, why, err := operators.Find(m.Module, m.Name)
	switch {
	case err != nil:
		evidence = append(evidence, fmt.Sprintf("Operator: could not identify it: %v", err))
	case op == nil:
		evidence = append(evidence, "Operator: not identified: "+why)
	default:
		ok, why := dsc.DeploymentReady(c, op.Namespace, op.Name)
		if ok {
			evidence = append(evidence, fmt.Sprintf("Operator %s is running (%s)", op.Ref(), op.Via))
			fix = fmt.Sprintf("The operator %s is running; read its logs for why it does not finish the cleanup.", op.Name)
			if blockedFix != "" {
				fix = blockedFix
			}
		} else {
			evidence = append(evidence, fmt.Sprintf("Operator (%s): %s", op.Via, why))
			fix = fmt.Sprintf("Start %s again; it removes the finalizer.", op.Ref())
			if blockedFix != "" {
				fix += " " + blockedFix
			}
		}
	}
	if blockedFix != "" && op == nil {
		fix = blockedFix + " " + fix
	}
	switch m.Module {
	case "dashboard":
		which := "the dashboard's operator"
		if op != nil {
			which = op.Name
		}
		fix += " If Dashboard Dev overrides " + which + " (a dev build, or 0 replicas from an older version), use Revert on the Dashboard Dev page; the release operator then completes the deletion."
	case "mlflowoperator":
		fix = "The MLflowOperator finalizer waits until no MLflow CR exists. Delete MLflow on the Environment page, or delete the MLflow CR; the deletion then completes. " + fix
	case "aipipelines":
		fix = "Delete the pipeline servers (DSPAs) first; their finalizers need the pipelines operator. " + fix
	}
	return report.Problem{
		ID:              "module-stuck-deleting-" + m.Module,
		Severity:        "critical",
		Title:           fmt.Sprintf("Module %s is stuck in deletion", m.Module),
		Description:     "The operator is removing this module, but the module CR still has a finalizer. Until it is gone, the Platform cannot finish (and DSC deletion or component removal hangs). Do not remove the finalizer by hand: that skips the module's cleanup and leaves its resources behind.",
		Evidence:        evidence,
		AffectedObjects: []string{fmt.Sprintf("%s %s", m.Module, m.Name)},
		Fix:             fix,
		TechnicalCmd:    kube.ShellCommand("oc", "get", kube.NonEmpty(m.CRD, m.Module+"s."+rhoai.ComponentAPIGroup), m.Name, "-o", "yaml"),
	}
}

// dashDevTouched: Dashboard Dev left its annotations (components.DashboardDevAnnotation) on it.
func dashDevTouched(annotations map[string]string) bool {
	for k := range annotations {
		if strings.HasPrefix(k, components.DashboardDevAnnotation) {
			return true
		}
	}
	return false
}

// moduleNamePattern is a PlatformModule name as an oc command may carry it
// unquoted (an RFC 1123 label, as module names are).
var moduleNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// appliedModule is the PlatformModule that applied a Deployment on RHOAI 3.7
// and later: its deploy action stamps platform.opendatahub.io/instance.name
// with the PlatformModule's name (live, 3.7.0-ea.1: dashboard-operator
// instance.name=dashboard), and the stamp stays when the opt-out drops the
// owner reference. MODULE (a placeholder that pastes safely) when the stamp
// is missing or not a plain name.
func appliedModule(annotations map[string]string) string {
	if m := annotations["platform.opendatahub.io/instance.name"]; moduleNamePattern.MatchString(m) {
		return m
	}
	return "MODULE"
}

// platformModuleCommands are the commands that set the reconcile request on
// PlatformModule module and remove it afterwards, one per line.
func platformModuleCommands(module string) string {
	set, remove := components.PlatformModuleReconcileCommands(module, components.ReconcileRequestedNow)
	return set + "\n" + remove
}

// platformCommand sets the reconcile request on the Platform (before RHOAI
// 3.7); NAME is the Platform's name.
const platformCommand = "oc annotate platforms.config.opendatahub.io NAME rhoai-nightly-updater/reconcile-requested=" + components.ReconcileRequestedNow + " --overwrite"

// platformStamped reports whether the platform itself applied the
// Deployment, so its version stamp is the platform's: the Platform (its
// instance "default") or, on RHOAI 3.7 and later, the PlatformModule that is
// its controller and whose name the stamp's instance carries.
func platformStamped(d components.RolloutDeployment) bool {
	instance := d.Metadata.Annotations["platform.opendatahub.io/instance.name"]
	if instance == "default" {
		return true
	}
	o := components.ControllerOf(d.Metadata.OwnerReferences)
	return o.Controller != nil && *o.Controller && components.IsPlatformModuleRef(o.APIVersion, o.Kind) && o.Name == instance
}

func CheckManagedConfig(c *kube.Client) CheckOutput {
	const name = "Operator-managed config"
	out := CheckOutput{Check: report.CheckResult{Name: name, Status: "pass"}}
	installed := dscRelease(c)
	release := installed.Version
	var details []string
	count := 0
	// Who an admin asks to take a detached Deployment back: from RHOAI 3.7
	// its PlatformModule, before that the Platform (API discovery).
	pmCluster, pmErr := rhoai.PlatformModulesServed(c)
	if pmErr != nil {
		details = append(details, fmt.Sprintf("could not tell whether RHOAI deploys its module operators through PlatformModules (%v), so the fixes below name both the Platform and the PlatformModule", pmErr))
		out.Check.Status = "warn"
	}
	namespaces, nsErr := components.RolloutNamespaces(c)
	if nsErr != nil && !errors.Is(nsErr, rhoai.ErrNoDSCInitialization) {
		details = append(details, fmt.Sprintf("could not tell the applications namespace, so its Deployments were not checked: %v", nsErr))
		out.Check.Status = "warn"
	}
	for _, ns := range namespaces {
		body, _, err := c.Do(http.MethodGet, rhoai.NamespacedPath("apps/v1", "deployments", ns, ""), "", nil, url.Values{})
		if kube.IsK8sNotFound(err) {
			continue
		}
		if err != nil {
			details = append(details, fmt.Sprintf("could not list deployments in %s: %v", ns, err))
			out.Check.Status = "warn"
			continue
		}
		var list struct {
			Items []components.RolloutDeployment `json:"items"`
		}
		if err := json.Unmarshal(body, &list); err != nil {
			continue
		}
		for _, d := range list.Items {
			count++
			target := ns + "/" + d.Metadata.Name
			ann := d.Metadata.Annotations
			// Dashboard Dev's own opt-out is shown, with Revert, on its page.
			liveSession := dashdev.LiveSession(d.Metadata.UID, ann)
			if liveSession {
				details = append(details, fmt.Sprintf("Deployment %s is opted out by a Dashboard Dev session (Dashboard Dev page)", target))
			}
			if ann["opendatahub.io/managed"] == "false" && !liveSession {
				out.Check.Status = "fail"
				evidence := []string{fmt.Sprintf("Deployment %s has opendatahub.io/managed=false", target)}
				if v := ann["platform.opendatahub.io/version"]; v != "" {
					evidence = append(evidence, fmt.Sprintf("It was last applied for version %s; the platform is at %s", v, kube.NonEmpty(release, "unknown")))
				}
				p := report.Problem{
					ID:       "deployment-unmanaged-" + d.Metadata.Name,
					Severity: "warning",
					Title:    fmt.Sprintf("%s is excluded from operator management", d.Metadata.Name),
					Description: "With opendatahub.io/managed=false the operator skips this object and removes its owner reference, so it is frozen at the version it had " +
						"and is not upgraded or cleaned up with its module (odh-platform-utilities deploy action).",
					Evidence:        evidence,
					AffectedObjects: []string{"Deployment " + target},
					Fix:             "If nobody needs the manual change any more, remove the annotation; the operator then re-applies the current version on its next reconcile. The tool does not do this automatically.",
					TechnicalCmd:    fmt.Sprintf("oc annotate deployment %s -n %s opendatahub.io/managed-", d.Metadata.Name, ns),
				}
				switch {
				case len(d.Metadata.OwnerReferences) > 0 || ann["platform.opendatahub.io/version"] == "":
				case pmErr != nil:
					module := appliedModule(ann)
					p.Fix = fmt.Sprintf("If nobody needs the manual change any more, remove the annotation, then ask whoever applied the Deployment to take it back: before RHOAI 3.7 annotate the Platform once, on RHOAI 3.7 and later PlatformModule %s (the tool could not tell which applies here). Remove that annotation once the Deployment is owned again. The tool does not do this automatically.", module)
					p.TechnicalCmd = fmt.Sprintf("oc annotate deployment %s -n %s opendatahub.io/managed-\n# Before RHOAI 3.7 (then remove the annotation again):\n%s\n# RHOAI 3.7 and later:\n%s", d.Metadata.Name, ns, platformCommand, platformModuleCommands(module))
				case pmCluster:
					// Its PlatformModule applied it and dropped its owner. It
					// reconciles on a change of its own annotations, and also
					// on other events (the module's CR among them), so it may
					// take the Deployment back by itself, at a time nobody
					// can tell.
					module := appliedModule(ann)
					p.Fix = fmt.Sprintf("If nobody needs the manual change any more, remove the annotation, then annotate PlatformModule %s once so it takes the Deployment back now (it may also do so by itself when it reconciles for another reason, such as a change of the module's CR), and remove that annotation once the Deployment is owned again. The tool does not do this automatically.", module)
					p.TechnicalCmd = fmt.Sprintf("oc annotate deployment %s -n %s opendatahub.io/managed- && %s", d.Metadata.Name, ns, platformModuleCommands(module))
				default:
					// The Platform applied it and dropped its owner: it no
					// longer watches it, so removing the annotation alone
					// waits for its next resync (10 hours).
					p.Fix = "If nobody needs the manual change any more, remove the annotation, then annotate the Platform once so it reconciles now (it no longer watches this Deployment, and its resync interval is 10 hours), and remove that annotation once the Deployment is owned again. The tool does not do this automatically."
					p.TechnicalCmd = fmt.Sprintf("oc annotate deployment %s -n %s opendatahub.io/managed- && oc annotate platforms.config.opendatahub.io <name> rhoai-nightly-updater/reconcile-requested=$(date -u +%%Y-%%m-%%dT%%H:%%M:%%SZ) --overwrite", d.Metadata.Name, ns)
				}
				out.Problems = append(out.Problems, p)
			} else if len(d.Metadata.OwnerReferences) == 0 && dashDevTouched(ann) && !liveSession {
				// Dashboard Dev's opt-out made the Platform (from RHOAI 3.7
				// its PlatformModule) drop its owner; without one it no
				// longer watches the Deployment, so removing the opt-out
				// alone changes nothing until it reconciles (a session lost,
				// or the opt-out removed by hand).
				out.Check.Status = "fail"
				if pmCluster || pmErr != nil {
					module := appliedModule(ann)
					out.Problems = append(out.Problems, report.Problem{
						ID:              "deployment-detached-" + d.Metadata.Name,
						Severity:        "warning",
						Title:           fmt.Sprintf("%s is detached from its PlatformModule", d.Metadata.Name),
						Description:     "Dashboard Dev opted this Deployment out of management before (opendatahub.io/managed=false), and its PlatformModule dropped its owner reference. Without a Dashboard Dev session or the opt-out, nothing returns it at a time you can tell: the PlatformModule takes it back only when it reconciles, after a change of the PlatformModule itself or of the module's CR, for example.",
						Evidence:        []string{fmt.Sprintf("Deployment %s has no owner reference and Dashboard Dev annotations, but no Dashboard Dev session", target)},
						AffectedObjects: []string{"Deployment " + target},
						Fix:             fmt.Sprintf("Ask PlatformModule %s to reconcile once by changing an annotation on it, then remove that annotation once it owns the Deployment again (RUNBOOK.md, Dashboard Dev, manual revert). For the dashboard module's operator, Revert to default on the Dashboard Dev page does this (it asks PlatformModule dashboard to reconcile once and removes the annotation afterwards).", module),
						TechnicalCmd:    platformModuleCommands(module),
					})
					if pmErr != nil {
						// Unknown topology: name both owners, claim neither.
						p := &out.Problems[len(out.Problems)-1]
						p.Title = fmt.Sprintf("%s is detached from its Platform or PlatformModule", d.Metadata.Name)
						p.Description = "Dashboard Dev opted this Deployment out of management before (opendatahub.io/managed=false), and whoever applied it (the Platform before RHOAI 3.7, its PlatformModule from 3.7) dropped its owner reference. Without a Dashboard Dev session or the opt-out, nothing returns it at a time you can tell."
						p.Fix = fmt.Sprintf("Ask the Platform (before RHOAI 3.7) or PlatformModule %s (RHOAI 3.7 and later; the tool could not tell which applies here) to reconcile once by changing an annotation on it, then remove that annotation once it owns the Deployment again (RUNBOOK.md, Dashboard Dev, manual revert). For the dashboard module's operator, Revert to default on the Dashboard Dev page does this once API discovery answers.", module)
						p.TechnicalCmd = "# Before RHOAI 3.7 (then remove the annotation again):\n" + platformCommand + "\n# RHOAI 3.7 and later:\n" + platformModuleCommands(module)
					}
				} else {
					out.Problems = append(out.Problems, report.Problem{
						ID:              "deployment-detached-" + d.Metadata.Name,
						Severity:        "warning",
						Title:           fmt.Sprintf("%s is detached from the Platform", d.Metadata.Name),
						Description:     "Dashboard Dev opted this Deployment out of Platform management before (opendatahub.io/managed=false), and the Platform dropped its owner reference. Without a Dashboard Dev session or the opt-out, nothing returns it: the Platform does not watch it, so it stays as it is until the Platform reconciles for another reason (its resync interval is 10 hours).",
						Evidence:        []string{fmt.Sprintf("Deployment %s has no owner reference and Dashboard Dev annotations, but no Dashboard Dev session", target)},
						AffectedObjects: []string{"Deployment " + target},
						Fix:             "Ask the Platform to reconcile once by changing an annotation on it, then remove that annotation (RUNBOOK.md, Dashboard Dev, manual revert). For the dashboard module's operator, Revert to default on the Dashboard Dev page does this. The tool does not do it automatically here.",
						TechnicalCmd:    "oc annotate platforms.config.opendatahub.io <name> rhoai-nightly-updater/reconcile-requested=<time> --overwrite",
					})
				}
			} else if v := ann["platform.opendatahub.io/version"]; v != "" && release != "" && v != release && platformStamped(d) &&
				installed.Name != "" && ann["platform.opendatahub.io/type"] == installed.Name {
				// Only Deployments the Platform (from RHOAI 3.7 a
				// PlatformModule) applies carry the platform's version and
				// type: the operator stamps the release it runs
				// (status.release name and version). Module operators stamp
				// their own: the MCP lifecycle module's framework defaults
				// stamp type OpenDataHub and version 0.0.1 on its manager
				// (owner MCPLifecycleOperator "default") on an OpenShift AI
				// Self-Managed 3.6.0 cluster. A type other than the installed
				// release's name is not the platform's version to compare.
				out.Problems = append(out.Problems, report.Problem{
					ID:              "deployment-version-drift-" + d.Metadata.Name,
					Severity:        "info",
					Title:           fmt.Sprintf("%s was last applied for version %s", d.Metadata.Name, v),
					Description:     fmt.Sprintf("The platform reports version %s. Right after an update this is normal until the operator reconciles; if it stays, the operator is not updating this Deployment.", release),
					Evidence:        []string{fmt.Sprintf("Deployment %s: platform.opendatahub.io/version=%s, DataScienceCluster release %s", target, v, release)},
					AffectedObjects: []string{"Deployment " + target},
					Fix:             "Check the RHOAI operator logs and the DataScienceCluster result.",
				})
			}
			if raw := ann[components.AssistRolloutAnnotation]; raw != "" {
				p := report.Problem{
					ID:              "rollout-strategy-patched-" + d.Metadata.Name,
					Severity:        "info",
					Title:           fmt.Sprintf("%s still has the rollout strategy set by assist-rollout", d.Metadata.Name),
					Description:     "assist-rollout set maxUnavailable=1 to unblock a rollout and saved the original value. Nothing resets it automatically.",
					Evidence:        []string{fmt.Sprintf("Deployment %s: maxUnavailable=%s, saved: %s", target, kube.NonEmpty(d.CurrentMaxUnavailable(), "unset"), raw)},
					AffectedObjects: []string{"Deployment " + target},
				}
				if d.RolloutComplete() {
					p.Fix = "The rollout has finished; restore the original value."
					p.AutoFixable = true
					p.AutoFixAction = "restore-rollout-strategy:" + target
					p.ConfirmMessage = fmt.Sprintf("This patches Deployment %s: restores spec.strategy.rollingUpdate.maxUnavailable to the saved value (if it is still 1) and removes the annotation %s. No pods restart.", target, components.AssistRolloutAnnotation)
				} else {
					p.Fix = "Wait until the rollout has finished, then re-scan to restore the original value."
				}
				out.Problems = append(out.Problems, p)
			}
		}
	}
	if out.Check.Status == "pass" {
		details = append([]string{fmt.Sprintf("%s under operator management", kube.CountNoun(count, "deployment", "deployments"))}, details...)
	} else if len(out.Problems) > 0 {
		details = append([]string{kube.CountNoun(len(out.Problems), "finding", "findings")}, details...)
	}
	out.Check.Detail = strings.Join(details, "; ")
	return out
}

// platformRelease is the release a DataScienceCluster reports in
// status.release: its name (for example "OpenShift AI Self-Managed") and
// version.
type platformRelease struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// dscRelease reads the DataScienceCluster's status.release; empty fields
// when there is no DataScienceCluster or it cannot be read.
func dscRelease(c *kube.Client) platformRelease {
	path, err := rhoai.DataScienceClusterPath(c)
	if err != nil {
		return platformRelease{}
	}
	body, _, err := c.Get(path)
	if err != nil {
		return platformRelease{}
	}
	var dsc struct {
		Status struct {
			Release platformRelease `json:"release"`
		} `json:"status"`
	}
	_ = json.Unmarshal(body, &dsc)
	return dsc.Status.Release
}

// ChannelHeadBehind reports when the Subscription's channel head is older
// than the installed CSV. OLM never downgrades (it follows replaces, skips
// and skipRange forward), so such a channel can only fail to resolve.
func ChannelHeadBehind(c *kube.Client, sub SubscriptionState) *report.Problem {
	if !sub.Exists || sub.Source == "" || sub.Channel == "" || sub.InstalledCSV == "" {
		return nil
	}
	installed, ok := registry.ParseCSVVersion(sub.InstalledCSV)
	if !ok {
		return nil
	}
	channels, err := catalog.Channels(c, sub.Source)
	if err != nil {
		return nil
	}
	for _, ch := range channels {
		m, _ := ch.(map[string]any)
		if name, _ := m["name"].(string); name != sub.Channel {
			continue
		}
		head, _ := m["currentCSV"].(string)
		parsed, ok := registry.ParseCSVVersion(head)
		if !ok || registry.CompareTags(parsed, installed) >= 0 {
			return nil
		}
		return &report.Problem{
			ID:          "subscription-channel-behind",
			Severity:    "warning",
			Title:       fmt.Sprintf("Channel %s offers %s, older than the installed %s", sub.Channel, head, sub.InstalledCSV),
			Description: "OLM never downgrades an operator. With this channel the Subscription cannot move to the catalog's version, and an install from it would be a downgrade.",
			Evidence:    []string{fmt.Sprintf("Subscription source %s, channel %s, head %s, installed %s", sub.Source, sub.Channel, head, sub.InstalledCSV)},
			Fix:         "Update to a nightly of the installed version or newer.",
		}
	}
	return nil
}
