package kube

import (
	"errors"
	"fmt"
	"testing"
)

// WriteRefused: only an answer that refuses a write before it is applied,
// or a request this updater never sent, proves nothing was written.
func TestWriteRefused(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&K8sError{Status: 409}, true},
		{&K8sError{Status: 422}, true},
		{&K8sError{Status: 403}, true},
		{&K8sError{Status: 401}, true},
		{&K8sError{Status: 404}, true},
		{&K8sError{Status: 429}, true},
		{fmt.Errorf("apply: %w", &K8sError{Status: 400}), true},
		{&UnsentRequestError{Reason: "x"}, true},
		{fmt.Errorf("write: %w", &UnsentRequestError{Reason: "x"}), true},
		{&K8sError{Status: 408}, false},
		{&K8sError{Status: 410}, false},
		{&K8sError{Status: 502}, false},
		{nil, false},
		{&K8sError{Status: 500}, false},
		{&K8sError{Status: 504}, false},
		{errors.New("read tcp: connection reset by peer"), false},
	} {
		if got := WriteRefused(tc.err); got != tc.want {
			t.Errorf("WriteRefused(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
