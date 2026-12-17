/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package openfga

import (
	"context"
	"time"

	"github.com/platform-mesh/contrib-eventing/internal/keycloak"
	"github.com/platform-mesh/contrib-eventing/internal/sci"

	"k8s.io/apimachinery/pkg/util/cache"
)

// Profile is what the identity provider knows about a user besides the id.
type Profile struct {
	Email     string
	FirstName string
	LastName  string
}

// ProfileLookup finds the profile of a user of an org. Unknown users give an
// empty profile and no error.
type ProfileLookup interface {
	Profile(ctx context.Context, org, userID string) (Profile, error)
}

// KeycloakProfiles reads profiles from the org's Keycloak realm. The user id
// is what the platform's user claim has: the username for email, the Keycloak
// id for sub.
type KeycloakProfiles struct {
	Users *keycloak.Users
	// UserClaim is email or sub.
	UserClaim string
}

func (k *KeycloakProfiles) Profile(ctx context.Context, org, userID string) (Profile, error) {
	var (
		u     keycloak.User
		found bool
		err   error
	)
	if k.UserClaim == claimSub {
		u, found, err = k.Users.ByID(ctx, org, userID)
	} else {
		u, found, err = k.Users.ByUsername(ctx, org, userID)
	}
	if err != nil || !found {
		return Profile{}, err
	}
	return Profile{Email: u.Email, FirstName: u.FirstName, LastName: u.LastName}, nil
}

// SCIProfiles reads profiles from the user directory of SAP Cloud Identity
// Services, one tenant for all orgs. Like keycloak.Users it remembers only users
// that were found and have a name.
type SCIProfiles struct {
	scim *sci.SCIM
	// attribute is the IAS attribute that is the platform's user id.
	attribute string
	ttl       time.Duration
	cache     *cache.LRUExpireCache
}

const sciCacheSize = 10000

func NewSCIProfiles(scim *sci.SCIM, attribute string, ttl time.Duration) *SCIProfiles {
	return &SCIProfiles{scim: scim, attribute: attribute, ttl: ttl, cache: cache.NewLRUExpireCache(sciCacheSize)}
}

func (s *SCIProfiles) Profile(ctx context.Context, _, userID string) (Profile, error) {
	if p, ok := s.cache.Get(userID); ok {
		return p.(Profile), nil
	}
	u, found, err := s.scim.User(ctx, s.attribute, userID)
	if err != nil || !found {
		return Profile{}, err
	}
	p := Profile{Email: u.Email(), FirstName: u.Name.GivenName, LastName: u.Name.FamilyName}
	if s.ttl > 0 && (p.FirstName != "" || p.LastName != "") {
		s.cache.Add(userID, p, s.ttl)
	}
	return p, nil
}
