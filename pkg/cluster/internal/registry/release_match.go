package registry

// ReleaseMatches returns the candidates whose operator version belongs to the
// release that target, a nightly tag, names. The image's own catalog is the
// truth: a tag's "-ea" does not have to be its CSV's (the rhoai-3.7 tag served
// only rhods-operator.3.7.0-ea.1, live on 2026-12-02). So every candidate of
// the tag's major.minor belongs to it, and when some of them also have the
// tag's EA number, only those do: a catalog with both 3.7.0-ea.2 and 3.7.0
// gives rhoai-3.7-ea.2 the EA and rhoai-3.7 the GA. Another major.minor never
// matches. version returns a candidate's version; candidates without one are
// left out. The order of candidates is kept.
func ReleaseMatches[T any](target Tag, candidates []T, version func(T) (Tag, bool)) []T {
	var release, sameEA []T
	for _, c := range candidates {
		v, ok := version(c)
		if !ok || v.Major != target.Major || v.Minor != target.Minor {
			continue
		}
		release = append(release, c)
		if v.EA == target.EA {
			sameEA = append(sameEA, c)
		}
	}
	if len(sameEA) > 0 {
		return sameEA
	}
	return release
}
