/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package guard

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-mesh/contrib-eventing/api/v1alpha1"
	"github.com/platform-mesh/contrib-eventing/internal/delivery"
	"go.platform-mesh.io/golang-commons/logger/testlogger"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	toolscache "k8s.io/client-go/tools/cache"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// fakeKCP stands in for the endpoint slice and the shards. It can hang, fail
// and report not synced.
type fakeKCP struct {
	mu        sync.Mutex
	urls      []string
	sliceErr  error
	hangSlice bool
	reads     int
	// failStart makes a shard's watch fail to start. hangStart makes it
	// hang, ignoring its context like a client without a timeout, until
	// release is closed.
	failStart, hangStart map[string]bool
	release              chan struct{}
	starts               map[string]int
	shards               map[string]*fakeShard
}

// fakeShard is one shard's watch and what the shard itself lists. Events
// sent through h reach both, like a healthy watch; onServer changes only what
// the shard lists, like a watch that is stuck.
type fakeShard struct {
	ctx    context.Context
	h      toolscache.ResourceEventHandler
	synced atomic.Bool
	// checkErr fails its checks; hangCheck makes them wait for their
	// context.
	checkErr  atomic.Pointer[error]
	hangCheck atomic.Bool
	lists     atomic.Int32

	mu      sync.Mutex
	objects map[string]string
}

// server is a handler that records on the fake shard what it forwards to
// the watch.
type server struct {
	s     *fakeShard
	watch toolscache.ResourceEventHandler
}

func (h server) OnAdd(o any, initial bool) { h.s.onServer(o, false); h.watch.OnAdd(o, initial) }
func (h server) OnUpdate(old, o any)       { h.s.onServer(o, false); h.watch.OnUpdate(old, o) }
func (h server) OnDelete(o any)            { h.s.onServer(o, true); h.watch.OnDelete(o) }

// onServer changes what the shard lists, without the watch seeing it.
func (s *fakeShard) onServer(o any, deleted bool) {
	name, sub, ok := nameOf(o)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if deleted {
		delete(s.objects, name)
		return
	}
	s.objects[name] = sub.ResourceVersion
}

func newFakeKCP(urls ...string) *fakeKCP {
	return &fakeKCP{
		urls: urls, failStart: map[string]bool{}, hangStart: map[string]bool{},
		release: make(chan struct{}), starts: map[string]int{}, shards: map[string]*fakeShard{},
	}
}

func (f *fakeKCP) readSlice(ctx context.Context) ([]string, error) {
	f.mu.Lock()
	f.reads++
	hang, urls, err := f.hangSlice, append([]string(nil), f.urls...), f.sliceErr
	f.mu.Unlock()
	if hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return urls, err
}

func (f *fakeKCP) startShard(ctx context.Context, url string, h toolscache.ResourceEventHandler) (shardWatch, error) {
	f.mu.Lock()
	f.starts[url]++
	fail, hang := f.failStart[url], f.hangStart[url]
	f.mu.Unlock()
	if hang {
		<-f.release
	}
	if fail {
		return shardWatch{}, errors.New("forbidden")
	}
	s := &fakeShard{ctx: ctx, objects: map[string]string{}}
	s.h = server{s: s, watch: h}
	f.mu.Lock()
	f.shards[url] = s
	f.mu.Unlock()
	return shardWatch{synced: s.synced.Load, list: s.list}, nil
}

func (s *fakeShard) list(ctx context.Context) (map[string]string, error) {
	s.lists.Add(1)
	if s.hangCheck.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := s.checkErr.Load(); err != nil {
		return nil, *err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(s.objects))
	for k, v := range s.objects {
		out[k] = v
	}
	return out, nil
}

func (s *fakeShard) fail(err error) { s.checkErr.Store(&err) }

func (f *fakeKCP) shard(t *testing.T, url string) *fakeShard {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.shards[url]
	require.True(t, ok, "no watch of %s", url)
	return s
}

func (f *fakeKCP) startsOf(url string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts[url]
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestRules(f *fakeKCP) (*Rules, *clock) {
	c := &clock{t: time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)}
	return &Rules{
		Timeout: 50 * time.Millisecond, Grace: 2 * time.Minute,
		Log:       testlogger.New().HideLogOutput().Logger,
		readSlice: f.readSlice, startShard: f.startShard, now: c.now,
	}, c
}

// syncedRules is a Rules watching the shards of f, all of them loaded.
func syncedRules(t *testing.T, f *fakeKCP) (*Rules, *clock) {
	t.Helper()
	r, c := newTestRules(f)
	require.NoError(t, r.syncShards(context.Background()))
	for _, url := range f.urls {
		f.shard(t, url).synced.Store(true)
	}
	require.True(t, r.HasSynced())
	return r, c
}

func sub(cluster, name string) *v1alpha1.Subscription {
	s := subscription("acme")
	s.Name = name
	s.Annotations = map[string]string{clusterAnnotation: cluster}
	s.Spec.Sink.URI = "https://sink.example"
	return s
}

