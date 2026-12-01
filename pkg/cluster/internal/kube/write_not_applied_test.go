package kube

import (
	"errors"
	"fmt"
	"testing"
)

// WriteNotApplied: only an answer that refuses a write before it is applied,
// or a request this updater never sent, proves nothing was written.
func TestWriteNotApplied(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&K8sError{Status: 409}, true},
		{&K8sError{Status: 422}, true},
		{&K8sError{Status: 403}, true},
		{fmt.Errorf("apply: %w", &K8sError{Status: 400}), true},
		{&UnsentRequestError{Reason: "x"}, true},
		{&K8sError{Status: 500}, false},
		{&K8sError{Status: 504}, false},
		{errors.New("read tcp: connection reset by peer"), false},
	} {
		if got := WriteNotApplied(tc.err); got != tc.want {
			t.Errorf("WriteNotApplied(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
