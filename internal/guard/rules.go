/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package guard

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/platform-mesh/contrib-eventing/api/v1alpha1"
	"github.com/platform-mesh/contrib-eventing/internal/delivery"
	"go.platform-mesh.io/golang-commons/logger"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	mcpcache "github.com/kcp-dev/multicluster-provider/pkg/cache"
	"github.com/kcp-dev/multicluster-provider/pkg/provider"
	kcpapisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
)

// clusterAnnotation names the workspace an object came from, through the
// virtual workspace of an export.
const clusterAnnotation = "kcp.io/cluster"

const (
	// defaultEvery is how often the endpoint slice is read and every shard
	// is checked.
	defaultEvery = 10 * time.Second
	// defaultTimeout bounds one read of the endpoint slice, one check of a
	// shard and the start of one shard's watch.
	defaultTimeout = 10 * time.Second
	// defaultGrace is how long a shard may be missing from the endpoint slice
	// before its rules are dropped.
	defaultGrace = 2 * time.Minute
	// loadTime is how long a watch may take to load before another one is
	// started.
	loadTime = 2 * time.Minute
	// contactChecks is how many checks may fail before the guard counts as
	// out of contact, and no longer trusts its rules alone.
	contactChecks = 3
)

// Rule is what one Subscription may get, read from the Subscription itself.
// The guard never reads the Triggers: it is the second check, and has to hold
// when the first one is wrong.
type Rule struct {
	// Orgs the Subscription may get. Nil is every org: today only platform
	// admins subscribe, and a platform admin Subscription without
	// filter.orgs gets every org.
	Orgs map[string]bool
	// Types it may get; nil is none.
	Types map[string]bool
	// Sources it may get; nil is every source.
	Sources map[string]bool
	// Sink and DeadLetterSink are where the guard sends what passes.
	Sink, DeadLetterSink string
	// Fingerprint is the delivery.Fingerprint of the Subscription, or empty
	// if the guard has two versions of it.
	Fingerprint string
	// Unsure is set by Rules.Get while the guard can't tell whether the
	// Subscription has changed since: the rule then counts only for events
	// that carry the same Fingerprint.
	Unsure bool
}

func set(values []string) map[string]bool {
	if len(values) == 0 {
		return nil
	}
	m := make(map[string]bool, len(values))
	for _, v := range values {
		m[v] = true
	}
	return m
}

// RuleOf turns a Subscription into its rule.
func RuleOf(sub *v1alpha1.Subscription) Rule {
	r := Rule{
		Orgs:    set(sub.Spec.Filter.Orgs),
		Types:   set(sub.Spec.Filter.Types),
		Sources: set(sub.Spec.Filter.Sources),
		Sink:    sub.Spec.Sink.URI,

		Fingerprint: delivery.Fingerprint(sub),
	}
	if d := sub.Spec.Delivery; d != nil && d.DeadLetterSink != nil {
		r.DeadLetterSink = d.DeadLetterSink.URI
	}
	return r
}

// intersect is what two filters both let through. allIfNil says whether a
// nil filter lets everything through (orgs, sources) or nothing (types).
func intersect(a, b map[string]bool, allIfNil bool) map[string]bool {
	if allIfNil {
		if a == nil {
			return b
		}
		if b == nil {
			return a
		}
	}
	m := map[string]bool{}
	for k := range a {
		if b[k] {
			m[k] = true
		}
	}
	return m
}

// both is what two copies of a rule both allow, or false if they send to
// different places.
func both(a, b Rule) (Rule, bool) {
	if a.Sink != b.Sink || a.DeadLetterSink != b.DeadLetterSink {
		return Rule{}, false
	}
	if a.Fingerprint != b.Fingerprint {
		a.Fingerprint = ""
	}
	return Rule{
		Orgs:    intersect(a.Orgs, b.Orgs, true),
		Types:   intersect(a.Types, b.Types, false),
		Sources: intersect(a.Sources, b.Sources, true),
		Sink:    a.Sink, DeadLetterSink: a.DeadLetterSink,
		Fingerprint: a.Fingerprint,
	}, true
}

