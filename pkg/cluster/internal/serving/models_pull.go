package serving

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

// A model's image pull that fails is not at once a reason to stop: live
// (ROSA HCP, 2026-11-18) a model's pod landed on a node created three
// minutes earlier, failed with ErrImagePull, then ImagePullBackOff, and
// pulled by itself a few minutes later, once the cluster's credentials for
// quay.io/rhoai had reached the new node. So the setup waits on a failing
// pull for a grace window, longer on a young node, and only then fails
// with what to check. A registry that does not have the image (manifest
// unknown) still fails at once: waiting cannot help, unless a mirror of
// the cluster covers the image and the node has not tried it. Live (ROSA
// HCP, RHOAI 3.7.0-ea.1 nightly, 2026-11-26) a fresh cluster's
// ImageDigestMirrorSet (registry.redhat.io/rhoai to quay.io/rhoai, made
// with rosa create image-mirror) was two minutes old when a model's
// storage-initializer failed with "manifest unknown" from
// registry.redhat.io alone: a nightly digest exists only on quay.io/rhoai,
// and the node did not use the mirror yet. The kubelet kept retrying, and
// the same pod ran a few minutes later with the same image by digest, once
// the mirror configuration had reached the node. So such a pull gets the
// grace window too, a young node's when the mirror object is young
// (pullMirrorGrace).
var (
	// modelImagePullGrace is how long a failing pull is waited on.
	modelImagePullGrace = 2 * time.Minute
	// ModelImagePullGraceYoungNode is the window on a node that joined less
	// than modelYoungNodeAge ago.
	ModelImagePullGraceYoungNode = 8 * time.Minute
	modelYoungNodeAge            = 15 * time.Minute
)

// modelPullGrace is the window for a pull failing on node, and a note on
// the node's age ("" when it is not young or cannot be read). The node is
// read by name with the list this app already has on nodes (a field
// selector, no get rule).
func modelPullGrace(c *kube.Client, node string) (time.Duration, string) {
	if node == "" {
		return modelImagePullGrace, ""
	}
	q := url.Values{"fieldSelector": {"metadata.name=" + node}}
	body, _, err := c.Get("/api/v1/nodes?" + q.Encode())
	if err != nil {
		return modelImagePullGrace, ""
	}
	var list struct {
		Items []struct {
			Metadata kube.ObjectMeta `json:"metadata"`
		} `json:"items"`
	}
	if json.Unmarshal(body, &list) != nil || len(list.Items) != 1 {
		return modelImagePullGrace, ""
	}
	created, err := time.Parse(time.RFC3339, list.Items[0].Metadata.CreationTimestamp)
	if err != nil {
		return modelImagePullGrace, ""
	}
	age := kube.Clock().Now().Sub(created)
	if age < 0 || age >= modelYoungNodeAge {
		return modelImagePullGrace, ""
	}
	return ModelImagePullGraceYoungNode, fmt.Sprintf(" Node %s joined the cluster %s ago: a new node can get its pull credentials a few minutes after it joins.", node, minutesText(age))
}

// minutesText is a duration in whole minutes, in words.
func minutesText(d time.Duration) string {
	m := int(d.Round(time.Minute) / time.Minute)
	switch {
	case m < 1:
		return "less than a minute"
	case m == 1:
		return "1 minute"
	}
	return fmt.Sprintf("%d minutes", m)
}

// pullMirror is a mirror rule of the cluster that serves a failing pull's
// image: an entry of an ImageDigestMirrorSet, ImageContentSourcePolicy or
// ImageTagMirrorSet.
type pullMirror struct {
	kind, name, source string
	mirrors            []string
	// locations are where a node looks for the image through the rule:
	// each mirror with the image's path below the source.
	locations []string
	// created is the object's creation time (zero when it cannot be read).
	created time.Time
	// digest: the rule's mirrors serve pulls by digest (an IDMS or ICSP);
	// an ITMS's serve pulls by tag.
	digest bool
}

// The mirror objects a node's registries.conf is rendered from, listed
// with the reads the image plan already has (imageMirrored) and the
// ImageContentSourcePolicies; the first two kinds serve pulls by digest.
var pullMirrorKinds = []string{"ImageDigestMirrorSet", "ImageContentSourcePolicy", "ImageTagMirrorSet"}

// readMirrorRules lists every mirror rule of the cluster, unfiltered (a
// wait matches them to each failing image: pullMirrorsServing). A
// collection the cluster does not serve (404) has none; any other failure
// is an error, and no rule is taken as read.
func readMirrorRules(c *kube.Client) ([]pullMirror, error) {
	type entry struct {
		Source  string   `json:"source"`
		Mirrors []string `json:"mirrors"`
	}
	var rules []pullMirror
	for i, path := range []string{
		rhoai.ClusterPath("config.openshift.io/v1", "imagedigestmirrorsets", ""),
		rhoai.ClusterPath("operator.openshift.io/v1alpha1", "imagecontentsourcepolicies", ""),
		rhoai.ClusterPath("config.openshift.io/v1", "imagetagmirrorsets", ""),
	} {
		var list struct {
			Items []struct {
				Metadata kube.ObjectMeta `json:"metadata"`
				Spec     struct {
					Digest     []entry `json:"imageDigestMirrors"`
					Repository []entry `json:"repositoryDigestMirrors"`
					Tag        []entry `json:"imageTagMirrors"`
				} `json:"spec"`
			} `json:"items"`
		}
		found, err := c.GetIntoOptional(path, &list)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		for _, o := range list.Items {
			created, _ := time.Parse(time.RFC3339, o.Metadata.CreationTimestamp)
			for _, e := range append(append(o.Spec.Digest, o.Spec.Repository...), o.Spec.Tag...) {
				rules = append(rules, pullMirror{kind: pullMirrorKinds[i], name: o.Metadata.Name, source: e.Source, mirrors: e.Mirrors, created: created, digest: i < 2})
			}
		}
	}
	return rules, nil
}

