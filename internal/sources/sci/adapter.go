/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

// Package sci publishes logins of SAP Cloud Identity Services (IAS), read from
// the SAP BTP audit log the IAS tenant writes to. IAS can't send events, and
// records show up in the audit log minutes late, so the adapter reads a time
// window again for a while and drops records it published already.
package sci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"

	"github.com/platform-mesh/contrib-eventing/internal/contract"
	"github.com/platform-mesh/contrib-eventing/internal/sci"
	"github.com/platform-mesh/contrib-eventing/internal/sources/openfga"
	"go.platform-mesh.io/golang-commons/logger"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// StateConfigMap holds how far the adapter got in the audit log.
	StateConfigMap = "eventing-sci-adapter-state"
	stateKey       = "state"

	// retention is how long the audit log keeps IAS records.
	retention = 90 * 24 * time.Hour
)

// Adapter reads the IAS logins in the audit log and sends one event per org
// the user has a role in.
type Adapter struct {
	AuditLog *sci.AuditLog
	// Category filters the audit log; empty reads every category.
	Category string
	Users    *sci.SCIM
	// UserAttribute is the IAS attribute that is the platform's user id.
	UserAttribute string
	FGA           *openfga.Client
	// SkipStores are OpenFGA stores that do not belong to an org.
	SkipStores []string
	Kube       ctrlruntimeclient.Client
	Namespace  string
	Publish    func(ctx context.Context, e cloudevents.Event) error
	Interval   time.Duration
	// Overlap is how far back every poll reads again, for records that show
	// up late. A login that shows up later is lost.
	Overlap time.Duration
	// MaxWindow is the most one poll reads, so a long pause is caught up bit
	// by bit.
	MaxWindow time.Duration
	Log       *logger.Logger

	// now can be replaced in tests.
	now func() time.Time
}

// state is stored as JSON in the state ConfigMap.
type state struct {
	// NotBefore is the first run. Older logins are not published.
	NotBefore time.Time `json:"notBefore"`
	// ReadUntil is the end of the last window that went out completely.
	ReadUntil time.Time `json:"readUntil"`
	// Seen are the published logins within the overlap: record id and time.
	Seen map[string]time.Time `json:"seen,omitempty"`
}

