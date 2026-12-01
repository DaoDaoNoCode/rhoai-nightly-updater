package serving

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// A model setup whose gateway answers a call without a token
// (probeWithoutToken: "unauthenticated") confirms it, then takes the model
// it applied off the gateway. Only setup does: the standalone check and the
// status read and say, they never write.

// unauthenticatedConfirmWindow bounds how long setup repeats the call
// without a token before it acts. Right after a model is Ready, the
// gateway's authentication can still be on its way: odh-model-controller
// creates AuthPolicy <gateway>-authn when it reconciles the first model on
// the gateway, and Kuadrant then configures Authorino and the gateway's
// Envoy. Each of these is a watch-driven reconcile that takes seconds; a
// minute leaves room for a busy controller without keeping a model open
// for long. The first refusal (401 or 403) ends it as a pass.
var unauthenticatedConfirmWindow = time.Minute

// openConfirm is the outcome of confirmOpen: refused (a pass), or the last
// answer at the end of the window.
type openConfirm struct {
	refused bool
	status  int  // the last answer's HTTP status (0: none)
	open    bool // the last answer was a 2xx
}

// confirmOpen repeats the call without a token every modelCallPoll, up to
// unauthenticatedConfirmWindow, on the injected clock.
func confirmOpen(c *kube.Client, target string, body []byte) openConfirm {
	var out openConfirm
	_, _ = kube.WaitForGone(c, unauthenticatedConfirmWindow, modelCallPoll, func(cc *kube.Client) (bool, error) {
		status, _, err := callModelOnce(cc.Context(), target, body, "")
		switch {
		case err != nil:
			out.status, out.open = 0, false
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			out = openConfirm{refused: true, status: status}
			return true, nil
		default:
			out.status, out.open = status, status >= 200 && status < 300
		}
		return false, nil
	})
	return out
}

// errModelReplaced: the model is gone or has another UID than the one this
// setup applied, so nothing was written.
var errModelReplaced = errors.New("the model was deleted or replaced since this setup applied it")

// takeModelOffGateway removes spec.router from the tool's model name in
// project (it is then reached only inside the cluster), if it is still
// the model this setup applied (uid), bound to the resourceVersion it is
// read at: a change in between (409) writes nothing.
func takeModelOffGateway(c *kube.Client, project, name, uid string) error {
	model, found, err := ReadToolModel(c, project, name)
	switch {
	case err != nil:
		return err
	case !found || model.Metadata.UID != uid:
		return errModelReplaced
	}
	return writeModelRouter(c, project, name, model.Metadata.ResourceVersion, ExposurePlan{Exposure: ExposureInternal})
}

// closeOpenModel handles setup's "unauthenticated" check of the model it
// applied (uid): it confirms the gateway still answers without a token,
// takes the model off the gateway, and says what one more call without a
// token saw. It returns the check to report: the original one when the
// gateway refused within the window (with a note), else a failure whose
// Message says what was done.
func closeOpenModel(c *kube.Client, project, name, uid, typ, gw string, toolGateway bool, check types.ModelCallCheck) types.ModelCallCheck {
	model, found, err := ReadToolModel(c, project, name)
	if err != nil || !found || model.Metadata.UID != uid {
		check.Message = fmt.Sprintf("%s It was not taken off the gateway: %s.", check.Message, kube.FirstNonEmpty(errText(err), errModelReplaced.Error()))
		return check
	}
	served := kube.FirstNonEmpty(model.Spec.Model.Name, name)
	target, body := modelCallRequest(model.Status.URL, served, typ)
	gw = kube.FirstNonEmpty(gw, "the gateway")
	conf := confirmOpen(c, target, body)
	if conf.refused {
		return types.ModelCallCheck{OK: true, Result: "ok", Status: check.Status, URL: check.URL,
			Message: fmt.Sprintf("The model answers. A request without a token was answered once right after it became ready, then refused (HTTP %d): gateway %s's authentication was still being set up.", conf.status, gw)}
	}
	if !conf.open {
		check.Message += fmt.Sprintf(" Asked again for %s, it neither refused nor answered a request without a token (%s), so it was not taken off the gateway.", ClockText(unauthenticatedConfirmWindow), statusText(conf.status))
		return check
	}
	first := fmt.Sprintf("%s answered without a token through gateway %s (HTTP %d, again after %s).", name, gw, conf.status, ClockText(unauthenticatedConfirmWindow))
	if err := takeModelOffGateway(c, project, name, uid); err != nil {
		if errors.Is(err, errModelReplaced) {
			check.Message = fmt.Sprintf("%s It was not taken off the gateway: %v, so nothing was changed. Gateway %s does not check who calls, so models routed through it may be reachable the same way.", first, err, gw)
			return check
		}
		check.Message = fmt.Sprintf("%s Setup could not take it off the gateway (%v): it is still reachable without a token at %s; set it up again inside the cluster or delete it.", first, err, kube.FirstNonEmpty(model.Status.URL, target))
		return check
	}
	inside := kube.FirstNonEmpty(ModelInClusterURL(model), internalAddress(project, name))
	kept := "The model and its token Secret are kept."
	if toolGateway {
		kept = fmt.Sprintf("The model, its token Secret and %s's entry in the gateway's allowed projects are kept.", project)
	}
	now := kube.NowRFC3339()
	after := "A request without a token right after got no answer."
	if status, _, err := callModelOnce(c.Context(), target, body, ""); err == nil {
		switch {
		case status >= 200 && status < 300:
			after = fmt.Sprintf("A request without a token was still answered at %s (HTTP %d): KServe may still be removing the route; check again on the Models tab.", now, status)
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			after = fmt.Sprintf("A request without a token is now refused (HTTP %d).", status)
		default:
			after = fmt.Sprintf("A request without a token is now not answered (HTTP %d).", status)
		}
	}
	msg := fmt.Sprintf("%s Setup took it off the gateway; it is now reached only inside the cluster at %s. %s %s Gateway %s does not check who calls, so other models routed through it may be reachable the same way. Once %s's AuthPolicy is enforced, Set up again to reach it through the gateway.", first, inside, after, kept, gw, gw)
	// The tab no longer says anyone can use it: what is remembered for
	// this model is that it was taken off the gateway.
	rememberCallCheck(c, project, name, uid, types.ModelCallCheck{Result: "not-checked", At: now,
		Message: fmt.Sprintf("Not checked since Set up took it off gateway %s at %s, after it answered without a token there; it is reached only inside the cluster now. Check again to call it there.", gw, now)})
	return types.ModelCallCheck{Result: "unauthenticated", Status: conf.status, URL: target, Message: msg, At: now}
}

func statusText(status int) string {
	if status == 0 {
		return "no answer"
	}
	return fmt.Sprintf("HTTP %d", status)
}