// readSliceFunc returns the shard URLs of the endpoint slice.
type readSliceFunc func(ctx context.Context) ([]string, error)

// shardWatch is a started watch of one shard.
type shardWatch struct {
	// synced reports whether it has loaded what exists.
	synced func() bool
	// list asks the shard for all its Subscriptions, by delivery name with
	// their resourceVersion. It tells that the shard answers, and lets the
	// guard compare the list with what the watch delivered.
	list func(ctx context.Context) (map[string]string, error)
}

const (
	// listPage is the page size of a shard's list, and listPages the most
	// pages one list reads: at most 10,000 Subscriptions per shard.
	listPage  = 500
	listPages = 20
	// listQPS and listBurst limit the requests of a shard's lists. A whole
	// list fits in the burst, so it isn't held up past its timeout; the
	// defaults of client-go (5 per second, burst 10) would be.
	listQPS   = 20
	listBurst = 2 * listPages
)

// startShardFunc starts the watch of the Subscriptions on one shard. It runs
// until ctx is done and sends what it sees to h.
type startShardFunc func(ctx context.Context, url string, h toolscache.ResourceEventHandler) (shardWatch, error)

// Rules keeps the rules of all Subscriptions, by the name the controller
// gives their delivery (delivery.Name). Its zero value is empty and not
// synced.
//
// It is synced once it watches every shard the eventing export's endpoint slice
// names, at least one, and each of those has loaded its Subscriptions. Until
// then the guard answers 503 for every event. From then on it stays synced
// while it has a shard, also if kcp is down: nobody can change a Subscription
// then, and an unready guard loses every org's events.
//
// The guard may also be the only one cut off, though, while Subscriptions
// change. So while it is out of contact with any shard, Get marks all rules
// Unsure, as a workspace may have moved to that shard, and they
// count only for events whose Trigger carries the same version of the
// Subscription (delivery.Fingerprint); the controller, with its own connection,
// keeps that up to date. A watch that falls behind what its shard lists is
// replaced; until the new one has loaded, the old one's rules are Unsure too.
type Rules struct {
	// Config points at eventing's workspace, EndpointSlice is the eventing
	// export's APIExportEndpointSlice.
	Config        *rest.Config
	EndpointSlice string
	// Every is how often the endpoint slice is read and the shards are
	// checked. Zero is 10 s.
	Every time.Duration
	// Timeout bounds one read of the endpoint slice, one check of a shard
	// and the start of one shard's watch. Zero is 10 s.
	Timeout time.Duration
	// Grace is how long a shard may be missing from the endpoint slice before
	// its rules are dropped. Zero is 2 minutes.
	Grace time.Duration
	Log   *logger.Logger

	// readSlice and startShard are set by Start; tests set fakes.
	readSlice  readSliceFunc
	startShard startShardFunc
	// now is time.Now, for tests.
	now func() time.Time

	mu sync.RWMutex
	// rules by delivery name.
	rules map[string]*entry
	// shards by the URL of their virtual workspace.
	shards map[string]*shard
	// next are the watches that will replace a stuck one in shards once they
	// have loaded, by the same URL. Until then both have their copies of the
	// rules, and only what both allow passes.
	next map[string]*shard
	// loaded is set once every shard has loaded, and unset when the last
	// shard is gone.
	loaded atomic.Bool
	// starting are the URLs whose watch is still being started, also after
	// the guard gave up waiting for it.
	starting map[string]bool
	// sliceRead is set while the last read of the endpoint slice named at
	// least one shard and every one of them is watched.
	sliceRead bool
	// sliceReadAt is when the endpoint slice was last read, and urls what it
	// named.
	sliceReadAt time.Time
	urls        []string
}

// entry is what the shards say about one Subscription.
type entry struct {
	// copies has one copy of the rule per shard that has the Subscription:
	// while a workspace moves, two shards may.
	copies map[*shard]Rule
	// goneOn is the URL of the shard that reported the Subscription going
	// away while another shard still had a copy. Nothing passes for it until every
	// copy is gone, or that shard has it again. Subscriptions carry the
	// controller's finalizer, so a deletion shows as going away first.
	goneOn string
}