func (a *Adapter) Run(ctx context.Context) error {
	t := time.NewTicker(a.Interval)
	defer t.Stop()
	for {
		if err := a.poll(ctx); err != nil {
			a.Log.Error().Err(err).Msg("poll failed")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

func (a *Adapter) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

// poll reads the window from ReadUntil-Overlap to now and publishes its new
// logins. Only when all of them went out does the window move on; until then
// every poll reads it again. Logins that went out are kept in Seen even so, and
// a login that went out to only some orgs is sent again with the same event
// ids, which subscribers drop.
func (a *Adapter) poll(ctx context.Context) error {
	cm, st, err := a.loadState(ctx)
	if err != nil {
		return err
	}
	// The API takes whole seconds.
	now := a.clock().UTC().Truncate(time.Second)
	if cm.ResourceVersion == "" {
		return a.saveState(ctx, cm, state{NotBefore: now, ReadUntil: now})
	}
	if oldest := now.Add(-retention); st.ReadUntil.Before(oldest) {
		a.Log.Error().Time("from", st.ReadUntil).Time("to", oldest).Msg("the audit log no longer has records this old, logins in between are lost")
		st.ReadUntil = oldest
	}
	from := st.ReadUntil.Add(-a.Overlap)
	if from.Before(st.NotBefore) {
		from = st.NotBefore
	}
	to := st.ReadUntil.Add(a.MaxWindow)
	if to.After(now) {
		to = now
	}
	if !to.After(st.ReadUntil) {
		return nil
	}
	records, err := a.AuditLog.Records(ctx, from, to, a.Category)
	if err != nil {
		return err
	}
	var logins []sci.Login
	read := sets.New[string]()
	for _, r := range records {
		l, ok, err := sci.ParseLogin(r)
		if err != nil {
			return err
		}
		_, seen := st.Seen[l.RecordID]
		if ok && !seen && !read.Has(l.RecordID) && !l.Time.Before(st.NotBefore) {
			read.Insert(l.RecordID)
			logins = append(logins, l)
		}
	}
	slices.SortStableFunc(logins, func(x, y sci.Login) int { return x.Time.Compare(y.Time) })
	if len(logins) > 0 {
		stores, err := a.FGA.StoreIDs(ctx)
		if err != nil {
			return err
		}
		users := map[[2]string]resolved{}
		for i, l := range logins {
			if err := a.publishLogin(ctx, stores, users, l); err != nil {
				if i > 0 {
					st.remember(logins[:i], st.ReadUntil, a.Overlap)
					if serr := a.saveState(ctx, cm, st); serr != nil {
						err = errors.Join(err, serr)
					}
				}
				return err
			}
		}
	}

	st.remember(logins, to, a.Overlap)
	st.ReadUntil = to
	ev := a.Log.Info().Time("from", from).Time("to", to).Int("records", len(records)).Int("logins", len(logins))
	if len(logins) > 0 {
		ev = ev.Dur("newestLoginAge", now.Sub(logins[len(logins)-1].Time))
	}
	ev.Msg("read the audit log")
	return a.saveState(ctx, cm, st)
}

// remember adds the logins to Seen and drops the ones older than the overlap
// before until.
func (st *state) remember(logins []sci.Login, until time.Time, overlap time.Duration) {
	if st.Seen == nil {
		st.Seen = map[string]time.Time{}
	}
	for _, l := range logins {
		st.Seen[l.RecordID] = l.Time
	}
	for id, at := range st.Seen {
		if at.Before(until.Add(-overlap)) {
			delete(st.Seen, id)
		}
	}
}

// resolved is a user and their orgs, read once per poll.
type resolved struct {
	user contract.User
	orgs []string
}

// publishLogin sends the login to every org the user has a role in. The
// profile is read from SCIM in every poll; if that fails, the login waits for
// the next one.
func (a *Adapter) publishLogin(ctx context.Context, stores map[string]string, users map[[2]string]resolved, l sci.Login) error {
	key := [2]string{l.UserAttribute, l.UserValue}
	r, ok := users[key]
	if !ok {
		var err error
		if r, err = a.resolve(ctx, stores, l); err != nil {
			return err
		}
		users[key] = r
	}
	if r.user.ID == "" {
		a.Log.Warn().Str("record", l.RecordID).Msg("login without a usable user id, dropped")
		return nil
	}
	user, orgs := r.user, r.orgs
	if len(orgs) == 0 {
		a.Log.Info().Str("record", l.RecordID).Msg("login of a user without a role in any org, not published")
		return nil
	}
	for _, org := range orgs {
		e, err := contract.LoggedIn(org, user, "sci", l.RecordID, l.Time)
		if err != nil {
			return err
		}
		if err := a.Publish(ctx, e); err != nil {
			return err
		}
		a.Log.Info().Str("org", org).Str("type", e.Type()).Str("id", e.ID()).Msg("published")
	}
	return nil
}

func (a *Adapter) resolve(ctx context.Context, stores map[string]string, l sci.Login) (resolved, error) {
	var r resolved
	u, found, err := a.Users.User(ctx, l.UserAttribute, l.UserValue)
	if err != nil {
		return r, fmt.Errorf("reading the user of record %s: %w", l.RecordID, err)
	}
	switch {
	case found:
		r.user = contract.User{ID: u.Attribute(a.UserAttribute), Email: u.Email(), FirstName: u.Name.GivenName, LastName: u.Name.FamilyName}
	case l.UserAttribute == a.UserAttribute:
		// Gone from the directory by now, or never in it: the id alone.
		r.user.ID = l.UserValue
	}
	if r.user.ID == "" {
		return r, nil
	}
	r.orgs, err = openfga.UserOrgs(ctx, a.FGA, stores, a.SkipStores, r.user.ID)
	return r, err
}

// loadState fails on a broken state: starting over would skip the logins
// since. Deleting the ConfigMap starts over on purpose.
func (a *Adapter) loadState(ctx context.Context) (*corev1.ConfigMap, state, error) {
	cm := &corev1.ConfigMap{}
	var st state
	err := a.Kube.Get(ctx, ctrlruntimeclient.ObjectKey{Namespace: a.Namespace, Name: StateConfigMap}, cm)
	if apierrors.IsNotFound(err) {
		cm.Namespace, cm.Name = a.Namespace, StateConfigMap
		return cm, st, nil
	}
	if err != nil {
		return nil, st, err
	}
	if err := json.Unmarshal([]byte(cm.Data[stateKey]), &st); err != nil || st.ReadUntil.IsZero() {
		return nil, st, fmt.Errorf("ConfigMap %s/%s has no readable state, delete it to start over from now", a.Namespace, StateConfigMap)
	}
	return cm, st, nil
}

func (a *Adapter) saveState(ctx context.Context, cm *corev1.ConfigMap, st state) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	// Kubernetes limits a ConfigMap's data like a Secret's.
	if len(stateKey)+len(b) > corev1.MaxSecretSize {
		return fmt.Errorf("the state has %d logins within the overlap, %d bytes, more than ConfigMap %s/%s holds: shorten --overlap", len(st.Seen), len(b), a.Namespace, StateConfigMap)
	}
	cm.Data = map[string]string{stateKey: string(b)}
	if cm.ResourceVersion == "" {
		err = a.Kube.Create(ctx, cm)
	} else {
		err = a.Kube.Update(ctx, cm)
	}
	if err != nil {
		return fmt.Errorf("saving the state in ConfigMap %s/%s: %w", a.Namespace, StateConfigMap, err)
	}
	return nil
}