// Ready only with at least one shard, every shard watched and loaded.
func TestRulesSynced(t *testing.T) {
	f := newFakeKCP()
	r, c := newTestRules(f)
	assert.False(t, r.HasSynced(), "nothing read")

	require.ErrorIs(t, r.syncShards(context.Background()), errNoShards)
	assert.False(t, r.HasSynced(), "a slice that names no shard is no proof that there are no Subscriptions")

	f.urls = []string{"https://shard-1", "https://shard-2"}
	require.NoError(t, r.syncShards(context.Background()))
	assert.False(t, r.HasSynced(), "the shards are still loading")
	f.shard(t, "https://shard-1").synced.Store(true)
	assert.False(t, r.HasSynced(), "one shard is still loading")
	f.shard(t, "https://shard-2").synced.Store(true)
	assert.True(t, r.HasSynced())

	f.urls = nil
	require.ErrorIs(t, r.syncShards(context.Background()), errNoShards)
	assert.True(t, r.HasSynced(), "the shards keep their rules for the grace period")
	c.add(2 * time.Minute)
	require.ErrorIs(t, r.syncShards(context.Background()), errNoShards)
	assert.False(t, r.HasSynced(), "the slice lost every shard")

	f.urls = []string{"https://shard-1"}
	require.NoError(t, r.syncShards(context.Background()))
	assert.False(t, r.HasSynced(), "having loaded once doesn't count for new watches")
}

// A read of the slice that hangs is given up on, and changes nothing.
func TestRulesSliceHangs(t *testing.T) {
	f := newFakeKCP("https://shard-1")
	r, _ := syncedRules(t, f)

	f.hangSlice = true
	start := time.Now()
	require.Error(t, r.syncShards(context.Background()))
	assert.Less(t, time.Since(start), 2*time.Second, "the timeout ends the read")
	assert.True(t, r.HasSynced(), "the watched shard doesn't depend on the slice")

	f.hangSlice, f.sliceErr = false, errors.New("500")
	require.Error(t, r.syncShards(context.Background()))
	assert.True(t, r.HasSynced())
}

// A shard whose watch doesn't start keeps the guard unready next to healthy
// shards. A start that hangs past the timeout is given up on, and not started
// again while it still runs; once it returns, the next try works.
func TestRulesShardDoesNotStart(t *testing.T) {
	f := newFakeKCP("https://shard-1", "https://shard-2", "https://shard-3")
	f.hangStart["https://shard-2"] = true
	f.failStart["https://shard-3"] = true
	r, _ := newTestRules(f)
	start := time.Now()
	err := r.syncShards(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "shard-2")
	assert.Contains(t, err.Error(), "shard-3")
	assert.Less(t, time.Since(start), 2*time.Second)
	f.shard(t, "https://shard-1").synced.Store(true)
	assert.False(t, r.HasSynced(), "two of three shards aren't watched")

	f.mu.Lock()
	f.failStart["https://shard-3"] = false
	f.mu.Unlock()
	err = r.syncShards(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hasn't finished")
	assert.Equal(t, 1, f.startsOf("https://shard-2"), "no second start while the first hangs")
	f.shard(t, "https://shard-3").synced.Store(true)
	assert.False(t, r.HasSynced())

	f.mu.Lock()
	f.hangStart["https://shard-2"] = false
	f.mu.Unlock()
	close(f.release)
	require.Eventually(t, func() bool { return r.syncShards(context.Background()) == nil }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, 2, f.startsOf("https://shard-2"))
	f.shard(t, "https://shard-2").synced.Store(true)
	assert.True(t, r.HasSynced())
}

// A start that returns after the guard gave up on it changes nothing: its
// shard isn't the guard's any more.
func TestRulesLateStart(t *testing.T) {
	f := newFakeKCP("https://shard-1")
	f.hangStart["https://shard-1"] = true
	r, _ := newTestRules(f)
	require.Error(t, r.syncShards(context.Background()))
	close(f.release)
	require.Eventually(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.shards["https://shard-1"] != nil
	}, 5*time.Second, time.Millisecond)
	late := f.shard(t, "https://shard-1")
	assert.Error(t, late.ctx.Err(), "its context was cancelled")
	late.h.OnAdd(sub("c1", "a"), true)
	_, ok := r.Get(delivery.Name("c1", "a"))
	assert.False(t, ok)
	assert.False(t, r.HasSynced())
}

// A shard that refuses, throttles or hangs, as while kcp restarts: the guard
// keeps its rules and stays ready however long it takes, but after three
// missed checks it is unsure of its rules, also of those from other shards: a
// workspace may have moved to the one that doesn't answer.
func TestRulesShardStopsAnswering(t *testing.T) {
	f := newFakeKCP("https://shard-1", "https://shard-2")
	r, c := syncedRules(t, f)
	s := f.shard(t, "https://shard-1")
	s.h.OnAdd(sub("c1", "a"), true)
	f.shard(t, "https://shard-2").h.OnAdd(sub("c2", "b"), true)
	round := func() {
		tick(r, c)
		require.NoError(t, r.syncShards(context.Background()))
	}

	s.fail(errors.New("connection refused"))
	round()
	round()
	assert.False(t, get(t, r, "c1", "a").Unsure, "two missed checks")
	round()
	assert.True(t, get(t, r, "c1", "a").Unsure, "three missed checks")
	assert.True(t, get(t, r, "c2", "b").Unsure, "it may have moved")

	s.checkErr.Store(nil)
	s.hangCheck.Store(true)
	start := time.Now()
	c.add(24 * time.Hour)
	round()
	assert.Less(t, time.Since(start), 2*time.Second, "a hanging shard is given up on")
	assert.True(t, r.HasSynced(), "a day without kcp doesn't stop delivery")
	assert.True(t, get(t, r, "c1", "a").Unsure)

	s.hangCheck.Store(false)
	round()
	assert.False(t, get(t, r, "c1", "a").Unsure, "it answers again")
}

