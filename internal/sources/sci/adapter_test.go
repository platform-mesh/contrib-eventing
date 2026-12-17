/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package sci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-mesh/contrib-eventing/internal/contract"
	"github.com/platform-mesh/contrib-eventing/internal/sci"
	"github.com/platform-mesh/contrib-eventing/internal/sci/scitest"
	"github.com/platform-mesh/contrib-eventing/internal/sources/openfga"
	"go.platform-mesh.io/golang-commons/logger/testlogger"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	aliceUUID = "6f1c2b6e-0f4e-4d7a-9c3e-1b2a3c4d5e6f"
	bobUUID   = "1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed"
	goneUUID  = "00000000-0000-4000-8000-000000000000"
)

var t0 = time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)

// fakeFGA has a store per org and the users' roles in them.
type fakeFGA struct {
	mu     sync.Mutex
	stores map[string]string
	// roles: store id -> user -> role objects
	roles map[string]map[string][]string
}

func (f *fakeFGA) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/stores" {
		list := make([]map[string]string, 0, len(f.stores))
		for name, id := range f.stores {
			list = append(list, map[string]string{"id": id, "name": name})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"stores": list})
		return
	}
	store, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/stores/"), "/read")
	if !ok {
		http.NotFound(w, r)
		return
	}
	var req struct {
		TupleKey openfga.TupleKey `json:"tuple_key"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	var tuples []map[string]any
	for _, obj := range f.roles[store][req.TupleKey.User] {
		tuples = append(tuples, map[string]any{"key": openfga.TupleKey{User: req.TupleKey.User, Relation: "assignee", Object: obj}})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"tuples": tuples})
}

func role(cluster, account, name string) string {
	return "role:core_platform-mesh_io_account/" + cluster + "/" + account + "/" + name
}

type harness struct {
	audit *scitest.AuditLog
	scim  *scitest.SCIM
	fga   *fakeFGA
	kube  ctrlruntimeclient.Client
	key   string
	now   time.Time
	attr  string

	published []cloudevents.Event
	// failAfter makes Publish fail once this many events were accepted; -1 never.
	failAfter int
}

// newHarness: alice has roles in acme and beta, bob only in acme, under their
// emails. The first poll is at t0.
func newHarness(t *testing.T) *harness {
	h := &harness{
		audit:     scitest.NewAuditLog(t0),
		scim:      scitest.NewSCIM(),
		kube:      fake.NewClientBuilder().Build(),
		now:       t0,
		attr:      sci.AttrEmail,
		failAfter: -1,
		fga: &fakeFGA{
			stores: map[string]string{"acme": "s-acme", "beta": "s-beta", "gamma": "s-gamma", "orgs": "s-orgs"},
			roles: map[string]map[string][]string{
				"s-acme": {
					"user:alice@example.com": {role("c1", "acme", "owner")},
					"user:bob@example.com":   {role("c1", "acme", "member")},
					"user:P000001":           {role("c1", "acme", "owner")},
				},
				"s-beta": {"user:alice@example.com": {role("c2", "beta", "member")}},
				"s-orgs": {"user:alice@example.com": {role("c0", "orgs", "member")}},
			},
		},
	}
	h.scim.Add(scitest.User(aliceUUID, "P000001", "alice@example.com", "Alice", "Liddell"))
	h.scim.Add(scitest.User(bobUUID, "P000002", "bob@example.com", "", ""))
	audit := httptest.NewServer(h.audit)
	t.Cleanup(audit.Close)
	b, _ := json.Marshal(map[string]any{"url": audit.URL, "uaa": map[string]any{"clientid": "auditlog", "clientsecret": "s3cret", "url": audit.URL}})
	h.key = filepath.Join(t.TempDir(), "key.json")
	require.NoError(t, os.WriteFile(h.key, b, 0o600))
	return h
}

// adapter returns a new adapter on the same fakes and the same state, like
// after a restart.
func (h *harness) adapter(t *testing.T) *Adapter {
	auditLog, err := sci.NewAuditLog(h.key)
	require.NoError(t, err)
	scim := httptest.NewServer(h.scim)
	t.Cleanup(scim.Close)
	fga := httptest.NewServer(h.fga)
	t.Cleanup(fga.Close)
	return &Adapter{
		AuditLog:      auditLog,
		Category:      "audit.security-events",
		Users:         sci.NewSCIM(context.Background(), scim.URL, "reader", "s3cret"),
		UserAttribute: h.attr,
		FGA:           &openfga.Client{BaseURL: fga.URL, HTTP: fga.Client()},
		SkipStores:    []string{"orgs"},
		Kube:          h.kube,
		Namespace:     "platform-mesh-system",
		Overlap:       10 * time.Minute,
		MaxWindow:     time.Hour,
		Log:           testlogger.New().HideLogOutput().Logger,
		now:           func() time.Time { return h.now },
		Publish: func(_ context.Context, e cloudevents.Event) error {
			if h.failAfter >= 0 && len(h.published) >= h.failAfter {
				return errors.New("ingress down")
			}
			h.published = append(h.published, e)
			return nil
		},
	}
}

// at moves the clock of the adapter and the audit log.
func (h *harness) at(d time.Duration) {
	h.now = t0.Add(d)
	h.audit.SetNow(h.now)
}

// login adds a login of user at t0+d, readable after delay.
func (h *harness) login(id, user string, d, delay time.Duration) {
	h.audit.Add(scitest.Login(id, user, "successful"), t0.Add(d), t0.Add(d+delay))
}

func (h *harness) state(t *testing.T) state {
	var cm corev1.ConfigMap
	require.NoError(t, h.kube.Get(context.Background(), ctrlruntimeclient.ObjectKey{Namespace: "platform-mesh-system", Name: StateConfigMap}, &cm))
	var st state
	require.NoError(t, json.Unmarshal([]byte(cm.Data[stateKey]), &st))
	return st
}

func orgsOf(events []cloudevents.Event) []string {
	orgs := make([]string, 0, len(events))
	for _, e := range events {
		orgs = append(orgs, e.Extensions()[contract.OrgExtension].(string))
	}
	return orgs
}

func TestFirstRunStartsNow(t *testing.T) {
	h := newHarness(t)
	h.login("before", aliceUUID, -time.Minute, 0)
	a := h.adapter(t)
	ctx := context.Background()

	require.NoError(t, a.poll(ctx))
	assert.Empty(t, h.audit.Queries(), "the first run only notes the time")
	assert.Equal(t, state{NotBefore: t0, ReadUntil: t0}, h.state(t))

	// A login after the start goes to every org the user has a role in.
	h.login("r1", aliceUUID, 30*time.Second, 0)
	h.at(time.Minute)
	require.NoError(t, a.poll(ctx))
	require.Len(t, h.published, 2)
	assert.Equal(t, []string{"acme", "beta"}, orgsOf(h.published), "not gamma without a role, not the orgs store")
	e := h.published[0]
	assert.Equal(t, contract.TypeUserLoggedIn, e.Type())
	assert.Equal(t, "platform-mesh.io/orgs/acme/iam", e.Source())
	assert.Equal(t, "users/alice@example.com", e.Subject())
	assert.True(t, e.Time().Equal(t0.Add(30*time.Second)), "the login time")
	assert.JSONEq(t, `{"org":"acme","user":{"id":"alice@example.com","email":"alice@example.com","firstName":"Alice","lastName":"Liddell"}}`, string(e.Data()))
	assert.NotEqual(t, h.published[0].ID(), h.published[1].ID())
	assert.Equal(t, []scitest.Query{{From: t0, To: t0.Add(time.Minute), Category: "audit.security-events"}}, h.audit.Queries(),
		"nothing before the first run is read")
	assert.Equal(t, state{NotBefore: t0, ReadUntil: t0.Add(time.Minute), Seen: map[string]time.Time{"r1": t0.Add(30 * time.Second)}}, h.state(t))
}

func TestOnlySuccessfulLogins(t *testing.T) {
	h := newHarness(t)
	a := h.adapter(t)
	ctx := context.Background()
	require.NoError(t, a.poll(ctx))

	h.audit.Add(scitest.Login("failed", aliceUUID, "failed"), t0.Add(time.Second), t0)
	h.audit.Add(scitest.Record("logout", `action="logout" state="successful" objectId="`+aliceUUID+`"`), t0.Add(time.Second), t0)
	h.audit.Add(scitest.Record("uaa", "ClientAuthenticationSuccess ('Client authentication success'): principal=sb-auditlog"), t0.Add(time.Second), t0)
	h.login("gamma-less", bobUUID, 2*time.Second, 0)
	h.at(time.Minute)
	require.NoError(t, a.poll(ctx))
	assert.Equal(t, []string{"acme"}, orgsOf(h.published), "only bob's login, to his one org")
	assert.Equal(t, t0.Add(time.Minute), h.state(t).ReadUntil)
}

// Without the category filter the window has other services' records, which
// have no message data. They are skipped, not errors.
func TestOtherServicesRecords(t *testing.T) {
	h := newHarness(t)
	a := h.adapter(t)
	a.Category = ""
	ctx := context.Background()
	require.NoError(t, a.poll(ctx))

	h.audit.Add(sci.Record{ID: "cfg1", Category: "audit.configuration", Message: json.RawMessage(`{"uuid":"cfg1","object":{"type":"service-key","id":{"name":"auditlog"}},"attributes":[{"name":"created"}]}`)}, t0.Add(time.Second), t0)
	h.login("r1", bobUUID, 2*time.Second, 0)
	h.at(time.Minute)
	require.NoError(t, a.poll(ctx))
	assert.Equal(t, []string{"acme"}, orgsOf(h.published))
	assert.Equal(t, t0.Add(time.Minute), h.state(t).ReadUntil)
	assert.Equal(t, "", h.audit.Queries()[0].Category)
}

// Records show up late. Within the overlap they are read again and sent once;
// later than that they are lost.
func TestLateRecords(t *testing.T) {
	h := newHarness(t)
	a := h.adapter(t)
	ctx := context.Background()
	require.NoError(t, a.poll(ctx))

	h.login("late", aliceUUID, 10*time.Second, 5*time.Minute)
	h.login("too-late", bobUUID, 20*time.Second, 15*time.Minute)
	for m := 1; m <= 20; m++ {
		h.at(time.Duration(m) * time.Minute)
		require.NoError(t, a.poll(ctx))
		if m < 5 {
			assert.Empty(t, h.published, "not there yet at minute %d", m)
		}
	}
	assert.Equal(t, []string{"acme", "beta"}, orgsOf(h.published), "the late login once, the one later than the overlap never")
	q := h.audit.Queries()
	assert.Equal(t, scitest.Query{From: t0.Add(9 * time.Minute), To: t0.Add(20 * time.Minute), Category: "audit.security-events"}, q[len(q)-1],
		"each poll reads the overlap again")
	assert.Empty(t, h.state(t).Seen, "seen ids are dropped once they are out of the overlap")
}

func TestRestartRepeatsNothing(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	require.NoError(t, h.adapter(t).poll(ctx))
	h.login("r1", aliceUUID, 10*time.Second, 0)
	h.at(time.Minute)
	require.NoError(t, h.adapter(t).poll(ctx))
	require.Len(t, h.published, 2)

	// A new process reads the overlap again and finds r1 among the seen ones.
	h.login("r2", bobUUID, 70*time.Second, 0)
	h.at(2 * time.Minute)
	require.NoError(t, h.adapter(t).poll(ctx))
	assert.Equal(t, []string{"acme", "beta", "acme"}, orgsOf(h.published))
	assert.Len(t, h.state(t).Seen, 2)
}

// The window moves only once every login of it went out. A login that went out
// to only some orgs goes out again with the same ids, which subscribers drop.
func TestFailureHoldsTheWindow(t *testing.T) {
	h := newHarness(t)
	a := h.adapter(t)
	ctx := context.Background()
	require.NoError(t, a.poll(ctx))
	h.login("r1", aliceUUID, 10*time.Second, 0)
	h.login("r2", bobUUID, 20*time.Second, 0)
	h.at(time.Minute)

	h.failAfter = 1
	require.ErrorContains(t, a.poll(ctx), "ingress down")
	assert.Equal(t, t0, h.state(t).ReadUntil)
	first := h.published[0].ID()

	h.failAfter = -1
	h.scim.Fail(http.StatusTooManyRequests)
	require.ErrorContains(t, a.poll(ctx), "429")
	assert.Equal(t, t0, h.state(t).ReadUntil, "SCIM down holds the window")

	h.scim.Fail(0)
	h.audit.Fail(http.StatusInternalServerError)
	require.Error(t, a.poll(ctx))
	assert.Equal(t, t0, h.state(t).ReadUntil, "the audit log down holds the window")

	h.audit.Fail(0)
	h.at(2 * time.Minute)
	require.NoError(t, a.poll(ctx))
	assert.Equal(t, first, h.published[1].ID(), "the repeat has the same id")
	assert.Equal(t, []string{"acme", "acme", "beta", "acme"}, orgsOf(h.published))
	assert.Equal(t, t0.Add(2*time.Minute), h.state(t).ReadUntil)
}

// A poll that fails part way keeps the logins that went out, so a catch-up
// larger than what one poll gets through, against the SCIM rate limit for
// example, still makes progress and sends nothing twice.
func TestFailureKeepsWhatWentOut(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	require.NoError(t, h.adapter(t).poll(ctx))
	for i, id := range []string{"r1", "r2", "r3", "r4", "r5"} {
		h.login(id, bobUUID, time.Duration(i+1)*time.Second, 0)
	}
	h.at(time.Minute)

	// Each poll gets two events out, then the ingress refuses.
	for range 2 {
		h.failAfter = len(h.published) + 2
		require.ErrorContains(t, h.adapter(t).poll(ctx), "ingress down")
		assert.Equal(t, t0, h.state(t).ReadUntil, "the window holds")
	}
	assert.Len(t, h.state(t).Seen, 4, "kept across restarts")
	require.Len(t, h.published, 4)

	// Down at the same place again: nothing that went out is sent again.
	h.failAfter = len(h.published)
	require.ErrorContains(t, h.adapter(t).poll(ctx), "ingress down")
	require.ErrorContains(t, h.adapter(t).poll(ctx), "ingress down")
	assert.Len(t, h.published, 4)

	h.failAfter = -1
	require.NoError(t, h.adapter(t).poll(ctx))
	ids := map[string]bool{}
	for _, e := range h.published {
		ids[e.ID()] = true
	}
	assert.Len(t, ids, 5, "each login once")
	assert.Len(t, h.published, 5)
	assert.Equal(t, t0.Add(time.Minute), h.state(t).ReadUntil)
}

// The state must fit in its ConfigMap; if it doesn't, the error says why.
func TestStateTooLarge(t *testing.T) {
	h := newHarness(t)
	a := h.adapter(t)
	ctx := context.Background()
	require.NoError(t, a.poll(ctx))
	cm, st, err := a.loadState(ctx)
	require.NoError(t, err)
	st.Seen = map[string]time.Time{}
	for i := range 20000 {
		st.Seen[fmt.Sprintf("%08d-0f4e-4d7a-9c3e-1b2a3c4d5e6f", i)] = t0.Add(time.Duration(i) * time.Millisecond)
	}
	require.ErrorContains(t, a.saveState(ctx, cm, st), "20000 logins within the overlap")
}

// A record that looks like a login but can't be read stops the window, with
// the record named, rather than losing the login.
func TestUnreadableLoginHoldsTheWindow(t *testing.T) {
	h := newHarness(t)
	a := h.adapter(t)
	ctx := context.Background()
	require.NoError(t, a.poll(ctx))
	h.login("r1", aliceUUID, 10*time.Second, 0)
	h.audit.Add(scitest.Record("broken", `action="login" objectId="P000001"`), t0.Add(20*time.Second), t0)
	for m := 1; m <= 3; m++ {
		h.at(time.Duration(m) * time.Minute)
		require.ErrorContains(t, a.poll(ctx), `"broken"`)
	}
	assert.Empty(t, h.published)
	assert.Equal(t, t0, h.state(t).ReadUntil)
}

func TestPagesAndBoundaries(t *testing.T) {
	h := newHarness(t)
	h.audit.PageSize = 2
	a := h.adapter(t)
	ctx := context.Background()
	require.NoError(t, a.poll(ctx))

	// Five logins over three pages, one exactly at the end of the window and
	// one exactly at its start next time.
	for i, d := range []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 4 * time.Second, time.Minute} {
		h.login("p"+string(rune('a'+i)), bobUUID, d, 0)
	}
	h.at(time.Minute)
	require.NoError(t, a.poll(ctx))
	assert.Len(t, h.published, 5)
	h.login("next", bobUUID, time.Minute, 0)
	h.at(2 * time.Minute)
	require.NoError(t, a.poll(ctx))
	require.NoError(t, a.poll(ctx))
	assert.Len(t, h.published, 6, "each once")
	ids := map[string]bool{}
	for _, e := range h.published {
		ids[e.ID()] = true
	}
	assert.Len(t, ids, 6)
}

// After a pause the adapter catches up one MaxWindow per poll.
func TestCatchUp(t *testing.T) {
	h := newHarness(t)
	a := h.adapter(t)
	ctx := context.Background()
	require.NoError(t, a.poll(ctx))
	h.login("r1", bobUUID, 150*time.Minute, 0)
	h.at(3 * time.Hour)
	for range 3 {
		require.NoError(t, a.poll(ctx))
	}
	queries := h.audit.Queries()
	windows := make([][2]time.Duration, 0, len(queries))
	for _, q := range queries {
		windows = append(windows, [2]time.Duration{q.From.Sub(t0), q.To.Sub(t0)})
	}
	assert.Equal(t, [][2]time.Duration{{0, time.Hour}, {50 * time.Minute, 2 * time.Hour}, {110 * time.Minute, 3 * time.Hour}}, windows)
	assert.Len(t, h.published, 1)

	// Older than the audit log keeps: the gap is skipped with an error log.
	h.at(100 * 24 * time.Hour)
	require.NoError(t, a.poll(ctx))
	q := h.audit.Queries()
	assert.Equal(t, t0.Add(10*24*time.Hour-10*time.Minute), q[len(q)-1].From)
}

func TestUserIDs(t *testing.T) {
	ctx := context.Background()

	// Under sub the platform user id is the attribute IAS sends as subject.
	h := newHarness(t)
	h.attr = sci.AttrUserID
	a := h.adapter(t)
	require.NoError(t, a.poll(ctx))
	h.login("r1", aliceUUID, time.Second, 0)
	h.at(time.Minute)
	require.NoError(t, a.poll(ctx))
	require.Len(t, h.published, 1)
	assert.JSONEq(t, `{"org":"acme","user":{"id":"P000001","email":"alice@example.com","firstName":"Alice","lastName":"Liddell"}}`, string(h.published[0].Data()))

	// A user gone from the directory: the id alone if the record has it,
	// otherwise dropped.
	h.published = nil
	h.login("r2", "P000001", 61*time.Second, 0)
	h.login("r3", goneUUID, 62*time.Second, 0)
	h.scim = scitest.NewSCIM()
	a = h.adapter(t)
	h.at(2 * time.Minute)
	require.NoError(t, a.poll(ctx))
	require.Len(t, h.published, 1)
	assert.JSONEq(t, `{"org":"acme","user":{"id":"P000001"}}`, string(h.published[0].Data()))
	assert.Contains(t, h.state(t).Seen, "r3", "the dropped login counts as handled")
}

func TestUserReadOncePerPoll(t *testing.T) {
	h := newHarness(t)
	a := h.adapter(t)
	ctx := context.Background()
	require.NoError(t, a.poll(ctx))
	h.login("r1", bobUUID, time.Second, 0)
	h.login("r2", bobUUID, 2*time.Second, 0)
	h.at(time.Minute)
	require.NoError(t, a.poll(ctx))
	assert.Len(t, h.published, 2)
	assert.Equal(t, 1, h.scim.Reads())
}

func TestBrokenState(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, h.kube.Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "platform-mesh-system", Name: StateConfigMap}, Data: map[string]string{stateKey: "{"},
	}))
	err := h.adapter(t).poll(context.Background())
	require.ErrorContains(t, err, "delete it to start over")
	assert.Empty(t, h.audit.Queries())
}
