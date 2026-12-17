/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

// Package sci reads SAP Cloud Identity Services (IAS): users from its SCIM user
// directory, and logins from the SAP BTP audit log the tenant writes to.
package sci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
)

// Timeout limits every request, token requests included.
const Timeout = 10 * time.Second

// The IAS user attributes that can be a platform user id.
const (
	AttrEmail    = "email"
	AttrUserID   = "userId"
	AttrUserUUID = "userUuid"
)

// UserAttribute is the IAS attribute whose value is the platform's user id:
// the email under the email claim, and under sub the attribute the IAS
// application sends as subject.
func UserAttribute(claim, subjectAttribute string) (string, error) {
	switch claim {
	case "email":
		if subjectAttribute != "" {
			return "", errors.New("--subject-attribute is only for --user-claim=sub")
		}
		return AttrEmail, nil
	case "sub":
		switch subjectAttribute {
		case AttrEmail, AttrUserID, AttrUserUUID:
			return subjectAttribute, nil
		}
		return "", fmt.Errorf("with --user-claim=sub, --subject-attribute must be %s, %s or %s, as the IAS application's subject name identifier", AttrUserID, AttrUserUUID, AttrEmail)
	}
	return "", fmt.Errorf("unknown user claim %q", claim)
}

// SCIM reads users from the tenant's Identity Directory with a system
// administrator that only has Read Users.
type SCIM struct {
	baseURL string
	http    *http.Client
}

// NewSCIM takes the tenant URL, https://<tenant>.accounts.ondemand.com.
func NewSCIM(ctx context.Context, baseURL, clientID, clientSecret string) *SCIM {
	cc := clientcredentials.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		TokenURL:     baseURL + "/oauth2/token",
		AuthStyle:    oauth2.AuthStyleInParams,
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Timeout: Timeout})
	hc := cc.Client(ctx)
	hc.Timeout = Timeout
	return &SCIM{baseURL: strings.TrimSuffix(baseURL, "/"), http: hc}
}

const sapExtension = "urn:ietf:params:scim:schemas:extension:sap:2.0:User"

// User is the part of a SCIM user we use. Its id is the user's UUID.
type User struct {
	ID     string  `json:"id"`
	Name   Name    `json:"name"`
	Emails []Email `json:"emails"`
	SAP    SAPUser `json:"urn:ietf:params:scim:schemas:extension:sap:2.0:User"`
}

type Name struct {
	GivenName  string `json:"givenName"`
	FamilyName string `json:"familyName"`
}

type Email struct {
	Value   string `json:"value"`
	Primary bool   `json:"primary"`
}

// SAPUser is SAP's extension of the SCIM user.
type SAPUser struct {
	// UserID is the user id IAS shows, like P123456.
	UserID string `json:"userId"`
}

// Email is the primary email, or the only one.
func (u User) Email() string {
	for _, e := range u.Emails {
		if e.Primary {
			return e.Value
		}
	}
	if len(u.Emails) == 1 {
		return u.Emails[0].Value
	}
	return ""
}

// Attribute is the value of one of the Attr attributes.
func (u User) Attribute(attr string) string {
	switch attr {
	case AttrEmail:
		return u.Email()
	case AttrUserID:
		return u.SAP.UserID
	case AttrUserUUID:
		return u.ID
	}
	return ""
}

// User finds a user by one of the Attr attributes. found is false if there is
// no such user; more than one is an error.
func (c *SCIM) User(ctx context.Context, attr, value string) (User, bool, error) {
	var filter string
	switch attr {
	case AttrUserUUID:
		var u User
		err := c.get(ctx, "/scim/Users/"+url.PathEscape(value), &u)
		if IsNotFound(err) {
			return User{}, false, nil
		}
		return u, err == nil, err
	case AttrUserID:
		filter = sapExtension + ":userId eq "
	case AttrEmail:
		filter = "emails.value eq "
	default:
		return User{}, false, fmt.Errorf("unknown user attribute %q", attr)
	}
	quoted, err := json.Marshal(value)
	if err != nil {
		return User{}, false, err
	}
	var list struct {
		Resources []User `json:"Resources"`
	}
	if err := c.get(ctx, "/scim/Users?"+url.Values{"filter": {filter + string(quoted)}}.Encode(), &list); err != nil {
		return User{}, false, err
	}
	switch len(list.Resources) {
	case 0:
		return User{}, false, nil
	case 1:
		return list.Resources[0], true, nil
	}
	return User{}, false, fmt.Errorf("%d users have the same %s", len(list.Resources), attr)
}

// statusError is a non-2xx answer.
type statusError struct {
	path   string
	status int
	body   string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("GET %s: %d: %s", e.path, e.status, e.body)
}

// IsNotFound tells whether the answer was 404.
func IsNotFound(err error) bool {
	var se *statusError
	return errors.As(err, &se) && se.status == http.StatusNotFound
}

func (c *SCIM) get(ctx context.Context, path string, out any) error {
	return getJSON(ctx, c.http, c.baseURL, path, out)
}

// getJSON reads a 200 answer into out. Errors name the path only: the query can
// hold an email, and errors end up in logs.
func getJSON(ctx context.Context, hc *http.Client, baseURL, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path, nil)
	if err != nil {
		return err
	}
	path, _, _ = strings.Cut(path, "?")
	resp, err := hc.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("GET %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return &statusError{path: path, status: resp.StatusCode, body: string(msg)}
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
