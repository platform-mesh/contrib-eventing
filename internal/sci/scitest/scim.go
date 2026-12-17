/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

// Package scitest has fakes of the SAP Cloud Identity Services APIs for tests.
package scitest

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/platform-mesh/contrib-eventing/internal/sci"
)

// SCIM fakes the tenant's token endpoint and SCIM users. Like IAS it wants the
// client credentials in the form body and a bearer token on every read.
type SCIM struct {
	ClientID, ClientSecret string

	mu    sync.Mutex
	users []sci.User
	// status, if set, is the answer to every read.
	status int
	reads  int
}

func NewSCIM() *SCIM {
	return &SCIM{ClientID: "reader", ClientSecret: "s3cret"}
}

// User returns a user with these attributes; empty ones are left out.
func User(uuid, userID, email, givenName, familyName string) sci.User {
	u := sci.User{ID: uuid, Name: sci.Name{GivenName: givenName, FamilyName: familyName}, SAP: sci.SAPUser{UserID: userID}}
	if email != "" {
		u.Emails = []sci.Email{{Value: email, Primary: true}}
	}
	return u
}

func (f *SCIM) Add(u sci.User) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.users = append(f.users, u)
}

// Fail makes every read answer with status; 0 answers normally again.
func (f *SCIM) Fail(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
}

// Reads counts the user reads.
func (f *SCIM) Reads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

var filterRe = regexp.MustCompile(`^(emails\.value|urn:ietf:params:scim:schemas:extension:sap:2\.0:User:userId) eq (".*")$`)

func (f *SCIM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/oauth2/token" {
		if r.PostFormValue("client_id") != f.ClientID || r.PostFormValue("client_secret") != f.ClientSecret {
			http.Error(w, "bad client", http.StatusUnauthorized)
			return
		}
		writeJSON(w, map[string]any{"access_token": "scim-token", "token_type": "Bearer", "expires_in": 3600})
		return
	}
	if r.Header.Get("Authorization") != "Bearer scim-token" {
		http.Error(w, "no token", http.StatusUnauthorized)
		return
	}
	f.reads++
	if f.status != 0 {
		http.Error(w, http.StatusText(f.status), f.status)
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/scim/Users/"); ok {
		for _, u := range f.users {
			if u.ID == id {
				writeJSON(w, u)
				return
			}
		}
		http.Error(w, `{"detail":"not found"}`, http.StatusNotFound)
		return
	}
	if r.URL.Path != "/scim/Users" {
		http.NotFound(w, r)
		return
	}
	m := filterRe.FindStringSubmatch(r.URL.Query().Get("filter"))
	var value string
	if m == nil || json.Unmarshal([]byte(m[2]), &value) != nil {
		http.Error(w, "bad filter", http.StatusBadRequest)
		return
	}
	found := []sci.User{}
	for _, u := range f.users {
		if (m[1] == "emails.value" && hasEmail(u, value)) || (m[1] != "emails.value" && u.SAP.UserID == value) {
			found = append(found, u)
		}
	}
	writeJSON(w, map[string]any{"Resources": found, "totalResults": len(found)})
}

// hasEmail compares case-insensitively, like SCIM does for emails.
func hasEmail(u sci.User, email string) bool {
	for _, e := range u.Emails {
		if strings.EqualFold(e.Value, email) {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