// pullMirrorsServing are the rules a node uses for a pull of image, with
// their locations: of the rules with a mirror other than their source
// (runtime-utils registries.go mirrorsContainsARealMirror), those whose
// source covers the image's repository most specifically (openshift/api
// config/v1 types_image_digest_mirror_set.go: "only the objects which
// define the most specific namespace match will be used"), and of those
// the ones that serve its kind of pull (a digest's or a tag's,
// containers/image sysregistriesv2 PullSourcesFromReference).
func pullMirrorsServing(rules []pullMirror, image string) []pullMirror {
	repo := ImageRepository(image)
	host, _, _ := strings.Cut(repo, "/")
	byDigest := strings.Contains(image, "@")
	// specificity is how much of the repository a covering source
	// matches; a wildcard matches the host.
	specificity := func(source string) int {
		if strings.HasPrefix(source, "*.") {
			return len(host)
		}
		return len(strings.TrimSuffix(source, "/"))
	}
	hasRealMirror := func(r pullMirror) bool {
		for _, m := range r.mirrors {
			if m != r.source {
				return true
			}
		}
		return false
	}
	best := 0
	for _, r := range rules {
		if hasRealMirror(r) && MirrorCovers(r.source, repo) {
			best = max(best, specificity(r.source))
		}
	}
	var out []pullMirror
	for _, r := range rules {
		if !hasRealMirror(r) || !MirrorCovers(r.source, repo) || specificity(r.source) != best || r.digest != byDigest {
			continue
		}
		below := repo[len(host):]
		if !strings.HasPrefix(r.source, "*.") {
			below = repo[len(strings.TrimSuffix(r.source, "/")):]
		}
		for _, m := range r.mirrors {
			if m != r.source {
				r.locations = append(r.locations, strings.TrimSuffix(m, "/")+below)
			}
		}
		out = append(out, r)
	}
	return out
}

// The fields of a failed pull's error that name the sources a node tried
// (containers/image v5.36.0): newImageSource (docker/docker_image_src.go)
// joins its attempts as "(Mirrors also failed: [<reference>: <error>]...):
// <reference>: <error>", and each attempt's manifest read fails as
// "reading manifest <tag or digest> in <repository>: <error>"
// (docker/docker_client.go fetchManifest).
var (
	pullMirrorAttempt  = regexp.MustCompile(`\[(\S+?): `)
	pullPrimaryAttempt = regexp.MustCompile(`\]\): (\S+?): `)
	pullManifestRead   = regexp.MustCompile(`reading manifest \S+ in (\S+?): `)
)

// pullAttempts are the repositories a failed pull's message names as
// tried, whole (registry host included); ok is false when the message
// has none of the recognized fields.
func pullAttempts(msg string) (tried map[string]bool, ok bool) {
	tried = map[string]bool{}
	if _, attempts, found := strings.Cut(msg, "(Mirrors also failed: "); found {
		for _, re := range []*regexp.Regexp{pullMirrorAttempt, pullPrimaryAttempt} {
			for _, m := range re.FindAllStringSubmatch(attempts, -1) {
				tried[ImageRepository(m[1])] = true
			}
		}
	}
	for _, m := range pullManifestRead.FindAllStringSubmatch(msg, -1) {
		tried[m[1]] = true
	}
	return tried, len(tried) > 0
}

// untriedPullMirrors are the rules with a mirror location that a failed
// pull did not try: a location its message does not name as tried is one
// the node does not use yet. conclusive is false when the message is in
// no recognized form: then nothing shows that the node has not tried a
// mirror, and the pull is not waited on for one.
func untriedPullMirrors(mirrors []pullMirror, msg string) (untried []pullMirror, conclusive bool) {
	tried, ok := pullAttempts(msg)
	if !ok {
		return nil, false
	}
	for _, r := range mirrors {
		for _, loc := range r.locations {
			if !tried[loc] {
				untried = append(untried, r)
				break
			}
		}
	}
	return untried, true
}

// pullMirrorGrace is the window for a pull that the untried mirrors may
// serve once they reach the node, and a note on them: a young node's
// window when the youngest of them was created less than modelYoungNodeAge
// ago. A project user gets the reason, not the mirror object (a cluster
// fact).
func pullMirrorGrace(untried []pullMirror, projectUser bool) (time.Duration, string) {
	m := untried[0]
	for _, r := range untried[1:] {
		if r.created.After(m.created) {
			m = r
		}
	}
	age := kube.Clock().Now().Sub(m.created)
	young := !m.created.IsZero() && age >= 0 && age < modelYoungNodeAge
	grace := modelImagePullGrace
	if young {
		grace = ModelImagePullGraceYoungNode
	}
	why := "a node uses a new mirror only once the mirror configuration has reached it, and until then it asks the source registry, which does not have an image that only the mirror has."
	if projectUser {
		when := ""
		if young {
			when = ", set up a few minutes ago,"
		}
		return grace, " A cluster image mirror" + when + " covers this image, and the node has not tried it yet: " + why
	}
	when := ""
	if young {
		when = fmt.Sprintf(", created %s ago,", minutesText(age))
	}
	return grace, fmt.Sprintf(" %s %s%s mirrors %s to %s, and the node has not tried that mirror yet: %s", m.kind, m.name, when, m.source, strings.Join(m.mirrors, ", "), why)
}
