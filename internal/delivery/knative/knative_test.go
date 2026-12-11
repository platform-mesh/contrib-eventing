/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package knative

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-mesh/contrib-eventing/api/v1alpha1"
	"github.com/platform-mesh/contrib-eventing/internal/delivery"
	"github.com/platform-mesh/contrib-eventing/internal/transform"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func spec(sub *v1alpha1.Subscription) map[string]any {
	return (&Backend{Namespace: "contrib-eventing"}).triggerSpec("t", sub)
}

func TestTriggerSpec(t *testing.T) {
	retry := int32(3)
	sub := &v1alpha1.Subscription{Spec: v1alpha1.SubscriptionSpec{
		Filter:   v1alpha1.Filter{Types: []string{"a", "b"}},
		Sink:     v1alpha1.Sink{URI: "http://sink"},
		Delivery: &v1alpha1.Delivery{Retry: &retry},
	}}
	assert.Equal(t, map[string]any{
		"broker": "default",
		"filters": []any{map[string]any{"any": []any{
			map[string]any{"exact": map[string]any{"type": "a"}},
			map[string]any{"exact": map[string]any{"type": "b"}},
		}}},
		"subscriber": map[string]any{"uri": "http://sink"},
		"delivery": map[string]any{
			"retry":         int64(3),
			"backoffPolicy": "exponential",
			"backoffDelay":  "PT0.2S",
		},
	}, spec(sub))
}

func TestTriggerSpecBackoff(t *testing.T) {
	policy, delay := "linear", "PT1S"
	sub := &v1alpha1.Subscription{Spec: v1alpha1.SubscriptionSpec{
		Filter: v1alpha1.Filter{Types: []string{"a"}},
		Sink:   v1alpha1.Sink{URI: "http://sink"},
	}}
	// No delivery: the Trigger takes the Broker's.
	assert.NotContains(t, spec(sub), "delivery")

	// A delivery always has a backoff, the Subscription's or the default.
	sub.Spec.Delivery = &v1alpha1.Delivery{}
	assert.Equal(t, map[string]any{"backoffPolicy": "exponential", "backoffDelay": "PT0.2S"}, spec(sub)["delivery"])
	sub.Spec.Delivery = &v1alpha1.Delivery{BackoffPolicy: &policy, BackoffDelay: &delay}
	assert.Equal(t, map[string]any{"backoffPolicy": "linear", "backoffDelay": "PT1S"}, spec(sub)["delivery"])
}

func TestTriggerSpecDeadLetters(t *testing.T) {
	timeout := "PT10S"
	sub := &v1alpha1.Subscription{Spec: v1alpha1.SubscriptionSpec{
		Filter: v1alpha1.Filter{Types: []string{"a"}},
		Sink:   v1alpha1.Sink{URI: "http://sink"},
		Delivery: &v1alpha1.Delivery{
			Timeout:        &timeout,
			DeadLetterSink: &v1alpha1.Sink{URI: "http://dead-letters"},
		},
	}}
	assert.Equal(t, map[string]any{
		"backoffPolicy":  "exponential",
		"backoffDelay":   "PT0.2S",
		"timeout":        "PT10S",
		"deadLetterSink": map[string]any{"uri": "http://dead-letters"},
	}, spec(sub)["delivery"])
}

func TestEnsureBroker(t *testing.T) {
	ctx := context.Background()
	b := &Backend{Client: fake.NewClientBuilder().Build(), Namespace: "contrib-eventing"}

	require.NoError(t, b.ensureBroker(ctx))
	// A second call finds the Broker and leaves it alone.
	require.NoError(t, b.ensureBroker(ctx))
	br := &unstructured.Unstructured{}
	br.SetGroupVersionKind(brokerGVK)
	require.NoError(t, b.Client.Get(ctx, ctrlruntimeclient.ObjectKey{Namespace: "contrib-eventing", Name: BrokerName}, br))
}

