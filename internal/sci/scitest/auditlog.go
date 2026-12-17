/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package scitest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/platform-mesh/contrib-eventing/internal/sci"
)

// AuditLog fakes the token endpoint and the Audit Log Retrieval API: client
// credentials by basic auth, time windows in whole seconds with inclusive
// bounds, pages with a Paging handle, 204 when there is nothing.
type AuditLog struct {
	ClientID, ClientSecret string
	// PageSize defaults to 500, like the real one.
	PageSize int

	mu      sync.Mutex
	records []record
	now     time.Time
	status  int
	queries []Query
}

type record struct {
	sci.Record
	at, visible time.Time
}

// Query is a window that was asked for.
type Query struct {
	From, To time.Time
	Category string
}

func NewAuditLog(now time.Time) *AuditLog {
	return &AuditLog{ClientID: "auditlog", ClientSecret: "s3cret", now: now}
}

// SetNow moves the fake's clock, which decides what is visible yet.
func (f *AuditLog) SetNow(now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = now
}

// Add stores a record of time at, readable from visible on.
func (f *AuditLog) Add(r sci.Record, at, visible time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r.Time = at.UTC().Format(time.RFC3339Nano)
	f.records = append(f.records, record{Record: r, at: at, visible: visible})
}

// Fail makes record reads answer with status; 0 answers normally again.
func (f *AuditLog) Fail(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
}

// Queries returns the windows asked for so far.
func (f *AuditLog) Queries() []Query {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Query(nil), f.queries...)
}

// Login is a login record in the format sci.ParseLogin reads.
func Login(id, user, state string) sci.Record {
	return Record(id, fmt.Sprintf(`user="%s" action="login" objectType="user" objectId="%s" state="%s" serviceProviderName="portal"`, user, user, state))
}

// Record is a record whose message.data is text, as JSON in strings, the way
// the BTP example has it.
func Record(id, text string) sci.Record {
	data, _ := json.Marshal(map[string]string{"message": text})
	msg, _ := json.Marshal(map[string]string{"uuid": id, "data": string(data), "category": "audit.security-events"})
	quoted, _ := json.Marshal(string(msg))
	return sci.Record{ID: id, Category: "audit.security-events", Message: quoted}
}

const apiTime = "2006-01-02T15:04:05"

func (f *AuditLog) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/oauth/token" {
		id, secret, _ := r.BasicAuth()
		if id != f.ClientID || secret != f.ClientSecret || r.PostFormValue("grant_type") != "client_credentials" {
			http.Error(w, "bad client", http.StatusUnauthorized)
			return
		}
		writeJSON(w, map[string]any{"access_token": "audit-token", "token_type": "bearer", "expires_in": 3600})
		return
	}
	if r.URL.Path != "/auditlog/v2/auditlogrecords" {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer audit-token" {
		http.Error(w, "no token", http.StatusUnauthorized)
		return
	}
	if f.status != 0 {
		http.Error(w, http.StatusText(f.status), f.status)
		return
	}
	q, offset, err := f.query(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if offset == 0 {
		f.queries = append(f.queries, q)
	}
	var match []sci.Record
	for _, rec := range f.records {
		if !rec.at.Before(q.From) && !rec.at.After(q.To) && !rec.visible.After(f.now) &&
			(q.Category == "" || q.Category == rec.Category) {
			match = append(match, rec.Record)
		}
	}
	size := f.PageSize
	if size == 0 {
		size = 500
	}
	if offset >= len(match) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	end := min(offset+size, len(match))
	if end < len(match) {
		w.Header().Set("Paging", "handle="+handle(q, end))
	}
	writeJSON(w, match[offset:end])
}

func (f *AuditLog) query(r *http.Request) (Query, int, error) {
	v := r.URL.Query()
	if h := v.Get("handle"); h != "" {
		if len(v) != 1 {
			return Query{}, 0, fmt.Errorf("handle goes alone")
		}
		b, err := base64.RawURLEncoding.DecodeString(h)
		if err != nil {
			return Query{}, 0, err
		}
		parts := strings.Split(string(b), "|")
		if len(parts) != 4 {
			return Query{}, 0, fmt.Errorf("bad handle")
		}
		from, err1 := time.Parse(apiTime, parts[0])
		to, err2 := time.Parse(apiTime, parts[1])
		offset, err3 := strconv.Atoi(parts[3])
		if err1 != nil || err2 != nil || err3 != nil {
			return Query{}, 0, fmt.Errorf("bad handle")
		}
		return Query{From: from, To: to, Category: parts[2]}, offset, nil
	}
	from, err := time.Parse(apiTime, v.Get("time_from"))
	if err != nil {
		return Query{}, 0, err
	}
	to, err := time.Parse(apiTime, v.Get("time_to"))
	if err != nil {
		return Query{}, 0, err
	}
	return Query{From: from, To: to, Category: v.Get("category")}, 0, nil
}

func handle(q Query, offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%s|%s|%s|%d", q.From.Format(apiTime), q.To.Format(apiTime), q.Category, offset)))
}
