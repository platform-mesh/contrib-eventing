/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package transform

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/recolabs/gnata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The members snapshot from docs/contract.md.
const snapshot = `{
  "specversion": "1.0",
  "id": "7c1d0e2a9b3f45e8a1c2d3e4f5a6b7c8",
  "source": "platform-mesh.io/orgs/acme/iam",
  "type": "io.platform-mesh.iam.account.members.v1alpha1",
  "subject": "accounts/a5zld11wopsu1uea/team-a",
  "time": "2026-10-01T09:12:44Z",
  "pmorg": "acme",
  "datacontenttype": "application/json",
  "data": {
    "org": "acme",
    "account": "team-a",
    "accountId": "a5zld11wopsu1uea/team-a",
    "accountPath": "root:orgs:acme:team-a",
    "members": [
      { "user": { "id": "alice@example.com", "email": "alice@example.com", "firstName": "Alice", "lastName": "Liddell" }, "roles": ["owner"] },
      { "user": { "id": "bob@example.com", "email": "bob@example.com" }, "roles": ["member"] }
    ]
  }
}`

// The example in docs/subscribing.md.
const docsExample = `(
  $p := $split(data.accountPath, ":");
  $program := $count($p) = 5 and $p[3] = "continuous-programs";
  {
    "type": $program ? "com.example.iam.programmemberschange.v1" : "com.example.iam.accountmemberschange.v2",
    "source": "/example/legacy-iam",
    "subject": data.org & ":accounts:" & ($program ? "program" : "project") & "/" & data.account,
    "data": { "users": [data.members.{
      "id": user.id, "email": user.email, "roles": roles,
      "first_name": $exists(user.firstName) ? user.firstName : "",
      "last_name": $exists(user.lastName) ? user.lastName : "" }] }
  }
)`

func eval(t *testing.T, expr, event string) (map[string]any, error) {
	t.Helper()
	require.NoError(t, Check(expr))
	e, err := gnata.Compile(Wrap(expr))
	require.NoError(t, err)
	var in any
	require.NoError(t, json.Unmarshal([]byte(event), &in))
	out, err := e.Eval(context.Background(), in)
	if err != nil {
		return nil, err
	}
	m, ok := gnata.NormalizeValue(out).(map[string]any)
	require.True(t, ok, "%T", out)
	return m, nil
}

func TestDocsExample(t *testing.T) {
	got, err := eval(t, docsExample, snapshot)
	require.NoError(t, err)
	want := `{
  "specversion": "1.0",
  "id": "7c1d0e2a9b3f45e8a1c2d3e4f5a6b7c8",
  "source": "/example/legacy-iam",
  "type": "com.example.iam.accountmemberschange.v2",
  "subject": "acme:accounts:project/team-a",
  "time": "2026-10-01T09:12:44Z",
  "pmorg": "acme",
  "datacontenttype": "application/json",
  "data": {"users": [
    {"id": "alice@example.com", "email": "alice@example.com", "roles": ["owner"], "first_name": "Alice", "last_name": "Liddell"},
    {"id": "bob@example.com", "email": "bob@example.com", "roles": ["member"], "first_name": "", "last_name": ""}
  ]}
}`
	j, err := json.Marshal(got)
	require.NoError(t, err)
	assert.JSONEq(t, want, string(j))

	var program map[string]any
	require.NoError(t, json.Unmarshal([]byte(snapshot), &program))
	program["data"].(map[string]any)["accountPath"] = "root:orgs:acme:continuous-programs:team-a"
	j, err = json.Marshal(program)
	require.NoError(t, err)
	got, err = eval(t, docsExample, string(j))
	require.NoError(t, err)
	assert.Equal(t, "com.example.iam.programmemberschange.v1", got["type"])
	assert.Equal(t, "acme:accounts:program/team-a", got["subject"])
}

func TestWrapKeepsIDAndSpecversion(t *testing.T) {
	got, err := eval(t, `{"id": "mine", "specversion": "0.3", "type": "t"}`, snapshot)
	require.NoError(t, err)
	assert.Equal(t, "7c1d0e2a9b3f45e8a1c2d3e4f5a6b7c8", got["id"])
	assert.Equal(t, "1.0", got["specversion"])
	assert.Equal(t, "t", got["type"])
	assert.Equal(t, "acme", got["pmorg"], "what the expression doesn't return stays")
}

func TestWrapNeedsAnObject(t *testing.T) {
	for expr, msg := range map[string]string{
		`"text"`:          "not string",
		`[{"type": "t"}]`: "not array",
		`data.nothing`:    "not nothing",
		`$error("boom")`:  "boom",
	} {
		_, err := eval(t, expr, snapshot)
		require.Error(t, err, expr)
		assert.Contains(t, err.Error(), msg, expr)
	}
}

func TestCheck(t *testing.T) {
	require.NoError(t, Check(docsExample))
	for _, bad := range []string{
		`{ "type": `,
		`data.members[`,
		`/* open`,
		// Would close the wrapper's parenthesis early.
		`1); ($x := 2`,
	} {
		assert.Error(t, Check(bad), bad)
	}
}