func TestEnsureRejected(t *testing.T) {
	rejected := apierrors.NewBadRequest(`admission webhook "validation.webhook.eventing.knative.dev" denied the request: validation failed: invalid value: abc: spec.delivery.timeout`)
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c ctrlruntimeclient.WithWatch, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.CreateOption) error {
			if obj.GetObjectKind().GroupVersionKind() == triggerGVK {
				return rejected
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	b := &Backend{Client: c, Namespace: "contrib-eventing"}
	timeout := "abc"
	sub := &v1alpha1.Subscription{Spec: v1alpha1.SubscriptionSpec{
		Filter:   v1alpha1.Filter{Types: []string{"a"}},
		Sink:     v1alpha1.Sink{URI: "http://sink"},
		Delivery: &v1alpha1.Delivery{Timeout: &timeout},
	}}

	_, err := b.Ensure(context.Background(), "t", sub)
	require.ErrorIs(t, err, delivery.ErrInvalid)
	assert.Contains(t, err.Error(), "spec.delivery.timeout")
}

func TestTriggerSpecWithOrgs(t *testing.T) {
	sub := &v1alpha1.Subscription{Spec: v1alpha1.SubscriptionSpec{
		Filter: v1alpha1.Filter{Types: []string{"a"}, Orgs: []string{"acme"}},
		Sink:   v1alpha1.Sink{URI: "http://sink"},
	}}
	assert.Equal(t, []any{
		map[string]any{"any": []any{map[string]any{"exact": map[string]any{"type": "a"}}}},
		map[string]any{"any": []any{map[string]any{"exact": map[string]any{"pmorg": "acme"}}}},
	}, spec(sub)["filters"])
}

func transformed() *v1alpha1.Subscription {
	return &v1alpha1.Subscription{
		ObjectMeta: metav1.ObjectMeta{Name: "s"},
		Spec: v1alpha1.SubscriptionSpec{
			Filter:    v1alpha1.Filter{Types: []string{"a"}},
			Transform: &v1alpha1.Transform{JSONata: `{"type": "b"}`},
			Sink:      v1alpha1.Sink{URI: "http://sink"},
		},
	}
}

func TestTriggerSpecWithTransform(t *testing.T) {
	assert.Equal(t, map[string]any{"ref": map[string]any{
		"apiVersion": "eventing.knative.dev/v1alpha1",
		"kind":       "EventTransform",
		"name":       "t",
		"namespace":  "contrib-eventing",
	}}, spec(transformed())["subscriber"])
}

// setReady sets the EventTransform's Ready condition the way Knative would.
func setReady(t *testing.T, b *Backend, name, ready string) {
	t.Helper()
	ctx := context.Background()
	et := b.object(transformGVK, name)
	require.NoError(t, b.Client.Get(ctx, ctrlruntimeclient.ObjectKeyFromObject(et), et))
	require.NoError(t, unstructured.SetNestedField(et.Object, map[string]any{
		"observedGeneration": et.GetGeneration(),
		"conditions":         []any{map[string]any{"type": "Ready", "status": ready}},
	}, "status"))
	require.NoError(t, b.Client.Update(ctx, et))
}

func subscriber(t *testing.T, b *Backend, name string) map[string]any {
	t.Helper()
	tr := b.object(triggerGVK, name)
	require.NoError(t, b.Client.Get(context.Background(), ctrlruntimeclient.ObjectKeyFromObject(tr), tr))
	m, _, _ := unstructured.NestedMap(tr.Object, "spec", "subscriber")
	return m
}

func TestEnsureTransform(t *testing.T) {
	ctx := context.Background()
	b := &Backend{Client: fake.NewClientBuilder().Build(), Namespace: "contrib-eventing"}
	sub := transformed()

	// No Trigger until the transform is up.
	status, err := b.Ensure(ctx, "t", sub)
	require.NoError(t, err)
	assert.Equal(t, "TransformNotReady", status.Reason)
	tr := b.object(triggerGVK, "t")
	assert.True(t, apierrors.IsNotFound(b.Client.Get(ctx, ctrlruntimeclient.ObjectKeyFromObject(tr), tr)))

	et := b.object(transformGVK, "t")
	require.NoError(t, b.Client.Get(ctx, ctrlruntimeclient.ObjectKeyFromObject(et), et))
	assert.Equal(t, map[string]any{
		"jsonata": map[string]any{"expression": transform.Wrap(`{"type": "b"}`)},
		"sink":    map[string]any{"uri": "http://sink"},
		"reply":   map[string]any{"discard": true},
	}, et.Object["spec"])

	setReady(t, b, "t", "True")
	status, err = b.Ensure(ctx, "t", sub)
	require.NoError(t, err)
	assert.Equal(t, "TriggerNotReady", status.Reason)
	assert.Equal(t, "EventTransform", subscriber(t, b, "t")["ref"].(map[string]any)["kind"])

	// A transform that breaks later doesn't take the Trigger back: it already
	// delivers to the transform and is still updated.
	setReady(t, b, "t", "False")
	sub.Spec.Filter.Types = []string{"a", "x"}
	status, err = b.Ensure(ctx, "t", sub)
	require.NoError(t, err)
	assert.Equal(t, "TransformNotReady", status.Reason)
	require.NoError(t, b.Client.Get(ctx, ctrlruntimeclient.ObjectKeyFromObject(tr), tr))
	filters, _, _ := unstructured.NestedSlice(tr.Object, "spec", "filters")
	assert.Len(t, filters[0].(map[string]any)["any"], 2)

	// Without the transform the Trigger delivers to the sink and the
	// EventTransform goes.
	sub.Spec.Transform = nil
	_, err = b.Ensure(ctx, "t", sub)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"uri": "http://sink"}, subscriber(t, b, "t"))
	assert.True(t, apierrors.IsNotFound(b.Client.Get(ctx, ctrlruntimeclient.ObjectKeyFromObject(et), et)))
}

