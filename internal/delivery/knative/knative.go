/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

// Package knative delivers events with Knative Eventing: one Broker for the
// platform, one Trigger per Subscription, and an EventTransform between the
// Trigger and the sink for a Subscription with a transform. Knative objects
// are handled as unstructured so we don't depend on Knative's Go modules.
package knative

import (
	"context"
	"fmt"

	"github.com/platform-mesh/contrib-eventing/api/v1alpha1"
	"github.com/platform-mesh/contrib-eventing/internal/contract"
	"github.com/platform-mesh/contrib-eventing/internal/delivery"
	"github.com/platform-mesh/contrib-eventing/internal/transform"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	// BrokerName is the name of the one Broker.
	BrokerName = "default"

	// The backoff of Knative's default Broker config. A Trigger with its own
	// delivery replaces the Broker's delivery as a whole, and the JetStream
	// dispatcher crashes on a retry without backoff, so we always set both.
	defaultBackoffPolicy = "exponential"
	defaultBackoffDelay  = "PT0.2S"

	subscriptionAnnotation = "eventing.platform-mesh.io/subscription"
)

var (
	brokerGVK    = schema.GroupVersionKind{Group: "eventing.knative.dev", Version: "v1", Kind: "Broker"}
	triggerGVK   = schema.GroupVersionKind{Group: "eventing.knative.dev", Version: "v1", Kind: "Trigger"}
	transformGVK = schema.GroupVersionKind{Group: "eventing.knative.dev", Version: "v1alpha1", Kind: "EventTransform"}
)

// Backend implements delivery.Backend with one Broker for the whole platform.
type Backend struct {
	Client ctrlruntimeclient.Client
	// Namespace holds the Broker and the Triggers.
	Namespace string
}

// Ensure makes sure the Broker exists and the Subscription has a Trigger, and
// an EventTransform of the same name if it transforms events. It reports
// whether both are ready.
func (b *Backend) Ensure(ctx context.Context, trigger string, sub *v1alpha1.Subscription) (delivery.Status, error) {
	if err := b.ensureBroker(ctx); err != nil {
		return delivery.Status{}, err
	}

	t := b.object(triggerGVK, trigger)
	var et *unstructured.Unstructured
	if sub.Spec.Transform != nil {
		var err error
		if et, err = b.ensureTransform(ctx, trigger, sub); err != nil {
			return delivery.Status{}, err
		}
		// The broker answers 404 while the Trigger points at a transform without
		// an address, so the Trigger keeps its delivery until the transform is up.
		if s := transformReadiness(et); !s.Ready {
			uses, err := b.usesTransform(ctx, t)
			if err != nil {
				return delivery.Status{}, err
			}
			if !uses {
				return s, nil
			}
		}
	}

	_, err := controllerutil.CreateOrUpdate(ctx, b.Client, t, func() error {
		t.SetAnnotations(map[string]string{subscriptionAnnotation: sub.Name})
		return unstructured.SetNestedMap(t.Object, b.triggerSpec(trigger, sub), "spec")
	})
	if apierrors.IsBadRequest(err) || apierrors.IsInvalid(err) {
		// Knative's webhook rejected the Trigger, for example a timeout that
		// isn't a duration.
		return delivery.Status{}, fmt.Errorf("%w: %w", delivery.ErrInvalid, err)
	}
	if err != nil {
		return delivery.Status{}, fmt.Errorf("trigger %s/%s: %w", b.Namespace, trigger, err)
	}
	if et == nil {
		// The Trigger delivers to the sink now, so a transform from before can go.
		if err := b.deleteTransform(ctx, trigger); err != nil {
			return delivery.Status{}, err
		}
	} else if s := transformReadiness(et); !s.Ready {
		return s, nil
	}
	return readiness(t), nil
}

// Delete removes the Subscription's Trigger and EventTransform. The Broker
// stays.
func (b *Backend) Delete(ctx context.Context, trigger string) error {
	if err := ctrlruntimeclient.IgnoreNotFound(b.Client.Delete(ctx, b.object(triggerGVK, trigger))); err != nil {
		return err
	}
	return b.deleteTransform(ctx, trigger)
}

// ensureTransform sets up the EventTransform that the Trigger delivers to. It
// sends the result to the sink and passes the sink's answer back, so the
// Trigger's retries and dead letter sink cover both. Replies are discarded:
// they would go back to the Broker.
func (b *Backend) ensureTransform(ctx context.Context, name string, sub *v1alpha1.Subscription) (*unstructured.Unstructured, error) {
	et := b.object(transformGVK, name)
	_, err := controllerutil.CreateOrUpdate(ctx, b.Client, et, func() error {
		et.SetAnnotations(map[string]string{subscriptionAnnotation: sub.Name})
		return unstructured.SetNestedMap(et.Object, map[string]any{
			"jsonata": map[string]any{"expression": transform.Wrap(sub.Spec.Transform.JSONata)},
			"sink":    map[string]any{"uri": sub.Spec.Sink.URI},
			"reply":   map[string]any{"discard": true},
		}, "spec")
	})
	if meta.IsNoMatchError(err) {
		return nil, fmt.Errorf("%w: transforms need Knative's EventTransform, which this cluster doesn't have", delivery.ErrInvalid)
	}
	if apierrors.IsBadRequest(err) || apierrors.IsInvalid(err) {
		return nil, fmt.Errorf("%w: %w", delivery.ErrInvalid, err)
	}
	if err != nil {
		return nil, fmt.Errorf("event transform %s/%s: %w", b.Namespace, name, err)
	}
	return et, nil
}

