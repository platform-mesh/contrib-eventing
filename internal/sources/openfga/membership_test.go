/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package openfga

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseMembership(t *testing.T) {
	change := func(user, relation, object string) TupleKey {
		return TupleKey{User: user, Relation: relation, Object: object}
	}

	got, ok := parseMembership(change("user:alice@example.com", "assignee", "role:core_platform-mesh_io_account/32epcrhea5sv5v5b/team-a/member"))
	assert.True(t, ok)
	assert.Equal(t, membership{cluster: "32epcrhea5sv5v5b", account: "team-a", role: "member", user: "alice@example.com"}, got)

	// The user is whatever the configured user claim gives, not always an email.
	got, ok = parseMembership(change("user:kcp-admin", "assignee", "role:core_platform-mesh_io_account/32epcrhea5sv5v5b/team-a/owner"))
	assert.True(t, ok)
	assert.Equal(t, "kcp-admin", got.user)

	for _, k := range []TupleKey{
		// The second tuple iam-service writes: the role on the account.
		change("role:core_platform-mesh_io_account/32epcrhea5sv5v5b/team-a/member#assignee", "member", "core_platform-mesh_io_account:32epcrhea5sv5v5b/team-a"),
		change("user:*", "assignee", "role:authenticated"),
		change("user:", "assignee", "role:core_platform-mesh_io_account/abc/team-a/member"),
		change("user:alice@example.com", "assignee", "role:apis_kcp_io_apiexport/abc/export/owner"),
		change("user:alice@example.com", "assignee", "role:core_platform-mesh_io_account/abc/team-a"),
		change("user:alice@example.com", "assignee", "role:core_platform-mesh_io_account//team-a/member"),
	} {
		_, ok := parseMembership(k)
		assert.False(t, ok, "%+v is not a membership", k)
	}
}

func TestUserOrgs(t *testing.T) {
	// store-1 is the shared fake tuples; in store-2 alice only has a role
	// that isn't on an account, store-3 fails.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/stores/store-1/"):
			serveRead(t, w, r)
		case strings.HasPrefix(r.URL.Path, "/stores/store-2/"):
			_, _ = w.Write([]byte(`{"tuples": [{"key": {"user": "user:alice@example.com", "relation": "assignee", "object": "role:apis_kcp_io_apiexport/x/y/bind"}}]}`))
		default:
			http.Error(w, "boom", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	fga := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	ctx := context.Background()

	orgs, err := UserOrgs(ctx, fga, map[string]string{"acme": "store-1", "beta": "store-2", "orgs": "store-3"}, []string{"orgs"}, "alice@example.com")
	require.NoError(t, err)
	assert.Equal(t, []string{"acme"}, orgs)

	orgs, err = UserOrgs(ctx, fga, map[string]string{"acme": "store-1", "zeta": "store-1"}, nil, "bob@example.com")
	require.NoError(t, err)
	assert.Equal(t, []string{"acme", "zeta"}, orgs, "sorted")

	orgs, err = UserOrgs(ctx, fga, map[string]string{"acme": "store-1"}, nil, "nobody@example.com")
	require.NoError(t, err)
	assert.Empty(t, orgs)

	_, err = UserOrgs(ctx, fga, map[string]string{"acme": "store-1", "broken": "store-3"}, nil, "alice@example.com")
	require.Error(t, err)
}