func TestAddTransformKeepsDelivery(t *testing.T) {
	ctx := context.Background()
	b := &Backend{Client: fake.NewClientBuilder().Build(), Namespace: "contrib-eventing"}
	sub := transformed()
	sub.Spec.Transform = nil
	_, err := b.Ensure(ctx, "t", sub)
	require.NoError(t, err)

	// The Trigger keeps delivering to the sink until the transform is up.
	sub.Spec.Transform = &v1alpha1.Transform{JSONata: `{"type": "b"}`}
	status, err := b.Ensure(ctx, "t", sub)
	require.NoError(t, err)
	assert.Equal(t, "TransformNotReady", status.Reason)
	assert.Equal(t, map[string]any{"uri": "http://sink"}, subscriber(t, b, "t"))

	setReady(t, b, "t", "True")
	_, err = b.Ensure(ctx, "t", sub)
	require.NoError(t, err)
	assert.Contains(t, subscriber(t, b, "t"), "ref")
}

func TestDeleteTransform(t *testing.T) {
	ctx := context.Background()
	b := &Backend{Client: fake.NewClientBuilder().Build(), Namespace: "contrib-eventing"}
	_, err := b.Ensure(ctx, "t", transformed())
	require.NoError(t, err)

	require.NoError(t, b.Delete(ctx, "t"))
	for _, gvk := range []schema.GroupVersionKind{triggerGVK, transformGVK} {
		o := b.object(gvk, "t")
		assert.True(t, apierrors.IsNotFound(b.Client.Get(ctx, ctrlruntimeclient.ObjectKeyFromObject(o), o)), gvk.Kind)
	}
}

// A cluster whose Knative has no EventTransform.
func noTransforms() ctrlruntimeclient.Client {
	noMatch := func(obj ctrlruntimeclient.Object) error {
		if obj.GetObjectKind().GroupVersionKind() == transformGVK {
			return &meta.NoKindMatchError{GroupKind: transformGVK.GroupKind(), SearchedVersions: []string{"v1alpha1"}}
		}
		return nil
	}
	return fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlruntimeclient.WithWatch, key ctrlruntimeclient.ObjectKey, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.GetOption) error {
			if err := noMatch(obj); err != nil {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Delete: func(ctx context.Context, c ctrlruntimeclient.WithWatch, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.DeleteOption) error {
			if err := noMatch(obj); err != nil {
				return err
			}
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()
}

func TestNoEventTransform(t *testing.T) {
	ctx := context.Background()
	b := &Backend{Client: noTransforms(), Namespace: "contrib-eventing"}

	_, err := b.Ensure(ctx, "t", transformed())
	require.ErrorIs(t, err, delivery.ErrInvalid)
	assert.Contains(t, err.Error(), "EventTransform")

	// Subscriptions without a transform and deleting work as before.
	sub := transformed()
	sub.Spec.Transform = nil
	_, err = b.Ensure(ctx, "t", sub)
	require.NoError(t, err)
	require.NoError(t, b.Delete(ctx, "t"))
}

func TestTransformReadiness(t *testing.T) {
	et := func(generation, observed int64, conditions ...any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{
			"observedGeneration": observed,
			"conditions":         conditions,
		}}}
		u.SetGeneration(generation)
		return u
	}
	ready := map[string]any{"type": "Ready", "status": "True"}
	broken := map[string]any{"type": "Ready", "status": "False", "reason": "JsonataDeploymentUnavailable", "message": "Expected replicas: 2, available: 1"}

	assert.True(t, transformReadiness(et(2, 2, ready)).Ready)
	// The old spec was ready; the new one isn't seen yet.
	assert.Equal(t, delivery.Status{Reason: "TransformNotReady", Message: "waiting for Knative to set up the transform"},
		transformReadiness(et(3, 2, ready)))
	assert.Equal(t, delivery.Status{Reason: "TransformNotReady", Message: "JsonataDeploymentUnavailable: Expected replicas: 2, available: 1"},
		transformReadiness(et(2, 2, broken)))
	assert.False(t, transformReadiness(et(1, 1)).Ready)
}