// deleteTransform also succeeds without Knative's EventTransform, so the
// finalizer can go on a cluster that never had it.
func (b *Backend) deleteTransform(ctx context.Context, name string) error {
	err := b.Client.Delete(ctx, b.object(transformGVK, name))
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	return err
}

// usesTransform reports whether the Trigger already delivers to its transform.
func (b *Backend) usesTransform(ctx context.Context, t *unstructured.Unstructured) (bool, error) {
	err := b.Client.Get(ctx, ctrlruntimeclient.ObjectKeyFromObject(t), t)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("trigger %s/%s: %w", b.Namespace, t.GetName(), err)
	}
	kind, _, _ := unstructured.NestedString(t.Object, "spec", "subscriber", "ref", "kind")
	return kind == transformGVK.Kind, nil
}

func (b *Backend) object(gvk schema.GroupVersionKind, name string) *unstructured.Unstructured {
	o := &unstructured.Unstructured{}
	o.SetGroupVersionKind(gvk)
	o.SetNamespace(b.Namespace)
	o.SetName(name)
	return o
}

func (b *Backend) ensureBroker(ctx context.Context) error {
	br := &unstructured.Unstructured{}
	br.SetGroupVersionKind(brokerGVK)
	br.SetNamespace(b.Namespace)
	br.SetName(BrokerName)
	if err := b.Client.Create(ctx, br); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("broker %s/%s: %w", b.Namespace, BrokerName, err)
	}
	return nil
}

// triggerSpec translates a Subscription into a Trigger spec. Knative delivers
// an event only if every filter matches: one for the types, one for the orgs.
// Triggers cannot tell replies apart, so replies are blocked in front of the
// Broker (see the NetworkPolicy in config/deploy/eventing.yaml). Without a
// delivery the Trigger takes the Broker's, which is complete. With a transform
// the Trigger delivers to the EventTransform named like it.
func (b *Backend) triggerSpec(name string, sub *v1alpha1.Subscription) map[string]any {
	filters := []any{anyOf("type", sub.Spec.Filter.Types)}
	if len(sub.Spec.Filter.Orgs) > 0 {
		filters = append(filters, anyOf(contract.OrgExtension, sub.Spec.Filter.Orgs))
	}
	subscriber := map[string]any{"uri": sub.Spec.Sink.URI}
	if sub.Spec.Transform != nil {
		// Knative fills in the namespace, so we set it to keep the spec unchanged.
		subscriber = map[string]any{"ref": map[string]any{
			"apiVersion": transformGVK.GroupVersion().String(),
			"kind":       transformGVK.Kind,
			"name":       name,
			"namespace":  b.Namespace,
		}}
	}
	spec := map[string]any{
		"broker":     BrokerName,
		"filters":    filters,
		"subscriber": subscriber,
	}
	if d := sub.Spec.Delivery; d != nil {
		delivery := map[string]any{
			"backoffPolicy": defaultBackoffPolicy,
			"backoffDelay":  defaultBackoffDelay,
		}
		if d.Retry != nil {
			delivery["retry"] = int64(*d.Retry)
		}
		if d.BackoffPolicy != nil {
			delivery["backoffPolicy"] = *d.BackoffPolicy
		}
		if d.BackoffDelay != nil {
			delivery["backoffDelay"] = *d.BackoffDelay
		}
		if d.Timeout != nil {
			delivery["timeout"] = *d.Timeout
		}
		if d.DeadLetterSink != nil {
			delivery["deadLetterSink"] = map[string]any{"uri": d.DeadLetterSink.URI}
		}
		spec["delivery"] = delivery
	}
	return spec
}

// anyOf matches events whose attribute has one of the values.
func anyOf(attribute string, values []string) map[string]any {
	exact := make([]any, 0, len(values))
	for _, v := range values {
		exact = append(exact, map[string]any{"exact": map[string]any{attribute: v}})
	}
	return map[string]any{"any": exact}
}

// readiness reads the Trigger's Ready condition. Knative folds the Broker's
// state into it, so this is the only thing we need to look at.
func readiness(t *unstructured.Unstructured) delivery.Status {
	status, reason, message := readyCondition(t)
	if status == "" {
		return delivery.Status{Reason: "TriggerNotReady", Message: "waiting for Knative to set up delivery"}
	}
	if status == "True" {
		return delivery.Status{Ready: true, Reason: "Ready", Message: "events are delivered to the sink"}
	}
	if reason == "" {
		reason = "TriggerNotReady"
	}
	return delivery.Status{Reason: reason, Message: message}
}

// transformReadiness reads the EventTransform's Ready condition, but only once
// Knative has seen its current spec: after a change, the old one may still be
// running.
func transformReadiness(et *unstructured.Unstructured) delivery.Status {
	notReady := delivery.Status{Reason: "TransformNotReady", Message: "waiting for Knative to set up the transform"}
	observed, _, _ := unstructured.NestedInt64(et.Object, "status", "observedGeneration")
	if observed != et.GetGeneration() {
		return notReady
	}
	status, reason, message := readyCondition(et)
	if status == "True" {
		return delivery.Status{Ready: true}
	}
	if reason != "" {
		message = reason + ": " + message
	}
	if message != "" {
		notReady.Message = message
	}
	return notReady
}

// readyCondition returns the Ready condition's status, reason and message, or
// an empty status without one.
func readyCondition(u *unstructured.Unstructured) (status, reason, message string) {
	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conditions {
		m, ok := c.(map[string]any)
		if !ok || m["type"] != "Ready" {
			continue
		}
		status, _ = m["status"].(string)
		reason, _ = m["reason"].(string)
		message, _ = m["message"].(string)
		return status, reason, message
	}
	return "", "", ""
}
