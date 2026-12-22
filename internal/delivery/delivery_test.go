/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package delivery

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/platform-mesh/contrib-eventing/api/v1alpha1"
)

// Everything the guard enforces changes the fingerprint; the order of a list,
// and what only Knative needs, don't.
func TestFingerprint(t *testing.T) {
	base := func() *v1alpha1.Subscription {
		return &v1alpha1.Subscription{Spec: v1alpha1.SubscriptionSpec{
			Filter:   v1alpha1.Filter{Types: []string{"t1", "t2"}, Orgs: []string{"acme", "globex"}, Sources: []string{"s1"}},
			Sink:     v1alpha1.Sink{URI: "https://sink.example"},
			Delivery: &v1alpha1.Delivery{DeadLetterSink: &v1alpha1.Sink{URI: "https://dead.example"}},
		}}
	}
	want := Fingerprint(base())
	assert.Regexp(t, "^[0-9a-f]{32}$", want)

	for name, change := range map[string]func(*v1alpha1.SubscriptionSpec){
		"order":     func(s *v1alpha1.SubscriptionSpec) { s.Filter.Orgs = []string{"globex", "acme"} },
		"duplicate": func(s *v1alpha1.SubscriptionSpec) { s.Filter.Types = []string{"t2", "t1", "t1"} },
		"retry":     func(s *v1alpha1.SubscriptionSpec) { n := int32(5); s.Delivery.Retry = &n },
	} {
		sub := base()
		change(&sub.Spec)
		assert.Equal(t, want, Fingerprint(sub), name)
	}
	seen := map[string]string{want: "base"}
	for name, change := range map[string]func(*v1alpha1.SubscriptionSpec){
		"org removed":       func(s *v1alpha1.SubscriptionSpec) { s.Filter.Orgs = []string{"acme"} },
		"every org":         func(s *v1alpha1.SubscriptionSpec) { s.Filter.Orgs = nil },
		"type removed":      func(s *v1alpha1.SubscriptionSpec) { s.Filter.Types = []string{"t1"} },
		"every source":      func(s *v1alpha1.SubscriptionSpec) { s.Filter.Sources = nil },
		"sink":              func(s *v1alpha1.SubscriptionSpec) { s.Sink.URI = "https://other.example" },
		"dead letter sink":  func(s *v1alpha1.SubscriptionSpec) { s.Delivery.DeadLetterSink.URI = "https://other.example" },
		"no dead letter":    func(s *v1alpha1.SubscriptionSpec) { s.Delivery.DeadLetterSink = nil },
		"org as a type":     func(s *v1alpha1.SubscriptionSpec) { s.Filter.Orgs, s.Filter.Types = s.Filter.Types, s.Filter.Orgs },
		"two orgs into one": func(s *v1alpha1.SubscriptionSpec) { s.Filter.Orgs = []string{"acme,globex"} },
	} {
		sub := base()
		change(&sub.Spec)
		f := Fingerprint(sub)
		assert.Empty(t, seen[f], name)
		seen[f] = name
	}

	a, b := base(), base()
	a.Spec.Delivery, b.Spec.Delivery = nil, &v1alpha1.Delivery{}
	a.Spec.Filter.Orgs, b.Spec.Filter.Orgs = nil, []string{}
	assert.Equal(t, Fingerprint(a), Fingerprint(b), "nil and empty mean the same")
}