// get returns the rule of a Subscription, which must have one.
func get(t *testing.T, r *Rules, cluster, name string) Rule {
	t.Helper()
	rule, ok := r.Get(delivery.Name(cluster, name))
	require.True(t, ok, "no rule for %s/%s", cluster, name)
	return rule
}

func subAt(cluster, name, rv string, orgs ...string) *v1alpha1.Subscription {
	s := sub(cluster, name)
	s.ResourceVersion = rv
	if len(orgs) > 0 {
		s.Spec.Filter.Orgs = orgs
	}
	return s
}

// A watch that is stuck while its shard still answers: the shard narrowed a
// Subscription's orgs, the watch never delivered it. The second check that
// finds the same difference marks the watch. Its rules stay, Unsure, until
// another watch has loaded; nothing else stops meanwhile.
func TestRulesWatchStuck(t *testing.T) {
	f := newFakeKCP("https://shard-1", "https://shard-2")
	r, c := syncedRules(t, f)
	s := f.shard(t, "https://shard-1")
	s.h.OnAdd(subAt("c1", "a", "1", "acme", "globex"), true)
	s.h.OnAdd(subAt("c1", "same", "1"), true)
	f.shard(t, "https://shard-2").h.OnAdd(subAt("c2", "b", "7"), true)
	before := testutil.ToFloat64(watchRestarts)

	tick(r, c)
	tick(r, c)
	require.NoError(t, r.replaceStuck(context.Background()))
	require.NoError(t, r.syncShards(context.Background()))
	assert.Equal(t, 1, f.startsOf("https://shard-1"), "watch and list agree")

	s.onServer(subAt("c1", "a", "2", "acme"), false)
	tick(r, c)
	assert.False(t, get(t, r, "c1", "a").Unsure, "one difference may be a watch a moment behind")

	tick(r, c)
	require.NoError(t, r.syncShards(context.Background()))
	assert.True(t, get(t, r, "c1", "a").Unsure)
	assert.True(t, get(t, r, "c2", "b").Unsure, "it may have moved")
	assert.Equal(t, before+1, testutil.ToFloat64(watchRestarts))
	r.countNotLoaded()
	assert.InDelta(t, 1, testutil.ToFloat64(shardsNotLoaded), 0)

	// The new watch starts, but takes longer to load than one round waits.
	require.Error(t, r.replaceStuck(context.Background()))
	require.Error(t, r.replaceStuck(context.Background()))
	assert.Equal(t, 2, f.startsOf("https://shard-1"), "one new watch, not one per round")
	again := f.shard(t, "https://shard-1")
	require.NotSame(t, s, again)
	again.h.OnAdd(subAt("c1", "a", "2", "acme"), true)
	assert.True(t, r.HasSynced())
	assert.NoError(t, s.ctx.Err(), "the stuck watch stays until the new one has loaded")
	rule := get(t, r, "c1", "a")
	assert.Equal(t, map[string]bool{"acme": true}, rule.Orgs, "only what both watches allow")
	assert.Empty(t, rule.Fingerprint, "two versions match no Trigger")
	assert.True(t, get(t, r, "c1", "same").Unsure)
	tick(r, c)
	assert.Equal(t, before+1, testutil.ToFloat64(watchRestarts), "counted once")

	again.h.OnAdd(subAt("c1", "same", "1"), true)
	again.synced.Store(true)
	require.NoError(t, r.replaceStuck(context.Background()))
	assert.Error(t, s.ctx.Err(), "the stuck watch is stopped")
	rule = get(t, r, "c1", "a")
	assert.False(t, rule.Unsure)
	assert.Equal(t, map[string]bool{"acme": true}, rule.Orgs)
	assert.NotEmpty(t, rule.Fingerprint)
	assert.False(t, get(t, r, "c1", "same").Unsure)
	r.countNotLoaded()
	assert.InDelta(t, 0, testutil.ToFloat64(shardsNotLoaded), 0)

	s.h.OnUpdate(nil, subAt("c1", "a", "1", "acme", "globex"))
	assert.Equal(t, map[string]bool{"acme": true}, get(t, r, "c1", "a").Orgs, "a late event of the old watch changes nothing")
}

// kcp goes away while a watch is stuck: the new one doesn't start, the
// endpoint slice can't be read, and the old rules stay, Unsure. Once kcp is
// back, the watch is replaced.
func TestRulesWatchStuckAndDown(t *testing.T) {
	f := newFakeKCP("https://shard-1")
	r, c := syncedRules(t, f)
	s := f.shard(t, "https://shard-1")
	stick(t, r, c, s)
	f.mu.Lock()
	f.failStart["https://shard-1"], f.sliceErr = true, errors.New("connection refused")
	f.mu.Unlock()
	for range 3 {
		require.Error(t, r.replaceStuck(context.Background()))
		require.Error(t, r.syncShards(context.Background()))
	}
	assert.True(t, r.HasSynced())
	assert.True(t, get(t, r, "c1", "stuck").Unsure)
	assert.NoError(t, s.ctx.Err())

	f.mu.Lock()
	f.failStart["https://shard-1"], f.sliceErr = false, nil
	f.mu.Unlock()
	require.Error(t, r.replaceStuck(context.Background()), "still loading")
	n := f.shard(t, "https://shard-1")
	n.synced.Store(true)
	require.NoError(t, r.replaceStuck(context.Background()))
	require.NoError(t, r.syncShards(context.Background()))
	_, ok := r.Get(delivery.Name("c1", "stuck"))
	assert.False(t, ok, "the new watch has no such Subscription")
	n.h.OnAdd(subAt("c1", "new", "1"), false)
	assert.False(t, get(t, r, "c1", "new").Unsure)
}