// shard is the watch of one shard. Its fields are guarded by Rules.mu.
type shard struct {
	url    string
	cancel context.CancelFunc
	// watch is zero until the watch has started.
	watch shardWatch
	// answered is when the shard last answered a check, or started.
	answered time.Time
	// missingSince is when the endpoint slice stopped naming the shard.
	missingSince time.Time
	// stuck is set when the watch fell behind the shard's list or didn't load
	// in time, until another one replaces it.
	stuck bool
	// late is set with stuck if it didn't load in time. If it loads after
	// all, it is as good as any.
	late bool
	// started is when the watch was started.
	started time.Time
	// seen has the resourceVersion of every Subscription the watch
	// delivered and still has, by delivery name.
	seen map[string]string
	// news counts what the watch delivered that changed seen: a resync of
	// what it has doesn't count.
	news uint64
	// last is the previous list to compare with. Nil until the watch has
	// synced.
	last *listed
}

// listed is one list of a shard, compared with its watch.
type listed struct {
	list  map[string]string
	drift map[string]bool
	at    time.Time
	// news is shard.news when the list was compared.
	news uint64
}

// drift returns the names on which a list and the watch disagree.
func drift(list, seen map[string]string) map[string]bool {
	d := map[string]bool{}
	for name, rv := range list {
		if got, ok := seen[name]; !ok || got != rv {
			d[name] = true
		}
	}
	for name := range seen {
		if _, ok := list[name]; !ok {
			d[name] = true
		}
	}
	return d
}

// behind compares a list with what the watch delivered (seen, news) and with
// the previous list. It reports the watch stuck if, since the previous list
// at least minAge ago, the watch delivered nothing new while some
// Subscription that didn't change between the two lists still differs from
// it. One difference is normal: the watch may be a moment behind the list. A
// watch that keeps delivering is alive, if slow, and isn't restarted, which
// would only add load. resourceVersions are only compared for equality, as
// kcp doesn't promise an order. It returns the list to compare the next one
// with.
func behind(last *listed, list, seen map[string]string, news uint64, at time.Time, minAge time.Duration) (string, bool, *listed) {
	if last != nil && at.Sub(last.at) < minAge {
		// Too soon to tell; the previous list stays the one to compare with.
		return "", false, last
	}
	now := &listed{list: list, drift: drift(list, seen), at: at, news: news}
	if last == nil || news != last.news {
		return "", false, now
	}
	for name := range now.drift {
		if !last.drift[name] {
			continue
		}
		rv, ok := list[name]
		before, okBefore := last.list[name]
		if ok == okBefore && rv == before {
			return name, true, now
		}
	}
	return "", false, now
}

