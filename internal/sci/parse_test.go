/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package sci_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-mesh/contrib-eventing/internal/sci"
	"github.com/platform-mesh/contrib-eventing/internal/sci/scitest"
)

// The IAS records here are guesses from the documented keys, like the parser.

const at = "2026-12-17T09:00:01.250Z"

func withTime(r sci.Record, t string) sci.Record {
	r.Time = t
	return r
}

func TestParseLogin(t *testing.T) {
	want := time.Date(2026, 12, 17, 9, 0, 1, 250e6, time.UTC)
	for user, attr := range map[string]string{
		"6f1c2b6e-0f4e-4d7a-9c3e-1b2a3c4d5e6f": sci.AttrUserUUID,
		"P000001":                              sci.AttrUserID,
		"alice@example.com":                    sci.AttrEmail,
	} {
		l, ok, err := sci.ParseLogin(withTime(scitest.Login("r1", user, "successful"), at))
		require.NoError(t, err, user)
		require.True(t, ok, user)
		assert.Equal(t, sci.Login{RecordID: "r1", Time: want, UserAttribute: attr, UserValue: user}, l)
	}

	// message and data as plain JSON instead of JSON in strings.
	msg, _ := json.Marshal(map[string]string{"data": `action="login" state="successful" objectId="P000001"`})
	l, ok, err := sci.ParseLogin(sci.Record{ID: "r2", Time: at, Message: msg})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "P000001", l.UserValue)
}

func TestParseOtherRecords(t *testing.T) {
	for name, r := range map[string]sci.Record{
		"failed login": scitest.Login("r1", "P000001", "failed"),
		"logout":       scitest.Record("r2", `action="logout" state="successful" objectId="P000001"`),
		"user created": scitest.Record("r3", `action="create" objectType="user" state="successful" objectId="P000001"`),
		// SAP's example: our own token fetch, from UAA.
		"UAA": scitest.Record("r4", "ClientAuthenticationSuccess ('Client authentication success'): principal=sb-auditlog, origin=[remoteAddress=10.0.0.1], identityZoneId=[x]"),
		// Other services' records, with object and attributes instead of data.
		"no data":    {ID: "r5", Message: json.RawMessage(`{"uuid":"r5","object":{"type":"service-key"},"attributes":[]}`)},
		"not JSON":   {ID: "r6", Message: json.RawMessage(`"<xml/>"`)},
		"no message": {ID: "r7"},
	} {
		_, ok, err := sci.ParseLogin(withTime(r, at))
		require.NoError(t, err, name)
		assert.False(t, ok, name)
	}
}

// A login that can't be read is an error naming the record: the adapter holds
// its window instead of losing it.
func TestParseErrors(t *testing.T) {
	for name, r := range map[string]sci.Record{
		"no state":        withTime(scitest.Record("r1", `action="login" objectId="P000001"`), at),
		"bad time":        withTime(scitest.Login("r1", "P000001", "successful"), "yesterday"),
		"no record id":    withTime(scitest.Login("", "P000001", "successful"), at),
		"unknown user id": withTime(scitest.Login("r1", "alice", "successful"), at),
	} {
		_, ok, err := sci.ParseLogin(r)
		require.Error(t, err, name)
		assert.False(t, ok, name)
		if r.ID != "" {
			assert.Contains(t, err.Error(), `"r1"`, name)
		}
	}
}