// stick makes s's watch stuck, on the Subscription c1/stuck.
func stick(t *testing.T, r *Rules, c *clock, s *fakeShard) {
	t.Helper()
	s.h.OnAdd(subAt("c1", "stuck", "1"), true)
	s.onServer(subAt("c1", "stuck", "2"), false)
	before := testutil.ToFloat64(watchRestarts)
	tick(r, c)
	tick(r, c)
	require.Equal(t, before+1, testutil.ToFloat64(watchRestarts))
}

// A shard gone from the slice takes a watch that would replace a stuck one
// along.
func TestRulesShardGoneWhileReplacing(t *testing.T) {
	f := newFakeKCP("https://shard-1", "https://shard-2")
	r, c := syncedRules(t, f)
	s := f.shard(t, "https://shard-1")
	stick(t, r, c, s)
	require.Error(t, r.replaceStuck(context.Background()))
	n := f.shard(t, "https://shard-1")
	n.h.OnAdd(subAt("c1", "stuck", "2"), true)

	f.urls = []string{"https://shard-2"}
	require.NoError(t, r.syncShards(context.Background()))
	c.add(2 * time.Minute)
	require.NoError(t, r.syncShards(context.Background()))
	assert.Error(t, s.ctx.Err())
	assert.Error(t, n.ctx.Err())
	_, ok := r.Get(delivery.Name("c1", "stuck"))
	assert.False(t, ok)
	n.synced.Store(true)
	assert.False(t, r.promote("https://shard-1"))
}

// A Subscription that was going away on a stuck watch, while another shard
// still has a stale copy: what the new watch says counts from then on.
func TestRulesGoingAwayWhileReplacing(t *testing.T) {
	for _, madeAgain := range []bool{true, false} {
		f := newFakeKCP("https://shard-1", "https://shard-2")
		r, c := syncedRules(t, f)
		s := f.shard(t, "https://shard-1")
		f.shard(t, "https://shard-2").h.OnAdd(subAt("c1", "a", "1"), true)
		going := subAt("c1", "a", "2")
		now := metav1.Now()
		going.DeletionTimestamp = &now
		s.h.OnUpdate(nil, going)
		stick(t, r, c, s)
		require.Error(t, r.replaceStuck(context.Background()))
		n := f.shard(t, "https://shard-1")
		if madeAgain {
			n.h.OnAdd(subAt("c1", "a", "3"), true)
		}
		n.synced.Store(true)
		require.NoError(t, r.replaceStuck(context.Background()))
		_, ok := r.Get(delivery.Name("c1", "a"))
		assert.Equal(t, madeAgain, ok)
		n.h.OnAdd(subAt("c1", "a", "4"), false)
		_, ok = r.Get(delivery.Name("c1", "a"))
		assert.True(t, ok, "made again")
	}
}

// A new shard that is still loading, or doesn't start, stops only the
// Subscriptions the guard doesn't know. A Subscription may have moved there,
// so the others are Unsure until its watch runs.
func TestRulesNewShard(t *testing.T) {
	f := newFakeKCP("https://shard-1")
	r, _ := syncedRules(t, f)
	f.shard(t, "https://shard-1").h.OnAdd(sub("c1", "a"), true)
	f.urls = []string{"https://shard-1", "https://shard-2"}
	f.failStart["https://shard-2"] = true
	require.Error(t, r.syncShards(context.Background()))
	assert.True(t, r.HasSynced())
	assert.True(t, get(t, r, "c1", "a").Unsure)
	r.countNotLoaded()
	assert.InDelta(t, 1, testutil.ToFloat64(shardsNotLoaded), 0)

	f.failStart["https://shard-2"] = false
	require.NoError(t, r.syncShards(context.Background()))
	assert.True(t, r.HasSynced())
	assert.True(t, get(t, r, "c1", "a").Unsure, "it is still loading, and may have a newer copy")
	_, ok := r.Get(delivery.Name("c2", "b"))
	assert.False(t, ok)
	f.shard(t, "https://shard-2").synced.Store(true)
	assert.False(t, get(t, r, "c1", "a").Unsure)
}

