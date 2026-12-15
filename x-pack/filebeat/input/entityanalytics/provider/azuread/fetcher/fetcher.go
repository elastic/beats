// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// Package fetcher provides an interface for retrieving identity assets from
// Azure Active Directory.
package fetcher

import (
	"context"
<<<<<<< HEAD

	"github.com/gofrs/uuid/v5"
=======
	"errors"
	"uuid"
>>>>>>> 295d3d6 (x-pack/filebeat/input/entityanalytics/provider/azuread: replace state on full sync, retry requests (#55194))

	"github.com/elastic/beats/v7/pkg/logp"
)

// ErrDeltaExpired is returned, wrapped, when Azure Active Directory no longer
// accepts a delta link. The query must then be started again without it.
var ErrDeltaExpired = errors.New("delta link expired")

// Fetcher provides an interface for retrieving identity assets, such as users
// and groups, from Azure Active Directory.
type Fetcher interface {
	// Groups fetches groups from Azure Active Directory. It may take an
	// optional deltaLink string, which is a URL that can be used to resume
	// from the last query. A slice of Groups and a new delta link may be
	// returned, or an error if a failure occurred.
	Groups(ctx context.Context, deltaLink string) ([]*Group, string, error)

	// Users fetches users from Azure Active Directory. It may take an
	// optional deltaLink string, which is a URL that can be used to resume
	// from the last query. A slice of Users and a new delta link may be
	// returned, or an error if a failure occurred.
	Users(ctx context.Context, deltaLink string) ([]*User, string, error)

	// Devices fetches devices from Azure Active Directory. It may take an
	// optional deltaLink string, which is a URL that can be used to resume
	// from the last query. A slice of Devices and a new delta link may be
	// returned, or an error if a failure occurred.
	Devices(ctx context.Context, deltaLink string) ([]*Device, string, error)

	// UserMFADetails fetches MFA registration details for all users from the
	// /reports/authenticationMethods/userRegistrationDetails endpoint. A map
	// from user UUID to MFARegistrationDetails is returned, or an error if a
	// failure occurred. This endpoint does not support delta queries.
	UserMFADetails(ctx context.Context) (map[uuid.UUID]*MFARegistrationDetails, error)

	// UserSignInActivity fetches sign-in activity for all users from the
	// /users?$select=id,signInActivity endpoint. A map from user UUID to
	// SignInActivityDetails is returned, or an error if a failure occurred.
	// This endpoint does not support delta queries.
	UserSignInActivity(ctx context.Context) (map[uuid.UUID]*SignInActivityDetails, error)

	// SetLogger sets the logger on the Fetcher.
	SetLogger(logger *logp.Logger)
}