// Start watches the Subscriptions on every shard the eventing export's
// endpoint slice names, until ctx is done.
//
// It doesn't use the apiexport provider: its aggregate informer counts as
// synced while no shard is watched yet, and the guard would be ready with no
// rules at all.
func (r *Rules) Start(ctx context.Context) error { // coverage-ignore
	scheme := runtime.NewScheme()
	utilruntime.Must(kcpapisv1alpha1.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
	// This client only reads the endpoint slice, so it can have a timeout;
	// the shards' watches can't.
	cfg := rest.CopyConfig(r.Config)
	cfg.Timeout = r.timeout()
	c, err := ctrlruntimeclient.New(cfg, ctrlruntimeclient.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	r.readSlice = func(ctx context.Context) ([]string, error) {
		slice := &kcpapisv1alpha1.APIExportEndpointSlice{}
		if err := c.Get(ctx, ctrlruntimeclient.ObjectKey{Name: r.EndpointSlice}, slice); err != nil {
			return nil, err
		}
		return provider.DefaultExtractURLsFromEndpointSlice(slice)
	}
	r.startShard = func(ctx context.Context, url string, h toolscache.ResourceEventHandler) (shardWatch, error) {
		return startShard(ctx, r.Config, url, scheme, r.timeout(), h)
	}
	r.run(ctx)
	return nil
}

// startShard starts a wildcard cache of the Subscriptions on the shard behind
// url. Everything but the watch itself has a timeout: looking up the API, and
// the checks.
func startShard(ctx context.Context, base *rest.Config, url string, scheme *runtime.Scheme, timeout time.Duration, h toolscache.ResourceEventHandler) (shardWatch, error) { // coverage-ignore
	cfg := rest.CopyConfig(base)
	cfg.Host = url
	// The cache and the API lookup go to every workspace on the shard, as
	// NewWildcardCache does.
	all := rest.CopyConfig(cfg)
	all.Host = strings.TrimSuffix(url, "/") + "/clusters/*"
	all.Timeout = timeout
	all.QPS, all.Burst = listQPS, listBurst
	hc, err := rest.HTTPClientFor(all)
	if err != nil {
		return shardWatch{}, err
	}
	mapper, err := apiutil.NewDynamicRESTMapper(all, hc)
	if err != nil {
		return shardWatch{}, err
	}
	checker, err := ctrlruntimeclient.New(all, ctrlruntimeclient.Options{Scheme: scheme, Mapper: mapper, HTTPClient: hc})
	if err != nil {
		return shardWatch{}, err
	}
	wc, err := mcpcache.NewWildcardCache(cfg, cache.Options{Scheme: scheme, Mapper: mapper})
	if err != nil {
		return shardWatch{}, err
	}
	inf, err := wc.GetInformer(ctx, &v1alpha1.Subscription{}, cache.BlockUntilSynced(false))
	if err != nil {
		return shardWatch{}, err
	}
	reg, err := inf.AddEventHandler(h)
	if err != nil {
		return shardWatch{}, err
	}
	go func() {
		// Start blocks until ctx is done. List and watch errors stay in the
		// informer, which retries; the checks tell whether the shard answers.
		_ = wc.Start(ctx)
	}()
	return shardWatch{
		synced: reg.HasSynced,
		list: func(ctx context.Context) (map[string]string, error) {
			return listShard(ctx, checker)
		},
	}, nil
}

// listShard lists every Subscription on a shard, page by page, up to
// listPages pages.
func listShard(ctx context.Context, c ctrlruntimeclient.Reader) (map[string]string, error) {
	out := map[string]string{}
	opts := []ctrlruntimeclient.ListOption{ctrlruntimeclient.Limit(listPage)}
	for range listPages {
		l := &v1alpha1.SubscriptionList{}
		if err := c.List(ctx, l, opts...); err != nil {
			return nil, err
		}
		for i := range l.Items {
			if name, sub, ok := nameOf(&l.Items[i]); ok {
				out[name] = sub.ResourceVersion
			}
		}
		if l.Continue == "" {
			return out, nil
		}
		opts = []ctrlruntimeclient.ListOption{ctrlruntimeclient.Limit(listPage), ctrlruntimeclient.Continue(l.Continue)}
	}
	return nil, fmt.Errorf("more than %d Subscriptions on the shard", listPage*listPages)
}

func (r *Rules) every() time.Duration   { return orDefault(r.Every, defaultEvery) }
func (r *Rules) timeout() time.Duration { return orDefault(r.Timeout, defaultTimeout) }
func (r *Rules) grace() time.Duration   { return orDefault(r.Grace, defaultGrace) }

// contact is how long ago kcp may have answered last for the guard to trust
// its rules alone.
func (r *Rules) contact() time.Duration { return contactChecks * r.every() }

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

func (r *Rules) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// run checks the shards and reads the endpoint slice every interval until
// ctx is done.
func (r *Rules) run(ctx context.Context) {
	defer r.stopShards()
	t := time.NewTicker(r.every())
	defer t.Stop()
	for {
		r.checkShards(ctx)
		if err := r.replaceStuck(ctx); err != nil {
			r.Log.Info().Err(err).Msg("a stuck watch isn't replaced yet")
		}
		if err := r.syncShards(ctx); err != nil {
			r.Log.Info().Err(err).Str("endpointSlice", r.EndpointSlice).Msg("not watching every shard")
		}
		r.countNotLoaded()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// checkShards lists the Subscriptions of every watched shard, all at once,
// and notes which answered. A shard that refuses, throttles or hangs fails
// the check; its watch would only retry quietly. A watch that stays behind
// the list, as a watch that is stuck while the shard still answers, is marked;
// replaceStuck starts another one.
func (r *Rules) checkShards(ctx context.Context) {
	r.mu.RLock()
	var shards []*shard
	for _, s := range r.shards {
		if s.watch.list != nil {
			shards = append(shards, s)
		}
	}
	r.mu.RUnlock()
	errs := make([]error, len(shards))
	stuckOn, late := make([]string, len(shards)), make([]bool, len(shards))
	var wg sync.WaitGroup
	for i, s := range shards {
		wg.Go(func() {
			checkCtx, cancel := context.WithTimeout(ctx, r.timeout())
			defer cancel()
			list, err := s.watch.list(checkCtx)
			if errs[i] = err; err != nil {
				return
			}
			now := r.clock()
			// Compare outside the write lock, so events aren't held up.
			r.mu.RLock()
			synced := r.current(s) && !s.stuck && s.watch.synced()
			seen, news, last := maps.Clone(s.seen), s.news, s.last
			r.mu.RUnlock()
			var (
				name  string
				stuck bool
				next  *listed
			)
			if synced {
				// Half an interval, so a slow list doesn't skip a tick.
				name, stuck, next = behind(last, list, seen, news, now, r.every()/2)
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			if !r.current(s) {
				return
			}
			s.answered = now
			shardAnswered.WithLabelValues(s.url).Set(float64(now.Unix()))
			switch {
			case !synced:
				// Still loading, or already known to be stuck.
				s.last = nil
				if !s.stuck && now.Sub(s.started) >= loadTime {
					late[i] = true
					s.stuck, s.late = true, true
					watchRestarts.Inc()
				}
			case s.news != news:
				// It delivered meanwhile; compare again next time.
			case stuck:
				stuckOn[i] = name
				s.stuck = true
				s.last = nil
				watchRestarts.Inc()
			default:
				s.last = next
			}
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			r.Log.Info().Err(err).Str("url", shards[i].url).Msg("shard didn't answer")
		}
		if stuckOn[i] != "" {
			r.Log.Info().Str("url", shards[i].url).Str("delivery", clip(stuckOn[i])).
				Msg("the watch fell behind the shard's list; starting another")
		}
		if late[i] {
			r.Log.Info().Str("url", shards[i].url).Msg("the watch didn't load in time; starting another")
		}
	}
}

// replaceStuck starts another watch for every shard whose watch is stuck, and
// puts it in the stuck one's place once it has loaded. Until then the guard
// keeps the stuck watch's rules, marked Unsure.
func (r *Rules) replaceStuck(ctx context.Context) error {
	r.mu.RLock()
	var urls []string
	for url, s := range r.shards {
		if s.stuck {
			urls = append(urls, url)
		}
	}
	r.mu.RUnlock()
	errs := make([]error, len(urls))
	var wg sync.WaitGroup
	for i, url := range urls {
		wg.Go(func() {
			r.mu.Lock()
			if s := r.shards[url]; s != nil && s.late && s.watch.synced != nil && s.watch.synced() {
				s.stuck, s.late = false, false
				if n := r.next[url]; n != nil {
					r.removeShard(n)
				}
				r.mu.Unlock()
				return
			}
			if n := r.next[url]; n != nil && !n.started.IsZero() && r.clock().Sub(n.started) >= loadTime &&
				(n.watch.synced == nil || !n.watch.synced()) {
				// It doesn't load either.
				r.removeShard(n)
				watchRestarts.Inc()
			}
			started, starting := r.next[url] != nil, r.starting[url]
			r.mu.Unlock()
			if !started {
				if starting {
					errs[i] = fmt.Errorf("shard %s: an earlier start of its watch hasn't finished", url)
					return
				}
				if err := r.watchShard(ctx, url, true); err != nil {
					errs[i] = fmt.Errorf("shard %s: %w", url, err)
					return
				}
			}
			// Usually it loads in a moment; otherwise the next round looks
			// again.
			if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, r.timeout(), true,
				func(context.Context) (bool, error) { return r.promote(url), nil }); err != nil {
				errs[i] = fmt.Errorf("shard %s: the new watch hasn't loaded yet", url)
				return
			}
			r.Log.Info().Str("url", url).Msg("replaced the stuck watch")
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// promote puts the loaded new watch of url in the stuck one's place, or
// reports false if it hasn't loaded.
func (r *Rules) promote(url string) bool {
	now := r.clock()
	r.mu.Lock()
	defer r.mu.Unlock()
	n, old := r.next[url], r.shards[url]
	if n == nil || old == nil || n.watch.synced == nil || !n.watch.synced() {
		return false
	}
	n.answered = now
	n.missingSince = old.missingSince
	old.cancel()
	delete(r.next, url)
	r.shards[url] = n
	for name, e := range r.rules {
		if _, ok := e.copies[n]; ok && e.goneOn == url {
			// The old watch reported it, and the new one has it.
			e.goneOn = ""
		}
		r.forget(old, name)
	}
	return true
}

// countNotLoaded reports whether the guard is synced, and the shards in the
// endpoint slice without a loaded, working watch.
func (r *Rules) countNotLoaded() {
	if r.HasSynced() {
		synced.Set(1)
	} else {
		synced.Set(0)
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := 0
	for _, url := range r.urls {
		if s := r.shards[url]; s == nil || s.stuck || s.watch.synced == nil || !s.watch.synced() {
			n++
		}
	}
	shardsNotLoaded.Set(float64(n))
}

var errNoShards = errors.New("the endpoint slice names no shard")

// syncShards starts a watch for every shard in the endpoint slice and stops
// the watches of shards that have been missing from it for the grace period.
// The guard isn't synced until the slice was read, named a shard, and every
// shard in it is watched. Afterwards the rules are Unsure while that isn't so.
func (r *Rules) syncShards(ctx context.Context) error {
	readCtx, cancel := context.WithTimeout(ctx, r.timeout())
	urls, err := r.readSlice(readCtx)
	cancel()
	if err != nil {
		// The shards watched so far stay watched and keep their rules:
		// their watches don't depend on the slice. Once the last read is too
		// old, the rules are Unsure: the guard wouldn't see shards come and
		// go.
		return fmt.Errorf("read endpoint slice: %w", err)
	}
	now := r.clock()
	r.mu.Lock()
	r.sliceReadAt, r.urls = now, urls
	sliceRead.Set(float64(now.Unix()))
	for url, s := range r.shards {
		switch {
		case slices.Contains(urls, url):
			s.missingSince = time.Time{}
		case s.missingSince.IsZero():
			s.missingSince = now
		case now.Sub(s.missingSince) >= r.grace():
			r.removeShard(s)
			if n := r.next[url]; n != nil {
				r.removeShard(n)
			}
			r.Log.Info().Str("url", url).Msg("shard gone from the endpoint slice")
		}
	}
	r.mu.Unlock()
	if len(urls) == 0 {
		r.setSliceRead(false)
		return errNoShards
	}
	// New shards start all at once, so shards that hang can't hold up the
	// checks of the others for long.
	var (
		errsMu  sync.Mutex
		errs    []error
		started []string
		wg      sync.WaitGroup
	)
	fail := func(err error) {
		errsMu.Lock()
		errs = append(errs, err)
		errsMu.Unlock()
	}
	for _, url := range urls {
		r.mu.RLock()
		_, watched := r.shards[url]
		starting := r.starting[url]
		r.mu.RUnlock()
		switch {
		case watched:
			continue
		case starting:
			// A start the guard gave up on still runs; no second one
			// meanwhile.
			fail(fmt.Errorf("shard %s: an earlier start of its watch hasn't finished", url))
			continue
		}
		wg.Go(func() {
			if err := r.watchShard(ctx, url, false); err != nil {
				fail(fmt.Errorf("shard %s: %w", url, err))
				return
			}
			errsMu.Lock()
			started = append(started, url)
			errsMu.Unlock()
		})
	}
	wg.Wait()
	for _, url := range started {
		r.Log.Info().Str("url", url).Msg("watching Subscriptions on a shard")
	}
	// Until the next try, the guard isn't sure of its rules: a workspace may
	// have moved to a shard it doesn't watch.
	r.setSliceRead(len(errs) == 0)
	return errors.Join(errs...)
}

func (r *Rules) setSliceRead(v bool) {
	r.mu.Lock()
	r.sliceRead = v
	r.mu.Unlock()
}

// startTries is how many request timeouts a watch start may take: looking up
// the API can take several requests.
const startTries = 3

// watchShard starts the watch of one shard, and gives up after startTries
// timeouts. With replace, it is the next watch of a shard whose watch is stuck.
// The shard is registered before its watch starts, so its first events find
// it; a watch that didn't start is removed again with what it sent.
func (r *Rules) watchShard(ctx context.Context, url string, replace bool) error {
	shardCtx, cancel := context.WithCancel(ctx)
	s := &shard{url: url, cancel: cancel, started: r.clock()}
	r.mu.Lock()
	if r.shards == nil {
		r.shards, r.next = map[string]*shard{}, map[string]*shard{}
	}
	if r.starting == nil {
		r.starting = map[string]bool{}
	}
	if replace {
		r.next[url] = s
	} else {
		r.shards[url] = s
	}
	r.starting[url] = true
	r.mu.Unlock()

	type result struct {
		watch shardWatch
		err   error
	}
	done := make(chan result, 1)
	go func() {
		w, err := r.startShard(shardCtx, url, r.handler(s))
		r.mu.Lock()
		delete(r.starting, url)
		r.mu.Unlock()
		done <- result{w, err}
	}()
	var res result
	select {
	case res = <-done:
	case <-time.After(startTries * r.timeout()):
		res.err = errors.New("the watch didn't start in time")
	case <-ctx.Done():
		res.err = ctx.Err()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if res.err != nil {
		r.removeShard(s)
		return res.err
	}
	s.watch = res.watch
	s.answered = r.clock()
	if !replace {
		shardAnswered.WithLabelValues(url).Set(float64(s.answered.Unix()))
	}
	return nil
}

func (r *Rules) handler(s *shard) toolscache.ResourceEventHandler {
	return toolscache.ResourceEventHandlerFuncs{
		AddFunc:    func(o any) { r.set(s, o) },
		UpdateFunc: func(_, o any) { r.set(s, o) },
		DeleteFunc: func(o any) { r.delete(s, o) },
	}
}

func (r *Rules) stopShards() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.next {
		r.removeShard(s)
	}
	for _, s := range r.shards {
		r.removeShard(s)
	}
	r.sliceRead = false
}

// removeShard stops a shard's watch and forgets its rules. r.mu is held. A
// handler of that watch that still runs afterwards finds its shard gone and
// changes nothing.
func (r *Rules) removeShard(s *shard) {
	s.cancel()
	if r.shards[s.url] == s {
		delete(r.shards, s.url)
		shardAnswered.DeleteLabelValues(s.url)
		if len(r.shards) == 0 {
			r.loaded.Store(false)
		}
	}
	if r.next[s.url] == s {
		delete(r.next, s.url)
	}
	for name := range r.rules {
		r.forget(s, name)
	}
}

// current reports whether s is a shard the guard watches, also if it will
// replace a stuck watch. r.mu is held.
func (r *Rules) current(s *shard) bool {
	return s != nil && (r.shards[s.url] == s || r.next[s.url] == s)
}

// HasSynced reports whether every shard the endpoint slice named was watched
// and had loaded its Subscriptions once, and the guard still has a shard. It
// stays true while kcp doesn't answer.
func (r *Rules) HasSynced() bool {
	now := r.clock()
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.shards) == 0 {
		return false
	}
	if r.loaded.Load() {
		return true
	}
	if !r.sliceRead || now.Sub(r.sliceReadAt) >= r.grace() {
		return false
	}
	for _, s := range r.shards {
		if s.watch.synced == nil || !s.watch.synced() {
			return false
		}
		if now.Sub(s.answered) >= r.grace() {
			return false
		}
	}
	// removeShard, which unsets it, holds the write lock.
	r.loaded.Store(true)
	return true
}

// unsure reports whether a Subscription may have changed without the guard
// seeing it: one it knows from one shard may have moved to another, so any shard
// that isn't in order counts for all. r.mu is held.
func (r *Rules) unsure() bool {
	now := r.clock()
	if !r.sliceRead || now.Sub(r.sliceReadAt) >= r.contact() {
		return true
	}
	for _, s := range r.shards {
		if s.stuck || !s.missingSince.IsZero() || s.watch.synced == nil || !s.watch.synced() ||
			now.Sub(s.answered) >= r.contact() {
			return true
		}
	}
	return false
}

// Get returns the rule of the delivery name. If two shards have the
// Subscription, as while its workspace moves, it is what both copies allow,
// and nothing if they send to different places or one shard said it is going
// away. The rule is Unsure while the guard is out of contact with the endpoint
// slice or any shard.
func (r *Rules) Get(name string) (Rule, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e := r.rules[name]
	if e == nil || e.goneOn != "" {
		return Rule{}, false
	}
	var (
		rule  Rule
		found bool
	)
	for _, copyOf := range e.copies {
		if !found {
			rule, found = copyOf, true
			continue
		}
		var ok bool
		if rule, ok = both(rule, copyOf); !ok {
			return Rule{}, false
		}
	}
	rule.Unsure = r.unsure()
	return rule, found
}

func nameOf(obj any) (string, *v1alpha1.Subscription, bool) {
	if t, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		obj = t.Obj
	}
	sub, ok := obj.(*v1alpha1.Subscription)
	if !ok {
		return "", nil, false
	}
	cluster := sub.GetAnnotations()[clusterAnnotation]
	if cluster == "" {
		return "", nil, false
	}
	return delivery.Name(cluster, sub.Name), sub, true
}

func (r *Rules) set(s *shard, obj any) {
	name, sub, ok := nameOf(obj)
	if !ok {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.current(s) {
		return
	}
	if s.seen == nil {
		s.seen = map[string]string{}
	}
	if rv, ok := s.seen[name]; !ok || rv != sub.ResourceVersion {
		s.seen[name] = sub.ResourceVersion
		s.news++
	}
	if !sub.DeletionTimestamp.IsZero() {
		// Going away: nothing more is delivered for it, also not by a stale
		// copy on another shard.
		r.forget(s, name)
		if e := r.rules[name]; e != nil {
			e.goneOn = s.url
		}
		return
	}
	if r.rules == nil {
		r.rules = map[string]*entry{}
	}
	e := r.rules[name]
	if e == nil {
		e = &entry{copies: map[*shard]Rule{}}
		r.rules[name] = e
	}
	if n := r.next[s.url]; e.goneOn == s.url && (n == nil || n == s) {
		// Made again where it went away. A stuck watch that is being replaced
		// can't say that.
		e.goneOn = ""
	}
	e.copies[s] = RuleOf(sub)
}

func (r *Rules) delete(s *shard, obj any) {
	name, _, ok := nameOf(obj)
	if !ok {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current(s) {
		if _, ok := s.seen[name]; ok {
			delete(s.seen, name)
			s.news++
		}
		r.forget(s, name)
	}
}

// forget drops the copy of a rule that came from s; another shard's copy
// stays, and so does a going-away mark. r.mu is held.
func (r *Rules) forget(s *shard, name string) {
	e := r.rules[name]
	if e == nil {
		return
	}
	delete(e.copies, s)
	if len(e.copies) == 0 {
		delete(r.rules, name)
	}
}