// A watch that doesn't load, first or as a replacement, is started again every
// two minutes, never more than one next to it, and the first that loads counts.
func TestRulesWatchNeverLoads(t *testing.T) {
	f := newFakeKCP("https://shard-1")
	r, c := newTestRules(f)
	require.NoError(t, r.syncShards(context.Background()))
	first := f.shard(t, "https://shard-1")
	for range 11 {
		tick(r, c)
		require.NoError(t, r.replaceStuck(context.Background()))
	}
	assert.Equal(t, 1, f.startsOf("https://shard-1"), "it has two minutes")
	tick(r, c)
	require.Error(t, r.replaceStuck(context.Background()))
	second := f.shard(t, "https://shard-1")
	assert.Equal(t, 2, f.startsOf("https://shard-1"))
	for range 12 {
		tick(r, c)
		require.Error(t, r.replaceStuck(context.Background()))
	}
	assert.Equal(t, 3, f.startsOf("https://shard-1"))
	assert.Error(t, second.ctx.Err(), "the replacement that didn't load is stopped")
	assert.NoError(t, first.ctx.Err())
	r.countNotLoaded()
	assert.InDelta(t, 0, testutil.ToFloat64(synced), 0)

	f.shard(t, "https://shard-1").synced.Store(true)
	require.NoError(t, r.replaceStuck(context.Background()))
	require.NoError(t, r.syncShards(context.Background()))
	assert.True(t, r.HasSynced())
	assert.Error(t, first.ctx.Err())
	r.countNotLoaded()
	assert.InDelta(t, 1, testutil.ToFloat64(synced), 0)
}

// A watch that loads after its two minutes is kept, and the one started to
// replace it is stopped: a shard that always takes that long isn't listed anew
// forever.
func TestRulesWatchLoadsLate(t *testing.T) {
	f := newFakeKCP("https://shard-1")
	r, c := newTestRules(f)
	require.NoError(t, r.syncShards(context.Background()))
	first := f.shard(t, "https://shard-1")
	for range 12 {
		tick(r, c)
	}
	require.Error(t, r.replaceStuck(context.Background()))
	second := f.shard(t, "https://shard-1")
	require.NotSame(t, first, second)

	first.h.OnAdd(subAt("c1", "a", "1"), true)
	first.synced.Store(true)
	for range 30 {
		tick(r, c)
		require.NoError(t, r.replaceStuck(context.Background()))
		require.NoError(t, r.syncShards(context.Background()))
	}
	assert.True(t, r.HasSynced())
	assert.False(t, get(t, r, "c1", "a").Unsure)
	assert.Equal(t, 2, f.startsOf("https://shard-1"))
	assert.NoError(t, first.ctx.Err())
	assert.Error(t, second.ctx.Err())
}

// A shard that reported a Subscription going away leaves the slice and comes
// back with the Subscription made again: it gets events again. Meanwhile the
// other shard's stale copy lets nothing through.
func TestRulesGoingAwayShardReturns(t *testing.T) {
	f := newFakeKCP("https://shard-1", "https://shard-2")
	r, c := syncedRules(t, f)
	f.shard(t, "https://shard-2").h.OnAdd(subAt("c1", "a", "1"), true)
	going := subAt("c1", "a", "2")
	now := metav1.Now()
	going.DeletionTimestamp = &now
	f.shard(t, "https://shard-1").h.OnUpdate(nil, going)
	f.urls = []string{"https://shard-2"}
	require.NoError(t, r.syncShards(context.Background()))
	c.add(2 * time.Minute)
	require.NoError(t, r.syncShards(context.Background()))
	_, ok := r.Get(delivery.Name("c1", "a"))
	assert.False(t, ok, "the shard is gone, its word still counts")

	f.urls = []string{"https://shard-1", "https://shard-2"}
	require.NoError(t, r.syncShards(context.Background()))
	f.shard(t, "https://shard-1").h.OnAdd(subAt("c1", "a", "3"), true)
	_, ok = r.Get(delivery.Name("c1", "a"))
	assert.True(t, ok)
}

// While a stuck watch is replaced, its late events can't undo what the new one
// said, nor block what the new one has.
func TestRulesLateEventsWhileReplacing(t *testing.T) {
	f := newFakeKCP("https://shard-1", "https://shard-2")
	r, c := syncedRules(t, f)
	s := f.shard(t, "https://shard-1")
	old := s.h.(server).watch
	f.shard(t, "https://shard-2").h.OnAdd(subAt("c1", "a", "1"), true)
	f.shard(t, "https://shard-2").h.OnAdd(subAt("c1", "b", "1"), true)
	stick(t, r, c, s)
	require.Error(t, r.replaceStuck(context.Background()))
	n := f.shard(t, "https://shard-1")
	now := metav1.Now()

	going := subAt("c1", "a", "3")
	going.DeletionTimestamp = &now
	n.h.OnUpdate(nil, going)
	old.OnUpdate(nil, subAt("c1", "a", "2"))
	_, ok := r.Get(delivery.Name("c1", "a"))
	assert.False(t, ok, "the stuck watch still has it")

	goingB := subAt("c1", "b", "2")
	goingB.DeletionTimestamp = &now
	n.h.OnAdd(subAt("c1", "b", "3"), true)
	old.OnUpdate(nil, goingB)
	n.synced.Store(true)
	require.NoError(t, r.replaceStuck(context.Background()))
	_, ok = r.Get(delivery.Name("c1", "a"))
	assert.False(t, ok)
	_, ok = r.Get(delivery.Name("c1", "b"))
	assert.True(t, ok, "made again, which only the new watch saw")
}

