/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

// Package delivery is the seam between Subscriptions and whatever moves the
// events. Knative is the only backend for now.
package delivery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"

	"github.com/platform-mesh/contrib-eventing/api/v1alpha1"
)

// ErrInvalid wraps errors of a backend that rejects the Subscription's
// delivery settings. Trying again doesn't help; the Subscription has to change.
var ErrInvalid = errors.New("invalid delivery")

// Backend delivers events to the sinks of the Subscriptions.
type Backend interface {
	// Ensure sets up delivery for a Subscription. name is unique per
	// Subscription across all workspaces.
	Ensure(ctx context.Context, name string, sub *v1alpha1.Subscription) (Status, error)
	// Delete stops delivery for a Subscription.
	Delete(ctx context.Context, name string) error
}

// Status is the delivery state of one Subscription.
type Status struct {
	Ready   bool
	Reason  string
	Message string
}

// Name is stable for a Subscription and unique across workspaces. The
// controller names its delivery after it, and the delivery guard finds the
// Subscription by it.
func Name(cluster, subscription string) string {
	sum := sha256.Sum256([]byte(cluster + "/" + subscription))
	return "sub-" + hex.EncodeToString(sum[:])[:16]
}

// Fingerprint changes whenever what the delivery guard enforces for a
// Subscription changes: its orgs, types, sources, sink or dead letter sink. The
// controller puts it into the Trigger's subscriber URL. A guard that has lost
// contact with kcp compares it with the rule it still has, and so notices a
// change it couldn't see itself. It never allows more than that rule does, so
// it isn't signed: whoever can change Triggers by hand can only hide from a cut
// off guard that its rule is outdated.
func Fingerprint(sub *v1alpha1.Subscription) string {
	sorted := func(values []string) []string {
		// Order and duplicates change nothing, and neither does nil or empty.
		out := append([]string{}, values...)
		slices.Sort(out)
		return slices.Compact(out)
	}
	deadLetter := ""
	if d := sub.Spec.Delivery; d != nil && d.DeadLetterSink != nil {
		deadLetter = d.DeadLetterSink.URI
	}
	// JSON keeps the fields apart. Strings and lists of them always marshal.
	b, _ := json.Marshal([]any{
		sorted(sub.Spec.Filter.Orgs), sorted(sub.Spec.Filter.Types), sorted(sub.Spec.Filter.Sources),
		sub.Spec.Sink.URI, deadLetter,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:32]
}

// Paths of the delivery guard: Triggers deliver to GuardSinkPath + Name + "/" +
// Fingerprint, and their dead letter sink is GuardDeadLetterPath + Name. The
// dead letter URL has to stay the same: when a Trigger's delivery settings
// change, Knative makes its channel subscription anew, and events that wait in
// the old one are lost.
const (
	GuardSinkPath       = "/s/"
	GuardDeadLetterPath = "/d/"
)
