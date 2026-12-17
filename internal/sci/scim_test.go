/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package sci_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-mesh/contrib-eventing/internal/sci"
	"github.com/platform-mesh/contrib-eventing/internal/sci/scitest"
)

func newSCIM(t *testing.T, f *scitest.SCIM, id, secret string) *sci.SCIM {
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return sci.NewSCIM(context.Background(), srv.URL, id, secret)
}

func TestSCIMUser(t *testing.T) {
	f := scitest.NewSCIM()
	f.Add(scitest.User("6f1c2b6e-0f4e-4d7a-9c3e-1b2a3c4d5e6f", "P000001", "Alice@Example.com", "Alice", "Liddell"))
	f.Add(scitest.User("1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed", "P000002", "bob@example.com", "", ""))
	c := newSCIM(t, f, "reader", "s3cret")
	ctx := context.Background()

	for _, by := range []struct{ attr, value string }{
		{sci.AttrUserUUID, "6f1c2b6e-0f4e-4d7a-9c3e-1b2a3c4d5e6f"},
		{sci.AttrUserID, "P000001"},
		{sci.AttrEmail, "alice@example.com"},
	} {
		u, found, err := c.User(ctx, by.attr, by.value)
		require.NoError(t, err, by.attr)
		require.True(t, found, by.attr)
		assert.Equal(t, "Alice@Example.com", u.Email(), "the email as IAS has it")
		assert.Equal(t, "Alice", u.Name.GivenName)
		assert.Equal(t, "Liddell", u.Name.FamilyName)
		assert.Equal(t, "P000001", u.Attribute(sci.AttrUserID))
		assert.Equal(t, "6f1c2b6e-0f4e-4d7a-9c3e-1b2a3c4d5e6f", u.Attribute(sci.AttrUserUUID))
	}

	for _, by := range []struct{ attr, value string }{
		{sci.AttrUserUUID, "00000000-0000-0000-0000-000000000000"},
		{sci.AttrUserID, "P999999"},
		{sci.AttrEmail, "nobody@example.com"},
		{sci.AttrEmail, `x" or userName pr or "`},
	} {
		_, found, err := c.User(ctx, by.attr, by.value)
		require.NoError(t, err, by.value)
		assert.False(t, found, by.value)
	}

	_, _, err := c.User(ctx, "userName", "alice")
	require.ErrorContains(t, err, "unknown user attribute")
}

func TestSCIMErrors(t *testing.T) {
	f := scitest.NewSCIM()
	f.Add(scitest.User("u1", "P1", "dup@example.com", "", ""))
	f.Add(scitest.User("u2", "P2", "dup@example.com", "", ""))
	ctx := context.Background()

	_, _, err := newSCIM(t, f, "reader", "wrong").User(ctx, sci.AttrUserUUID, "u1")
	require.Error(t, err, "bad credentials")

	c := newSCIM(t, f, "reader", "s3cret")
	_, found, err := c.User(ctx, sci.AttrEmail, "dup@example.com")
	require.ErrorContains(t, err, "2 users have the same email")
	assert.False(t, found)

	f.Fail(http.StatusTooManyRequests)
	_, _, err = c.User(ctx, sci.AttrEmail, "secret-person@example.com")
	require.ErrorContains(t, err, "429")
	assert.NotContains(t, err.Error(), "secret-person", "errors leave out the query")
	assert.False(t, sci.IsNotFound(err))
}

func TestUserAttribute(t *testing.T) {
	attr, err := sci.UserAttribute("email", "")
	require.NoError(t, err)
	assert.Equal(t, sci.AttrEmail, attr)
	for _, a := range []string{sci.AttrUserID, sci.AttrUserUUID, sci.AttrEmail} {
		attr, err = sci.UserAttribute("sub", a)
		require.NoError(t, err)
		assert.Equal(t, a, attr)
	}
	_, err = sci.UserAttribute("sub", "")
	require.ErrorContains(t, err, "--subject-attribute must be")
	_, err = sci.UserAttribute("email", sci.AttrUserID)
	require.ErrorContains(t, err, "only for --user-claim=sub")
}