// What isn't a stuck watch: a watch that catches up by the next check, a
// Subscription that keeps changing, and a watch that is still loading.
func TestRulesWatchNotStuck(t *testing.T) {
	f := newFakeKCP("https://shard-1")
	r, c := syncedRules(t, f)
	s := f.shard(t, "https://shard-1")
	watch := s.h.(server).watch
	s.h.OnAdd(subAt("c1", "a", "1"), true)

	s.onServer(subAt("c1", "a", "2"), false)
	tick(r, c)
	watch.OnUpdate(nil, subAt("c1", "a", "2"))
	tick(r, c)
	tick(r, c)
	assert.Equal(t, 1, f.startsOf("https://shard-1"), "the watch caught up")

	s.onServer(subAt("c1", "a", "3"), false)
	tick(r, c)
	s.onServer(subAt("c1", "a", "4"), false)
	tick(r, c)
	assert.Equal(t, 1, f.startsOf("https://shard-1"), "it changed between the checks")
	tick(r, c)
	assert.True(t, get(t, r, "c1", "a").Unsure, "unchanged for a check, still missed: stuck")

	f = newFakeKCP("https://shard-1")
	r, c = newTestRules(f)
	require.NoError(t, r.syncShards(context.Background()))
	loading := f.shard(t, "https://shard-1")
	loading.onServer(subAt("c1", "x", "9"), false)
	before := testutil.ToFloat64(watchRestarts)
	for range 3 {
		tick(r, c)
	}
	assert.Equal(t, before, testutil.ToFloat64(watchRestarts), "a watch still loading isn't compared")
	assert.Equal(t, int32(3), loading.lists.Load(), "but the shard is asked")
}

// A deletion the watch missed, and one it saw only as going away.
func TestRulesWatchMissedDelete(t *testing.T) {
	f := newFakeKCP("https://shard-1")
	r, c := syncedRules(t, f)
	s := f.shard(t, "https://shard-1")
	s.h.OnAdd(subAt("c1", "a", "1"), true)
	s.onServer(subAt("c1", "a", "1"), true)
	tick(r, c)
	assert.False(t, get(t, r, "c1", "a").Unsure)
	tick(r, c)
	assert.True(t, get(t, r, "c1", "a").Unsure, "deleted on the shard, so the watch is stuck")

	require.Error(t, r.replaceStuck(context.Background()), "still loading")
	s = f.shard(t, "https://shard-1")
	s.synced.Store(true)
	require.NoError(t, r.replaceStuck(context.Background()))
	_, ok := r.Get(delivery.Name("c1", "a"))
	assert.False(t, ok, "gone with the stuck watch")
	going := subAt("c1", "b", "5")
	now := metav1.Now()
	going.DeletionTimestamp = &now
	s.h.OnUpdate(nil, going)
	for range 3 {
		tick(r, c)
		require.NoError(t, r.replaceStuck(context.Background()))
	}
	assert.Equal(t, 2, f.startsOf("https://shard-1"), "going away is in both the list and the watch")
}

// Checks closer together than half an interval don't count as two: a watch
// a moment behind isn't stuck because two checks ran back to back.
func TestRulesWatchChecksTooSoon(t *testing.T) {
	f := newFakeKCP("https://shard-1")
	r, c := syncedRules(t, f)
	s := f.shard(t, "https://shard-1")
	s.h.OnAdd(subAt("c1", "a", "1"), true)
	s.onServer(subAt("c1", "a", "2"), false)
	tick(r, c)
	for range 4 {
		c.add(time.Second)
		r.checkShards(context.Background())
	}
	assert.False(t, get(t, r, "c1", "a").Unsure, "4 s later is too soon")
	c.add(time.Second)
	r.checkShards(context.Background())
	assert.True(t, get(t, r, "c1", "a").Unsure, "5 s after the first difference, still behind")
}

// A watch that keeps delivering is slow, not stuck: restarting it would only
// add load. A resync, which delivers what the watch has, isn't news; once
// nothing new arrives, the old difference counts.
func TestRulesWatchSlowNotStuck(t *testing.T) {
	f := newFakeKCP("https://shard-1")
	r, c := syncedRules(t, f)
	s := f.shard(t, "https://shard-1")
	watch := s.h.(server).watch
	s.h.OnAdd(subAt("c1", "a", "1"), true)
	s.onServer(subAt("c1", "a", "2"), false)
	for i := range 5 {
		tick(r, c)
		s.h.OnAdd(subAt("c1", fmt.Sprint("other", i), "1"), false)
		require.NoError(t, r.syncShards(context.Background()))
	}
	assert.False(t, get(t, r, "c1", "a").Unsure, "it keeps delivering")

	tick(r, c)
	watch.OnUpdate(nil, subAt("c1", "a", "1")) // resync
	tick(r, c)
	require.NoError(t, r.syncShards(context.Background()))
	assert.True(t, get(t, r, "c1", "a").Unsure, "only a resync since the last list: stuck")
}

// tick lets one check interval pass and checks the shards.
func tick(r *Rules, c *clock) {
	c.add(defaultEvery)
	r.checkShards(context.Background())
}

// listShard reads every page and gives up after listPages.
func TestListShard(t *testing.T) {
	c := &pagedReader{total: listPage*2 + 3}
	got, err := listShard(context.Background(), c)
	require.NoError(t, err)
	assert.Len(t, got, listPage*2+3)
	assert.Equal(t, "7", got[delivery.Name("c1", "s7")])
	assert.Equal(t, 3, c.calls)

	c = &pagedReader{total: listPage * (listPages + 1)}
	_, err = listShard(context.Background(), c)
	require.Error(t, err)
	assert.Equal(t, listPages, c.calls, "no more than listPages requests")

	c = &pagedReader{total: 10, err: errors.New("429")}
	_, err = listShard(context.Background(), c)
	assert.Error(t, err)
}

