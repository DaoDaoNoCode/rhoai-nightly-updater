package rhoai

import (
	"regexp"
	"strings"
	"time"
)

// A node's pull of a quay.io/rhoai image that Quay refused to log in.
//
// CRI-O pulls with the containers/image library, which words a 401 from the
// registry's token endpoint (credentials it does not accept) as "unable to
// retrieve auth token: invalid username/password: <answer>"
// (containers/container-libs @33b95de5 image/docker/errors.go:27-28,
// ErrUnauthorizedForCredentials). Quay answers the login of a robot account
// whose token it does not accept with "Could not find robot with username:
// <name> and supplied password." (quay/quay @414317cf
// data/model/user.py:653-686). The kubelet passes both on in the pod's
// waiting message. A plain "unauthorized: access to the requested resource
// is not authorized" is not a rejected login (no credentials, or a robot
// without access to the repository), so it does not match.
//
// The rejection must belong to a quay.io/rhoai source: containers/image
// names the source before its error ("initializing source
// docker://quay.io/rhoai/<repo>:<tag>: <error>", and "): quay.io/rhoai/...:
// <error>" after a list of mirrors that also failed), so the auth error is
// matched only right after a quay.io/rhoai reference. A mirror's rejected
// login, or a message whose source is not clear, keeps the generic wording.
//
// Only the robot's username is taken from the message; it holds no token,
// and none is read or logged here. The message itself is never shown
// (catalog.PodPull).

const quayRobotNotFound = "Could not find robot with username: "

// quayRHOAILoginRejected is a quay.io/rhoai source reference followed by
// containers/image's rejected-login error; the group is Quay's answer up
// to the end of that clause.
var quayRHOAILoginRejected = regexp.MustCompile(`(?:docker://|^|[\s\[(])quay\.io/rhoai/[A-Za-z0-9._/-]+(?::[A-Za-z0-9._-]+)?(?:@sha256:[0-9a-f]{64})?: unable to retrieve auth token: invalid username/password: ([^;\]\n]*)`)

// quayRobotName is a Quay robot account's username, <namespace>+<name>.
var quayRobotName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*\+[A-Za-z0-9_]+`)

// QuayLoginRejected reports whether message, the kubelet's message of a
// failed image pull, says that Quay refused the node's login for a
// quay.io/rhoai source, and the robot account Quay names in that answer
// ("" when it names none).
func QuayLoginRejected(message string) (robot string, rejected bool) {
	m := quayRHOAILoginRejected.FindStringSubmatch(message)
	if m == nil {
		return "", false
	}
	if _, after, named := strings.Cut(m[1], quayRobotNotFound); named {
		robot = quayRobotName.FindString(after)
	}
	return robot, true
}

// SavedLogin is Quay's last verdict on the token saved in the updater's
// setup (kube-system/additional-pull-secret), as the setup's own check
// recorded it (registry.ReadPullSecret); Known is false when there is none.
type SavedLogin struct {
	Known    bool
	Accepted bool
	At       time.Time
}

// NodeLoginRejected is the plain explanation that leads the message of a
// node pull Quay refused to log in (QuayLoginRejected), for the cluster's
// control plane (ControlPlaneHosted, ControlPlaneManaged,
// ControlPlaneSelfManaged, or "" when it is not known). robot is the
// username Quay named ("" for none). It states what was observed, and no
// more: Quay rejected the nodes' login; Quay's last verdict on the token
// saved in the setup, only when there is one; and, where the nodes pull
// with openshift-config/pull-secret, how to check and fix its quay.io/rhoai
// entry. It does not say which credential a node sent.
func NodeLoginRejected(robot, controlPlane string, saved SavedLogin) string {
	lead := "The cluster's nodes could not log in to quay.io/rhoai: Quay rejected the nodes' login for the pull."
	if robot != "" {
		lead = "The cluster's nodes could not log in to quay.io/rhoai: Quay rejected robot " + robot + " for the nodes' pull."
	}
	if saved.Known {
		when := saved.At.UTC().Format("2006-01-02 15:04 UTC")
		if saved.Accepted {
			lead += " The token saved in the updater's setup was accepted by Quay when the setup last checked it, at " + when + "."
		} else {
			lead += " The token saved in the updater's setup was rejected by Quay too when the setup last checked it, at " + when + ": replace it under Pull secret in the cluster setup (Status page) first."
		}
	}
	var fix string
	switch controlPlane {
	case ControlPlaneSelfManaged:
		fix = "Add to the nodes' pull secret under Pull secret in the cluster setup (Status page), or with the command there"
	case ControlPlaneManaged:
		fix = nodePullCommandPlace
	default:
		return lead
	}
	// No ConsoleFormHint here: the advice that follows in the same message
	// (nodePullAdviceFor), and the Diagnostics fix, carry it next to the
	// command. NodeRolloutWait comes right after the check; the advice's
	// copy is dropped from the details (catalog.WithPullFailureLead).
	return lead + " Check the quay.io/rhoai entry in the nodes' pull secret, openshift-config/pull-secret: click Check that the nodes can pull, and if it fails, update the entry with " +
		fix + ". " + NodeRolloutWait
}
