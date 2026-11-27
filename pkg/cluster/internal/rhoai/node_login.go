package rhoai

import (
	"regexp"
	"strings"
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
// Only the robot's username is taken from the message; it holds no token,
// and none is read or logged here.

const (
	quayRobotNotFound      = "Could not find robot with username: "
	containerLoginRejected = "unable to retrieve auth token: invalid username/password"
)

// quayRobotName is a Quay robot account's username, <namespace>+<name>.
var quayRobotName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*\+[A-Za-z0-9_]+`)

// QuayLoginRejected reports whether detail, the kubelet's message of a
// failed image pull, says that Quay refused the node's login for a
// quay.io/rhoai image, and the robot account Quay names ("" when it names
// none).
func QuayLoginRejected(detail string) (robot string, rejected bool) {
	if !strings.Contains(detail, "quay.io/rhoai/") {
		return "", false
	}
	_, after, robotNamed := strings.Cut(detail, quayRobotNotFound)
	if !robotNamed && !strings.Contains(detail, containerLoginRejected) {
		return "", false
	}
	return quayRobotName.FindString(after), true
}

// NodeLoginRejected is the plain explanation that leads the message of a
// node pull Quay refused to log in (QuayLoginRejected), for the cluster's
// control plane (ControlPlaneHosted, ControlPlaneManaged,
// ControlPlaneSelfManaged, or "" when it is not known). robot is the
// username Quay named ("" for none). savedWorks: Quay accepts the updater's
// own saved token (kube-system/additional-pull-secret). Only then, and only
// where the nodes pull with openshift-config/pull-secret, a second sentence
// says that the nodes' copy is the one to fix, and where.
func NodeLoginRejected(robot, controlPlane string, savedWorks bool) string {
	login := "the login"
	if robot != "" {
		login = "the login of robot " + robot
	}
	where := "the nodes' pull secret"
	clusterSecret := controlPlane == ControlPlaneSelfManaged || controlPlane == ControlPlaneManaged
	if clusterSecret {
		where += " (openshift-config/pull-secret)"
	}
	lead := "The cluster's nodes could not log in to quay.io/rhoai: Quay rejected " + login + " in " + where + "."
	if !savedWorks || !clusterSecret {
		return lead
	}
	update := " The updater's own saved token works, so the nodes' copy is out of date or wrong: update the quay.io/rhoai entry with "
	if controlPlane == ControlPlaneSelfManaged {
		update += "Add to the nodes' pull secret under Pull secret in the cluster setup (Status page), or with the command there"
	} else {
		update += nodePullCommandPlace
	}
	// No ConsoleFormHint here: the advice that follows in the same message
	// (nodePullAdviceFor), and the Diagnostics fix, carry it next to the
	// command. NodeRolloutWait comes right after the check; the advice's
	// copy is dropped from the details (catalog.WithPullFailureLead).
	return lead + update + ", then click Check that the nodes can pull. " + NodeRolloutWait
}