// pagedReader lists total Subscriptions in pages, as the API server does.
type pagedReader struct {
	ctrlruntimeclient.Reader
	total, calls int
	err          error
}

func (p *pagedReader) List(_ context.Context, list ctrlruntimeclient.ObjectList, opts ...ctrlruntimeclient.ListOption) error {
	p.calls++
	if p.err != nil {
		return p.err
	}
	o := (&ctrlruntimeclient.ListOptions{}).ApplyOptions(opts)
	from := 0
	if o.Continue != "" {
		from, _ = strconv.Atoi(o.Continue)
	}
	to := min(from+int(o.Limit), p.total)
	l := list.(*v1alpha1.SubscriptionList)
	for i := from; i < to; i++ {
		l.Items = append(l.Items, *subAt("c1", fmt.Sprint("s", i), fmt.Sprint(i)))
	}
	if to < p.total {
		l.Continue = strconv.Itoa(to)
	}
	return nil
}

// A shard gone from the slice keeps its rules for the grace period, then
// loses them; its watch stops, and a late event of it changes nothing. Back
// in the slice, it is watched anew.
func TestRulesShardGone(t *testing.T) {
	f := newFakeKCP("https://shard-1", "https://shard-2")
	r, c := syncedRules(t, f)
	s1 := f.shard(t, "https://shard-1")
	s1.h.OnAdd(sub("c1", "a"), true)
	name := delivery.Name("c1", "a")

	f.urls = []string{"https://shard-2"}
	require.NoError(t, r.syncShards(context.Background()))
	_, ok := r.Get(name)
	assert.True(t, ok, "missing once is not gone")
	assert.True(t, get(t, r, "c1", "a").Unsure, "its workspaces may be elsewhere now")

	c.add(2 * time.Minute)
	r.checkShards(context.Background())
	require.NoError(t, r.syncShards(context.Background()))
	_, ok = r.Get(name)
	assert.False(t, ok, "gone for the grace period takes its rules along")
	assert.Error(t, s1.ctx.Err(), "its watch stops")
	assert.True(t, r.HasSynced(), "the other shard is fine")

	s1.h.OnAdd(sub("c1", "a"), false)
	s1.h.OnUpdate(nil, sub("c1", "b"))
	_, ok = r.Get(name)
	assert.False(t, ok, "a stopped watch can't bring rules back")
	_, ok = r.Get(delivery.Name("c1", "b"))
	assert.False(t, ok)

	f.urls = []string{"https://shard-1", "https://shard-2"}
	require.NoError(t, r.syncShards(context.Background()))
	again := f.shard(t, "https://shard-1")
	assert.NotSame(t, s1, again)
	again.synced.Store(true)
	again.h.OnAdd(sub("c1", "a"), true)
	_, ok = r.Get(name)
	assert.True(t, ok)
	assert.True(t, r.HasSynced())
}

// A workspace that moves shards: both shards may have the Subscription for a
// while, in any order of events. While both do, only what both copies allow
// passes; the old shard's delete leaves the new copy.
func TestRulesWorkspaceMoves(t *testing.T) {
	f := newFakeKCP("https://shard-1", "https://shard-2")
	r, _ := syncedRules(t, f)
	s1, s2 := f.shard(t, "https://shard-1"), f.shard(t, "https://shard-2")
	name := delivery.Name("c1", "a")

	wide := sub("c1", "a")
	wide.Spec.Filter.Orgs = []string{"acme", "globex"}
	s1.h.OnAdd(wide, true)
	s2.h.OnAdd(sub("c1", "a"), true)
	s1.h.OnUpdate(nil, wide) // a late, stale update of the old shard
	rule, ok := r.Get(name)
	require.True(t, ok)
	assert.Equal(t, map[string]bool{"acme": true}, rule.Orgs, "the stale wider copy doesn't widen it")

	s1.h.OnDelete(toolscache.DeletedFinalStateUnknown{Obj: wide})
	rule, ok = r.Get(name)
	require.True(t, ok, "the old shard's delete doesn't remove the new shard's copy")
	assert.Equal(t, map[string]bool{"acme": true}, rule.Orgs)

	going := sub("c1", "a")
	now := metav1.Now()
	going.DeletionTimestamp = &now
	s2.h.OnUpdate(nil, going)
	_, ok = r.Get(name)
	assert.False(t, ok, "a Subscription that is going away gets nothing")
}

// A Subscription deleted on the shard it moved to, while the old shard still
// has a stale copy: the stale copy lets nothing through. Made again there, it
// gets events again.
func TestRulesDeletedWhileMoving(t *testing.T) {
	f := newFakeKCP("https://shard-1", "https://shard-2")
	r, _ := syncedRules(t, f)
	s1, s2 := f.shard(t, "https://shard-1"), f.shard(t, "https://shard-2")
	name := delivery.Name("c1", "a")
	s1.h.OnAdd(sub("c1", "a"), true)
	s2.h.OnAdd(sub("c1", "a"), true)

	going := sub("c1", "a")
	now := metav1.Now()
	going.DeletionTimestamp = &now
	s2.h.OnUpdate(nil, going)
	_, ok := r.Get(name)
	assert.False(t, ok, "going away on the new shard")
	s2.h.OnDelete(going)
	s1.h.OnUpdate(nil, sub("c1", "a")) // stale
	_, ok = r.Get(name)
	assert.False(t, ok, "the old shard's stale copy lets nothing through")

	s2.h.OnAdd(sub("c1", "a"), true)
	_, ok = r.Get(name)
	assert.True(t, ok, "made again on the new shard")

	s1.h.OnDelete(sub("c1", "a"))
	_, ok = r.Get(name)
	assert.True(t, ok)
}

