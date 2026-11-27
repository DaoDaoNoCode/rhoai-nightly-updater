package rhoai

import (
	_ "embed"
	"fmt"
	"strings"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Where the nodes get their quay.io/rhoai credentials depends on the control
// plane. A hosted control plane (ROSA HCP, HyperShift) merges
// kube-system/additional-pull-secret into the nodes' pull secret. A
// self-managed cluster does not: its nodes pull with the cluster pull
// secret, openshift-config/pull-secret, only. The updater still writes
// additional-pull-secret everywhere: its own Quay lookups read it
// (getQuayAuth). Its ServiceAccount has no access to
// openshift-config/pull-secret, which holds every registry credential of
// the cluster; on a self-managed cluster the signed-in cluster-admin adds
// the entry with one click (node_setup.go, with their own token), or runs
// NodePullSecretCommand.
const (
	// ControlPlaneHosted: Infrastructure status.controlPlaneTopology
	// External, a hosted control plane.
	ControlPlaneHosted = "hosted"
	// ControlPlaneManaged: the control plane runs on the cluster (any
	// topology but External) and Red Hat runs the cluster: ROSA Classic or
	// OpenShift Dedicated, known by Red Hat SRE's admission webhooks
	// (isRedHatManagedWebhook).
	ControlPlaneManaged = "managed"
	// ControlPlaneSelfManaged: any other topology (HighlyAvailable,
	// SingleReplica, ...) without those webhooks.
	ControlPlaneSelfManaged = "self-managed"
)

// ReadControlPlane reads Infrastructure "cluster" (config.openshift.io/v1)
// and, unless the control plane is hosted, the validating webhook
// configurations, and returns ControlPlaneHosted, ControlPlaneManaged or
// ControlPlaneSelfManaged. A failed read, or a missing
// status.controlPlaneTopology, is an error: the platform is then unknown,
// and callers must not assume the nodes have the updater's credentials.
//
// The topology is read first on purpose: ROSA HCP has *.managed.openshift.io
// webhooks too (managed-cluster-validating-webhooks @eb1c03ee
// build/resources.go:1022-1078 packages every HypershiftEnabled webhook for
// hosted clusters), so the webhooks alone would call a hosted cluster
// managed (TestNodeSetupHostedCheckComesFirst).
func ReadControlPlane(c *kube.Client) (string, error) {
	hosted, err := ReadTopologyHosted(c)
	if err != nil {
		return "", err
	}
	if hosted {
		return ControlPlaneHosted, nil
	}
	managed, err := ReadRedHatManaged(c)
	if err != nil {
		return "", err
	}
	if managed {
		return ControlPlaneManaged, nil
	}
	return ControlPlaneSelfManaged, nil
}

// ReadTopologyHosted reads Infrastructure "cluster": whether its
// status.controlPlaneTopology is External (a hosted control plane).
func ReadTopologyHosted(c *kube.Client) (bool, error) {
	var infra struct {
		Status struct {
			ControlPlaneTopology string `json:"controlPlaneTopology"`
		} `json:"status"`
	}
	if err := c.GetInto(ClusterPath("config.openshift.io/v1", "infrastructures", "cluster"), &infra); err != nil {
		if kube.IsDecodeError(err) {
			return false, fmt.Errorf("parse Infrastructure cluster: %w", err)
		}
		return false, fmt.Errorf("read Infrastructure cluster: %w", err)
	}
	if infra.Status.ControlPlaneTopology == "" {
		return false, fmt.Errorf("infrastructure cluster has no status.controlPlaneTopology")
	}
	return infra.Status.ControlPlaneTopology == "External", nil
}

// redHatManagedWebhookSuffix ends the name of every webhook of Red Hat
// SRE's managed-cluster-validating-webhooks
// (github.com/openshift/managed-cluster-validating-webhooks build/resources.go:
// configuration "sre-<hook>", webhook "<hook>.managed.openshift.io"). Hive
// syncs them to ROSA Classic and OpenShift Dedicated clusters
// (ClassicEnabled); a package brings the HypershiftEnabled ones to ROSA
// HCP, which readControlPlane tells apart by its topology first; a
// self-managed cluster has none. Among them,
// imagecontentpolicies-validation refuses mirrors of registry.redhat.io
// itself, quay.io and registry.access.redhat.com, but not of
// registry.redhat.io/rhoai.
const redHatManagedWebhookSuffix = ".managed.openshift.io"

// ReadRedHatManaged lists the ValidatingWebhookConfigurations (the
// ServiceAccount's existing list rule, also used by the stale-webhook
// check): whether one holds a Red Hat SRE webhook.
func ReadRedHatManaged(c *kube.Client) (bool, error) {
	var items []struct {
		Webhooks []struct {
			Name string `json:"name"`
		} `json:"webhooks"`
	}
	if err := c.ListInto(ClusterPath("admissionregistration.k8s.io/v1", "validatingwebhookconfigurations", ""), &items); err != nil {
		if kube.IsDecodeError(err) {
			return false, fmt.Errorf("parse validating webhook configurations: %w", err)
		}
		return false, fmt.Errorf("list validating webhook configurations: %w", err)
	}
	for _, item := range items {
		for _, wh := range item.Webhooks {
			if strings.HasSuffix(wh.Name, redHatManagedWebhookSuffix) {
				return true, nil
			}
		}
	}
	return false, nil
}

// The topology of a cluster does not change while the app runs; a read
// error is not cached, so the next status poll tries again.
var ControlPlaneCache = kube.NewLRU[string, string](8)

// CachedControlPlane is readControlPlane, cached per cluster; "" when it
// cannot be read (unknown). It is a cluster fact: read with the facts
// client (c.Facts(), the ServiceAccount's), so the cache all users share
// is filled only by the ServiceAccount. A client that acts with the
// signed-in user's token and has no facts client reads afresh and caches
// nothing (as ServedVersions).
func CachedControlPlane(c *kube.Client) string {
	if c.Facts().ActsAsUser() {
		cp, _ := ReadControlPlane(c.Facts())
		return cp
	}
	if cp, ok := ControlPlaneCache.Get(c.BaseURL()); ok {
		return cp
	}
	cp, err := ReadControlPlane(c.Facts())
	if err != nil {
		return ""
	}
	ControlPlaneCache.Add(c.BaseURL(), cp, time.Hour)
	return cp
}

// node_pull_secret.sh adds the quay.io/rhoai entry to
// openshift-config/pull-secret. It is shown on the setup card, for a
// cluster-admin to run in bash or zsh. Why each part:
//   - printf, then `read -rs`: the token is typed at a prompt that does not
//     echo it, so it is not on the page, in the shell history or on the
//     screen. The prompt is printed by printf because zsh's read has no -p
//     (there it means a coprocess, and the read fails).
//   - `[ -n "$QUAY_AUTH" ] &&`: nothing runs without a token (an empty
//     line, Ctrl-D, a failed read), so an empty auth is never written.
//   - The token reaches jq through its environment ($ENV.QUAY_AUTH), not its
//     arguments, which `ps` shows to every user of the machine.
//   - jq changes only the quay.io/rhoai key of .dockerconfigjson; every other
//     registry login stays as it is.
//   - `oc get -o json` keeps metadata.resourceVersion in the object, so
//     `oc replace` fails with a conflict (409) if the Secret changed
//     meanwhile, instead of overwriting that change.
//   - A missing or garbled Secret makes jq fail (or print nothing), so
//     `oc replace` gets no object and changes nothing.
//   - @base64d and $ENV need jq 1.6 or later.
//   - `unset QUAY_AUTH` drops the token from the shell.
//
// The token is the value step 1 takes: the base64 "auth" of a Docker
// config, user:password. Step 1 also accepts it without its = padding (the
// updater pads it); CRI-O rejects an unpadded value, so the prompt asks for
// the padded one. scripts/test-node-pull-secret.sh runs this file against
// a stub oc.
//
//go:embed node_pull_secret.sh
var nodePullSecretScript string

// NodePullSecretCommand is node_pull_secret.sh without its final newline.
var NodePullSecretCommand = strings.TrimSpace(nodePullSecretScript)

// node_pull_secret_remove.sh removes the quay.io/rhoai entry from
// openshift-config/pull-secret, for a cluster-admin who prefers the CLI.
// Unlike Remove from the nodes' pull secret, which takes out only the entry
// this tool recorded adding (node_pull_record.go), the command removes
// whatever entry is there, also one the cluster was provisioned with: it
// says so and runs only after the user types yes (printf and read, as in
// node_pull_secret.sh; no comment line, which zsh does not take at an
// interactive prompt by default). The same safeguards as
// node_pull_secret.sh: only that key changes, a missing or garbled Secret
// gives oc replace no object, and the kept resourceVersion makes a
// concurrent change fail with a conflict. It needs no token.
// scripts/test-node-pull-secret.sh runs it against a stub oc.
//
//go:embed node_pull_secret_remove.sh
var nodePullSecretRemoveScript string

// NodePullSecretRemoveCommand is node_pull_secret_remove.sh without its
// final newline.
var NodePullSecretRemoveCommand = strings.TrimSpace(nodePullSecretRemoveScript)

// NodePullInfo is the nodes' side of the pull secret for a cluster whose
// nodes may not use additional-pull-secret (controlPlane is
// ControlPlaneSelfManaged, ControlPlaneManaged or "" for unknown); nil on
// a hosted control plane. cs is the nightly CatalogSource.
func NodePullInfo(controlPlane string, cs types.CatalogSourceInfo) *types.NodePullSecretInfo {
	if controlPlane == ControlPlaneHosted {
		return nil
	}
	return &types.NodePullSecretInfo{Command: NodePullSecretCommand, RemoveCommand: NodePullSecretRemoveCommand, Pulled: CatalogPulledFromQuay(cs)}
}

// catalogPulledFromQuay: the nightly CatalogSource is READY on a
// quay.io/rhoai image, so a node has pulled from quay.io/rhoai with the
// nodes' own pull secret (its registry pod runs that image).
func CatalogPulledFromQuay(cs types.CatalogSourceInfo) bool {
	return cs.Exists && cs.State == "READY" && strings.HasPrefix(cs.Image, "quay.io/rhoai/")
}

// NodePullAdvice is what a catalog image pull failure tells the user to
// check, for the cluster's control plane.
func NodePullAdvice(c *kube.Client) string {
	return nodePullAdviceFor(CachedControlPlane(c))
}

// The cluster setup's pull secret item, where the command is.
const nodePullCommandPlace = "the command under Pull secret in the cluster setup (Status page)"

// ConsoleFormHint goes wherever the user is pointed to the command that
// sets the nodes' quay.io/rhoai entry by hand. The command takes the base64
// user:password token; the OpenShift web console's pull secret form takes
// the two halves apart, and "<robot>:<token>" typed into its Password field
// makes the login user:user:token, which Quay rejects (seen live on ROSA
// Classic, 2026-11-27).
const ConsoleFormHint = "In the web console's form, Username is the robot name and Password is only the token after the colon."

// NodeRolloutWait follows the advice to fix the nodes' quay.io/rhoai entry.
// Live on ROSA Classic (2026-11-27), the machine-config daemon wrote the
// corrected /var/lib/kubelet/config.json at 17:20:29, catalog pulls at 17:22
// still got Quay's old "Could not find robot" answer, and a retry after
// about 17:27 worked: the kubelet kept the old login for minutes. No exact
// time is claimed.
const NodeRolloutWait = "After the change, the nodes update without a reboot; the kubelet can keep using the old login for a few minutes, so wait about 5 minutes before you try again."

func nodePullAdviceFor(controlPlane string) string {
	switch controlPlane {
	case ControlPlaneHosted:
		return "Check that the pull secret has access to quay.io/rhoai (Setup step 1) and that the image exists; on a new cluster the credentials can take a few minutes to reach every node"
	case ControlPlaneSelfManaged:
		return "This cluster is self-managed: its nodes pull with the cluster pull secret, openshift-config/pull-secret, not with additional-pull-secret, which only the updater uses here. " +
			"A cluster-admin adds the quay.io/rhoai entry with Add to the nodes' pull secret under Pull secret in the cluster setup (Status page), or with the command there. " + ConsoleFormHint + " " + NodeRolloutWait + " Also check that the image exists"
	case ControlPlaneManaged:
		return "This cluster is run by Red Hat (ROSA Classic or OpenShift Dedicated): its nodes pull with the cluster pull secret, openshift-config/pull-secret, not with additional-pull-secret. " +
			"Red Hat creates that secret and documents no procedure for changing it there, so the updater does not change it; " + nodePullCommandPlace + " adds the quay.io/rhoai entry if you choose to. " + ConsoleFormHint + " " + NodeRolloutWait + " Also check that the image exists"
	default:
		return "The updater could not read whether this cluster has a hosted control plane. If it is self-managed, its nodes pull with the cluster pull secret, openshift-config/pull-secret, not with additional-pull-secret: " +
			"a cluster-admin adds the quay.io/rhoai entry with " + nodePullCommandPlace + ". " + ConsoleFormHint + " " + NodeRolloutWait + " On a hosted control plane (ROSA HCP), check the pull secret in Setup step 1. Also check that the image exists"
	}
}

// GitOpsProfilePullAdvice is the gitops profile's: it does not set up or
// read pull secrets (gitops.ProfileNoPullSecret).
func GitOpsProfilePullAdvice(*kube.Client) string {
	return "Check that the cluster's pull secrets, which Git or ACM manage here, have access to quay.io/rhoai (the nodes pull with openshift-config/pull-secret, and on a hosted control plane also with kube-system/additional-pull-secret) and that the image exists"
}
