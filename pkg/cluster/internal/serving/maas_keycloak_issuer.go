package serving

import (
	"fmt"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

// The issuer the test sign-in trusts is checked at each use, never taken
// from the record alone. Its host, keycloak-ingress-<namespace>.<apps
// domain>, is predictable: with the router's Strict route admission (the
// default) any project admin may claim it first with a Route of their own,
// and MaaS would then trust tokens their server signs. So before the tenant
// is pointed at the realm, and before any password is sent to the realm,
// the issuer is derived from the live Keycloak CR (with the admin's
// token), and the Route OpenShift made for the CR's Ingress must be the
// one the default router admitted for that host.

// keycloakIngressName is the Ingress the RHBK operator makes for the CR
// (KeycloakIngressDependentResource: <cr>-ingress); OpenShift's
// ingress-to-route controller makes a Route owned by it.
const keycloakIngressName = keycloakCRName + "-ingress"

// keycloakRoute is a Route as read.
type keycloakRoute struct {
	Metadata kube.ObjectMeta `json:"metadata"`
	Spec     struct {
		Host string `json:"host"`
	} `json:"spec"`
	Status struct {
		Ingress []struct {
			Host       string           `json:"host"`
			RouterName string           `json:"routerName"`
			Conditions []kube.Condition `json:"conditions"`
		} `json:"ingress"`
	} `json:"status"`
}

// readKeycloakRoute says why host is not this tool's ("" when it is): a
// Route in the tool's namespace, owned by Keycloak's Ingress, for host,
// whose status shows the default router admitted it for that host. A
// Route someone else made first for the host is admitted instead of ours
// (Strict admission), and ours then shows HostAlreadyClaimed.
func readKeycloakRoute(c *kube.Client, host string) (string, error) {
	if err := keycloakUserOnly(c); err != nil {
		return "", err
	}
	var items []keycloakRoute
	if err := c.ListInto(rhoai.NamespacedPath("route.openshift.io/v1", "routes", KeycloakNamespace, ""), &items); err != nil {
		return "", fmt.Errorf("list the Routes in %s: %w", KeycloakNamespace, err)
	}
	why := "no Route of Keycloak's Ingress " + keycloakIngressName + " serves host " + host + " yet"
	for _, r := range items {
		owned := false
		for _, o := range r.Metadata.OwnerReferences {
			owned = owned || (o.Kind == "Ingress" && o.Name == keycloakIngressName)
		}
		if !owned || r.Spec.Host != host {
			continue
		}
		why = "the default router has not admitted Route " + r.Metadata.Name + " for " + host + " yet"
		for _, in := range r.Status.Ingress {
			if in.Host != host || in.RouterName != "default" {
				continue
			}
			cond, ok := kube.FindCondition(in.Conditions, "Admitted")
			if ok && cond.Status == "True" {
				return "", nil
			}
			if ok {
				why = "the default router did not admit Route " + r.Metadata.Name + " for " + host + " (" + kube.FirstNonEmpty(cond.Reason, "not admitted") + ": " + kube.TruncateText(cond.Message, 200) + "); another Route may have claimed the host first"
			}
		}
	}
	return why, nil
}

// keycloakLiveIssuer is the issuer to trust now: derived from the live
// Keycloak CR's host name (read with c, the admin's own client), which
// must give this realm's https issuer, equal the expected one (the
// recorded issuer; with none recorded, the tenant's mark of this tool when
// it is this realm's issuer), equal the tenant's spec.oidc.issuerUrl while
// that is this tool's, and be served by the Route the default router
// admitted for it. why says what failed ("" when nothing did); err is a
// read that failed.
func keycloakLiveIssuer(c *kube.Client, rec KeycloakRecord, ten *keycloakTenant) (issuer, why string, err error) {
	expected := rec.Issuer
	if expected == "" && ten != nil && ten.mark() != "" {
		if err := keycloakIssuerCheck(ten.mark()); err == nil {
			expected = ten.mark()
		}
	}
	if expected == "" {
		return "", "no issuer of this tool's realm is recorded, and the tenant carries no usable mark", nil
	}
	api, err := keycloakServedVersion(c)
	if err != nil {
		return "", "", err
	}
	if api == "" {
		return "", "the API server does not serve " + keycloakGroup + " (the RHBK operator is gone)", nil
	}
	kc, found, err := readKeycloakCR(c, api)
	switch {
	case err != nil:
		return "", "", err
	case !found:
		return "", "Keycloak " + KeycloakNamespace + "/" + keycloakCRName + " is gone", nil
	case rec.KeycloakUID != "" && kc.Metadata.UID != rec.KeycloakUID:
		return "", "Keycloak " + KeycloakNamespace + "/" + keycloakCRName + " is not the one Set up created", nil
	}
	host := kc.Spec.Hostname.Hostname
	issuer = keycloakIssuer(host)
	if err := keycloakIssuerCheck(issuer); err != nil || host == "" {
		return "", "Keycloak's host name is not usable (" + host + ")", nil
	}
	if issuer != expected {
		return "", "Keycloak's issuer is " + issuer + ", not " + expected + " (recorded at Set up)", nil
	}
	if ten != nil && len(ten.Spec.OIDC) > 0 && ten.mark() == expected && ten.issuer() != issuer {
		return "", "the tenant's spec.oidc names " + ten.issuer() + ", not this realm", nil
	}
	if why, err := readKeycloakRoute(c, host); err != nil || why != "" {
		return "", why, err
	}
	return issuer, "", nil
}