// A slice that can't be read leaves the guard ready, but after three missed
// reads unsure: it wouldn't see shards come and go.
func TestRulesSliceUnreadable(t *testing.T) {
	f := newFakeKCP("https://shard-1")
	r, c := syncedRules(t, f)
	f.shard(t, "https://shard-1").h.OnAdd(sub("c1", "a"), true)
	f.sliceErr = errors.New("forbidden")
	for i := range 3 {
		assert.False(t, get(t, r, "c1", "a").Unsure, i)
		tick(r, c)
		require.Error(t, r.syncShards(context.Background()))
	}
	assert.True(t, get(t, r, "c1", "a").Unsure)
	c.add(time.Hour)
	assert.True(t, r.HasSynced())
	f.sliceErr = nil
	tick(r, c)
	require.NoError(t, r.syncShards(context.Background()))
	assert.False(t, get(t, r, "c1", "a").Unsure)
}

// Two copies that send to different places give no rule at all: the guard
// can't tell which is right, so it answers 503 until one is gone.
func TestRulesCopiesDisagree(t *testing.T) {
	f := newFakeKCP("https://shard-1", "https://shard-2")
	r, _ := syncedRules(t, f)
	other := sub("c1", "a")
	other.Spec.Sink.URI = "https://elsewhere.example"
	f.shard(t, "https://shard-1").h.OnAdd(sub("c1", "a"), true)
	f.shard(t, "https://shard-2").h.OnAdd(other, true)
	_, ok := r.Get(delivery.Name("c1", "a"))
	assert.False(t, ok)
}

func TestBoth(t *testing.T) {
	a := Rule{Orgs: nil, Types: map[string]bool{"t1": true, "t2": true}, Sources: map[string]bool{"s1": true}, Sink: "x"}
	b := Rule{Orgs: map[string]bool{"acme": true}, Types: map[string]bool{"t2": true}, Sources: nil, Sink: "x"}
	got, ok := both(a, b)
	require.True(t, ok)
	assert.Equal(t, map[string]bool{"acme": true}, got.Orgs, "nil is every org")
	assert.Equal(t, map[string]bool{"t2": true}, got.Types)
	assert.Equal(t, map[string]bool{"s1": true}, got.Sources, "nil is every source")
	got, ok = both(Rule{Types: map[string]bool{"t1": true}}, Rule{})
	require.True(t, ok)
	assert.Empty(t, got.Types, "nil types are none")
}

// Cancelling the guard's context stops every watch.
func TestRulesRunStops(t *testing.T) {
	f := newFakeKCP("https://shard-1")
	r, _ := newTestRules(f)
	r.Every = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { r.run(ctx); close(stopped) }()
	require.Eventually(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.shards["https://shard-1"] != nil && f.reads > 2
	}, 5*time.Second, time.Millisecond)
	s := f.shard(t, "https://shard-1")
	cancel()
	<-stopped
	assert.Error(t, s.ctx.Err())
	assert.False(t, r.HasSynced())
}

// 500 Subscriptions arriving while events are checked, the shards are checked
// and the slice is read.
func TestRulesLoad(t *testing.T) {
	f := newFakeKCP("https://shard-1")
	r, _ := syncedRules(t, f)
	s := f.shard(t, "https://shard-1")
	var wg sync.WaitGroup
	// A watch that replaces it halfway has the same Subscriptions.
	replaced := make(chan struct{})
	for i := range 500 {
		wg.Add(2)
		go func() { defer wg.Done(); s.h.OnAdd(sub("c1", fmt.Sprint("s", i)), true) }()
		go func() {
			defer wg.Done()
			_ = r.HasSynced()
			_, _ = r.Get(delivery.Name("c1", fmt.Sprint("s", i)))
			if i%50 == 0 {
				_ = r.syncShards(context.Background())
				r.checkShards(context.Background())
			}
		}()
	}
	go func() {
		defer close(replaced)
		r.mu.Lock()
		r.shards["https://shard-1"].stuck = true
		r.mu.Unlock()
		_ = r.replaceStuck(context.Background())
		n := f.shard(t, "https://shard-1")
		for i := range 500 {
			n.h.OnAdd(sub("c1", fmt.Sprint("s", i)), true)
		}
		n.synced.Store(true)
		for r.replaceStuck(context.Background()) != nil {
			time.Sleep(time.Millisecond)
		}
	}()
	wg.Wait()
	<-replaced
	for i := range 500 {
		_, ok := r.Get(delivery.Name("c1", fmt.Sprint("s", i)))
		require.True(t, ok, i)
	}
}

func TestRuleOf(t *testing.T) {
	rule := RuleOf(sub("c1", "s"))
	assert.Equal(t, map[string]bool{"acme": true}, rule.Orgs)
	assert.Nil(t, rule.Sources)

	f := newFakeKCP("https://shard-1")
	r, _ := syncedRules(t, f)
	h := f.shard(t, "https://shard-1").h
	h.OnAdd(&v1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "x"}}, true)
	_, ok := r.Get(delivery.Name("", "x"))
	assert.False(t, ok, "no workspace, no rule")
	h.OnAdd("not a Subscription", true)
}
