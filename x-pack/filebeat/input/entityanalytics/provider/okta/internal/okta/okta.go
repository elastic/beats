// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// Package okta provides Okta API support.
package okta

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/elastic/beats/v7/pkg/logp"
)

// ISO8601 is the time format accepted by Okta queries.
const ISO8601 = "2006-01-02T15:04:05.000Z"

// User is an Okta user's details.
//
// See https://developer.okta.com/docs/reference/api/users/#user-properties for details.
type User struct {
	ID                    string         `json:"id"`
	Status                string         `json:"status"`
	Created               time.Time      `json:"created"`
	Activated             time.Time      `json:"activated"`
	StatusChanged         *time.Time     `json:"statusChanged,omitempty"`
	LastLogin             *time.Time     `json:"lastLogin,omitempty"`
	LastUpdated           time.Time      `json:"lastUpdated"`
	PasswordChanged       *time.Time     `json:"passwordChanged,omitempty"`
	Type                  map[string]any `json:"type"`
	TransitioningToStatus *string        `json:"transitioningToStatus,omitempty"`
	Profile               map[string]any `json:"profile"`
	Credentials           *Credentials   `json:"credentials,omitempty"`
	Links                 HAL            `json:"_links,omitempty"` // See https://developer.okta.com/docs/reference/api/users/#links-object for details.
	Embedded              map[string]any `json:"_embedded,omitempty"`
}

// Credentials is a redacted Okta user's credential details. Only the credential provider is retained.
//
// See https://developer.okta.com/docs/reference/api/users/#credentials-object for details.
type Credentials struct {
	Password         *struct{} `json:"password,omitempty"`          // Contains "value"; omit but mark.
	RecoveryQuestion *struct{} `json:"recovery_question,omitempty"` // Contains "question" and "answer"; omit but mark.
	Provider         Provider  `json:"provider"`
}

// Provider is an Okta credential provider.
//
// See https://developer.okta.com/docs/reference/api/users/#provider-object for details.
type Provider struct {
	Type string  `json:"type"`
	Name *string `json:"name,omitempty"`
}

// Group is an Okta user group.
//
// See https://developer.okta.com/docs/reference/api/users/#request-parameters-8 (no anchor exists on the page for this endpoint) for details.
type Group struct {
	ID      string         `json:"id"`
	Profile map[string]any `json:"profile"`

	// The fields below are returned by the org-wide group listing but not by
	// the per-user membership endpoint. They are pointers so that a group
	// parsed from a user's membership marshals exactly as it did before,
	// leaving user documents unchanged.
	Type                  string     `json:"type,omitempty"`
	ObjectClass           []string   `json:"objectClass,omitempty"`
	Created               *time.Time `json:"created,omitempty"`
	LastUpdated           *time.Time `json:"lastUpdated,omitempty"`
	LastMembershipUpdated *time.Time `json:"lastMembershipUpdated,omitempty"`
}

// Factor is an Okta identity factor description.
//
// See https://developer.okta.com/docs/api/openapi/okta-management/management/tag/UserFactor/#tag/UserFactor/operation/listFactors.
type Factor struct {
	ID          string         `json:"id"`
	FactorType  string         `json:"factorType"`
	Provider    string         `json:"provider"`
	VendorName  string         `json:"vendorName"`
	Status      string         `json:"status"`
	Created     time.Time      `json:"created"`
	LastUpdated time.Time      `json:"lastUpdated"`
	Profile     map[string]any `json:"profile"`
	Links       HAL            `json:"_links,omitempty"`
	Embedded    map[string]any `json:"_embedded,omitempty"`
}

// Role is an Okta user role description.
//
// See https://developer.okta.com/docs/api/openapi/okta-management/management/tag/RoleAssignmentAUser/#tag/RoleAssignmentAUser/operation/listAssignedRolesForUser
// and https://developer.okta.com/docs/api/openapi/okta-management/management/tag/RoleAssignmentBGroup/#tag/RoleAssignmentBGroup/operation/listGroupAssignedRoles.
type Role struct {
	ID             string       `json:"id"`
	RoleID         string       `json:"role,omitempty"` // role definition ID; present for CUSTOM roles
	Label          string       `json:"label"`
	Type           string       `json:"type"`
	Status         string       `json:"status"`
	Created        time.Time    `json:"created"`
	LastUpdated    time.Time    `json:"lastUpdated"`
	AssignmentType string       `json:"assignmentType"`
	Links          HAL          `json:"_links"`
	Permissions    []Permission `json:"permissions,omitempty"`
}

// Permission is an Okta role permission.
//
// See https://developer.okta.com/docs/api/openapi/okta-management/management/tags/roleecustompermission.
type Permission struct {
	Label       string    `json:"label"`
	Created     time.Time `json:"created"`
	LastUpdated time.Time `json:"lastUpdated"`
	Links       HAL       `json:"_links,omitempty"`
}

// App is an Okta application. Only the fields needed to recognise an
// application and report which one granted a role are retained.
//
// See https://developer.okta.com/docs/api/openapi/okta-management/management/tag/Application/#tag/Application/operation/listApplications for details.
type App struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Label      string      `json:"label"`
	Status     string      `json:"status"`
	SignOnMode string      `json:"signOnMode"`
	Settings   AppSettings `json:"settings"`
}

// AppSettings holds the application-specific configuration. For a cloud
// federation application this is where the role mapping lives.
type AppSettings struct {
	App AppConfig `json:"app"`
}

// AppConfig is the role mapping configuration of a cloud federation
// application. The two modes it describes store roles in completely
// different places, see GroupRoleMapper.
type AppConfig struct {
	// UseGroupMapping selects how roles are expressed. When true, a role is
	// derived from the group's NAME via GroupFilter and RoleValuePattern and
	// nothing is stored per assignment. When false, roles are set on each
	// individual assignment profile instead.
	UseGroupMapping bool `json:"useGroupMapping"`
	// GroupFilter matches group names, capturing the parts that are
	// substituted into RoleValuePattern. Okta writes named captures in its
	// own "(?{{name}}...)" form rather than Go's "(?P<name>...)".
	GroupFilter string `json:"groupFilter"`
	// RoleValuePattern is the role value to emit, with "${name}" references
	// to the captures in GroupFilter.
	RoleValuePattern string `json:"roleValuePattern"`
	// JoinAllRoles grants every matching role rather than letting the user
	// choose one at sign-in. It does not change which roles a group confers.
	JoinAllRoles bool `json:"joinAllRoles"`
}

// AppGroupAssignment is an application's assignment to a group. ID is the
// group's ID. Profile carries the application-specific attributes, which for
// a cloud federation application is where the roles it grants are held.
//
// See https://developer.okta.com/docs/api/openapi/okta-management/management/tag/ApplicationGroups/#tag/ApplicationGroups/operation/listApplicationGroupAssignments for details.
type AppGroupAssignment struct {
	ID      string         `json:"id"`
	Profile map[string]any `json:"profile,omitempty"`
}

// oktaNamedCapture matches Okta's "(?{{name}}" named capture opening, which
// is not valid Go regexp syntax and has to be rewritten before compiling.
var oktaNamedCapture = regexp.MustCompile(`\(\?\{\{(\w+)\}\}`)

// GroupRoleMapper derives the roles a group confers from the group's name,
// using a cloud federation application's own filter and pattern.
//
// This is the only mechanism such an application has for expressing
// group-to-role mapping: with group mapping enabled it stores nothing on the
// group assignment, and typically removes the explicit assignment entirely,
// so the group's name is the whole record.
type GroupRoleMapper struct {
	appID    string
	appName  string
	appLabel string
	re       *regexp.Regexp
	pattern  string
}

// NewGroupRoleMapper compiles an application's group filter. It returns a nil
// mapper and no error when the application has no usable mapping configured,
// so a caller can skip it without treating that as a failure.
func NewGroupRoleMapper(app App) (*GroupRoleMapper, error) {
	cfg := app.Settings.App
	if !cfg.UseGroupMapping || cfg.GroupFilter == "" || cfg.RoleValuePattern == "" {
		return nil, nil
	}
	expr := oktaNamedCapture.ReplaceAllString(cfg.GroupFilter, "(?P<$1>")
	re, err := regexp.Compile("^" + expr + "$")
	if err != nil {
		return nil, fmt.Errorf("compiling group filter for app %s: %w", app.ID, err)
	}
	return &GroupRoleMapper{
		appID: app.ID, appName: app.Name, appLabel: app.Label,
		re: re, pattern: cfg.RoleValuePattern,
	}, nil
}

// Assignment returns the application assignment a group's name earns it, or
// nil when the name does not match the application's filter and the group
// therefore confers nothing.
func (m *GroupRoleMapper) Assignment(groupName string) *AppAssignment {
	if m == nil {
		return nil
	}
	match := m.re.FindStringSubmatch(groupName)
	if match == nil {
		return nil
	}
	value := m.pattern
	for i, name := range m.re.SubexpNames() {
		if name == "" || i >= len(match) {
			continue
		}
		value = strings.ReplaceAll(value, "${"+name+"}", match[i])
	}
	return &AppAssignment{
		AppID:    m.appID,
		AppName:  m.appName,
		AppLabel: m.appLabel,
		Profile:  map[string]any{"role": value, "derived_from": "group_name"},
		Roles:    NormalizeSAMLRoles(map[string]any{"role": value}),
	}
}

// AppAssignment is an application assignment as published on a group
// document. Profile is the assignment profile verbatim, and Roles is the
// normalised set of roles the assignment grants, see NormalizeSAMLRoles.
type AppAssignment struct {
	AppID    string         `json:"app_id"`
	AppName  string         `json:"app_name"`
	AppLabel string         `json:"app_label,omitempty"`
	Profile  map[string]any `json:"profile,omitempty"`
	Roles    []string       `json:"roles,omitempty"`
}

// Device is an Okta device's details.
//
// See https://developer.okta.com/docs/api/openapi/okta-management/management/tag/Device/#tag/Device/operation/listDevices for details
type Device struct {
	Created             time.Time         `json:"created"`
	ID                  string            `json:"id"`
	LastUpdated         time.Time         `json:"lastUpdated"`
	Profile             map[string]any    `json:"profile"`
	ResourceAlternateID string            `json:"resourceAlternateID"`
	ResourceDisplayName DeviceDisplayName `json:"resourceDisplayName"`
	ResourceID          string            `json:"resourceID"`
	ResourceType        string            `json:"resourceType"`
	Status              string            `json:"status"`
	Links               HAL               `json:"_links,omitempty"` // See https://developer.okta.com/docs/reference/api/users/#links-object for details.

	// Users is the set of users associated with the device.
	// It is not part of the list devices API return, but can
	// be populated by a call to GetDeviceUsers.
	Users []User `json:"users,omitempty"`
}

// DeviceDisplayName is an Okta device's annotated display name.
//
// See https://developer.okta.com/docs/api/openapi/okta-management/management/tag/Device/#tag/Device/operation/listDevices for details
type DeviceDisplayName struct {
	Sensitive bool   `json:"sensitive"`
	Value     string `json:"value"`
}

// HAL is a JSON Hypertext Application Language object.
//
// See https://datatracker.ietf.org/doc/html/draft-kelly-json-hal-06 for details.
type HAL map[string]any

// Response is a set of omit options specifying a part of the response to omit.
//
// See https://developer.okta.com/docs/reference/api/users/#content-type-header-fields-2 for details.
type Response uint8

const (
	// Omit the credentials sub-object from the response.
	OmitCredentials Response = 1 << iota

	// Omit the following HAL links from the response:
	// Change Password, Change Recovery Question, Forgot Password, Reset Password, Reset Factors, Unlock.
	OmitCredentialsLinks

	// Omit the transitioningToStatus field from the response.
	OmitTransitioningToStatus

	OmitNone Response = 0
)

var oktaResponse = [...]string{
	"omitCredentials",
	"omitCredentialsLinks",
	"omitTransitioningToStatus",
}

func (o Response) String() string {
	if o == OmitNone {
		return ""
	}
	var buf strings.Builder
	buf.WriteString("okta-response=")
	var n int
	for i, s := range &oktaResponse {
		if o&(1<<i) != 0 {
			if n != 0 {
				buf.WriteByte(',')
			}
			buf.WriteString(s)
			n++
		}
	}
	return buf.String()
}

// GetUserDetails returns Okta user details using the list users API endpoint. host is the
// Okta user domain and key is the API token to use for the query. If user is not empty,
// details for the specific user are returned, otherwise a list of all users is returned.
// The query parameter holds queries as described in https://developer.okta.com/docs/reference/user-query/
// with the query syntax described at https://developer.okta.com/docs/reference/core-okta-api/#filter.
// Parts of the response may be omitted using the omit parameter.
//
// The provided rate limiter must allow at least request and will be updated with the
// response's X-Rate-Limit headers. Details for rate limits are available at
// https://help.okta.com/en-us/Content/Topics/Security/API-rate-limits.htm
// and account rate limits and windows can be seen on the Okta admin dashboard at
// https://${yourOktaDomain}/reports/rate-limit.
//
// See https://developer.okta.com/docs/reference/api/users/#list-users for details.
func GetUserDetails(ctx context.Context, cli *http.Client, host, key, user string, query url.Values, omit Response, lim *RateLimiter, log *logp.Logger) ([]User, http.Header, error) {
	var endpoint, path string
	if user == "" {
		endpoint = "/api/v1/users"
		path = endpoint
	} else {
		endpoint = "/api/v1/users/{user}"
		path = strings.Replace(endpoint, "{user}", user, 1)
	}

	u := &url.URL{
		Scheme:   "https",
		Host:     host,
		Path:     path,
		RawQuery: query.Encode(),
	}
	return getDetails[User](ctx, cli, u, endpoint, key, user == "", omit, lim, log)
}

// GetUserFactors returns Okta user factors using the users API endpoint. host is the
// Okta user domain and key is the API token to use for the query. user must not be empty.
//
// See GetUserDetails for details of the query and rate limit parameters.
//
// See https://developer.okta.com/docs/api/openapi/okta-management/management/tag/UserFactor/#tag/UserFactor/operation/listFactors.
func GetUserFactors(ctx context.Context, cli *http.Client, host, key, user string, lim *RateLimiter, log *logp.Logger) ([]Factor, http.Header, error) {
	if user == "" {
		return nil, nil, errors.New("no user specified")
	}

	const endpoint = "/api/v1/users/{user}/factors"
	path := strings.Replace(endpoint, "{user}", user, 1)

	u := &url.URL{
		Scheme: "https",
		Host:   host,
		Path:   path,
	}
	return getDetails[Factor](ctx, cli, u, endpoint, key, true, OmitNone, lim, log)
}

// GetUserRoles returns Okta user roles using the users API endpoint. host is the
// Okta user domain and key is the API token to use for the query. user must not be empty.
//
// See GetUserDetails for details of the query and rate limit parameters.
//
// See https://developer.okta.com/docs/api/openapi/okta-management/management/tag/RoleAssignmentBGroup/#tag/RoleAssignmentBGroup/operation/listGroupAssignedRoles.
func GetUserRoles(ctx context.Context, cli *http.Client, host, key, user string, lim *RateLimiter, log *logp.Logger) ([]Role, http.Header, error) {
	if user == "" {
		return nil, nil, errors.New("no user specified")
	}

	const endpoint = "/api/v1/users/{user}/roles"
	path := strings.Replace(endpoint, "{user}", user, 1)

	u := &url.URL{
		Scheme: "https",
		Host:   host,
		Path:   path,
	}
	return getDetails[Role](ctx, cli, u, endpoint, key, true, OmitNone, lim, log)
}

// GetUserGroupDetails returns Okta group details using the users API endpoint. host is the
// Okta user domain and key is the API token to use for the query. user must not be empty.
//
// See GetUserDetails for details of the query and rate limit parameters.
//
// See https://developer.okta.com/docs/reference/api/users/#request-parameters-8 (no anchor exists on the page for this endpoint) for details.
func GetUserGroupDetails(ctx context.Context, cli *http.Client, host, key, user string, lim *RateLimiter, log *logp.Logger) ([]Group, http.Header, error) {
	if user == "" {
		return nil, nil, errors.New("no user specified")
	}

	const endpoint = "/api/v1/users/{user}/groups"
	path := strings.Replace(endpoint, "{user}", user, 1)

	u := &url.URL{
		Scheme: "https",
		Host:   host,
		Path:   path,
	}
	return getDetails[Group](ctx, cli, u, endpoint, key, true, OmitNone, lim, log)
}

// GetGroups returns Okta groups for the whole org using the list groups API
// endpoint. host is the Okta domain and key is the API token to use for the
// query. Unlike GetUserGroupDetails this sees groups that have no members, and
// the response carries the group's type and timestamps.
//
// See GetUserDetails for details of the query and rate limit parameters.
//
// See https://developer.okta.com/docs/api/openapi/okta-management/management/tag/Group/#tag/Group/operation/listGroups for details.
func GetGroups(ctx context.Context, cli *http.Client, host, key string, query url.Values, lim *RateLimiter, log *logp.Logger) ([]Group, http.Header, error) {
	const endpoint = "/api/v1/groups"

	u := &url.URL{
		Scheme:   "https",
		Host:     host,
		Path:     endpoint,
		RawQuery: query.Encode(),
	}
	return getDetails[Group](ctx, cli, u, endpoint, key, true, OmitNone, lim, log)
}

// GetApps returns the org's applications using the list applications API
// endpoint. host is the Okta domain and key is the API token to use for the
// query. Pass a query with a "filter" of `name eq "amazon_aws"` to restrict
// the listing to a single application type.
//
// See GetUserDetails for details of the query and rate limit parameters.
//
// See https://developer.okta.com/docs/api/openapi/okta-management/management/tag/Application/#tag/Application/operation/listApplications for details.
func GetApps(ctx context.Context, cli *http.Client, host, key string, query url.Values, lim *RateLimiter, log *logp.Logger) ([]App, http.Header, error) {
	const endpoint = "/api/v1/apps"

	u := &url.URL{
		Scheme:   "https",
		Host:     host,
		Path:     endpoint,
		RawQuery: query.Encode(),
	}
	return getDetails[App](ctx, cli, u, endpoint, key, true, OmitNone, lim, log)
}

// GetAppGroupAssignments returns the groups assigned to an application, with
// the assignment profile that holds whatever the application grants them.
// host is the Okta domain and key is the API token to use for the query. app
// must not be empty.
//
// See GetUserDetails for details of the query and rate limit parameters.
//
// See https://developer.okta.com/docs/api/openapi/okta-management/management/tag/ApplicationGroups/#tag/ApplicationGroups/operation/listApplicationGroupAssignments for details.
func GetAppGroupAssignments(ctx context.Context, cli *http.Client, host, key, app string, query url.Values, lim *RateLimiter, log *logp.Logger) ([]AppGroupAssignment, http.Header, error) {
	if app == "" {
		return nil, nil, errors.New("no app specified")
	}

	const endpoint = "/api/v1/apps/{app}/groups"
	path := strings.Replace(endpoint, "{app}", app, 1)

	u := &url.URL{
		Scheme:   "https",
		Host:     host,
		Path:     path,
		RawQuery: query.Encode(),
	}
	return getDetails[AppGroupAssignment](ctx, cli, u, endpoint, key, true, OmitNone, lim, log)
}

// NormalizeSAMLRoles extracts role identifiers from an application assignment
// profile. A cloud federation application records roles in one of two shapes,
// and both have to be handled:
//
//   - a comma joined pair of the role and the identity provider, in which case
//     only the role half is wanted
//   - a bare role name, which cannot be resolved to a full identifier without
//     the account it belongs to, and is returned unchanged for the consumer to
//     assemble
//
// Values are returned in the order encountered, without duplicates.
func NormalizeSAMLRoles(profile map[string]any) []string {
	if profile == nil {
		return nil
	}
	var raw []string
	for _, key := range []string{"role", "samlRoles", "roles", "awsRoles"} {
		switch v := profile[key].(type) {
		case string:
			raw = append(raw, v)
		case []any:
			for _, e := range v {
				if s, ok := e.(string); ok {
					raw = append(raw, s)
				}
			}
		case []string:
			raw = append(raw, v...)
		}
	}

	seen := make(map[string]bool, len(raw))
	var out []string
	for _, value := range raw {
		for _, part := range strings.Split(value, ",") {
			part = strings.TrimSpace(part)
			// The identity provider half of a pair is not a role.
			if part == "" || strings.Contains(part, ":saml-provider/") {
				continue
			}
			if !seen[part] {
				seen[part] = true
				out = append(out, part)
			}
		}
	}
	return out
}

// GetUserDevices returns Okta device details for devices enrolled by the provided user
// using the list user devices API. host is the Okta user domain and key is the API
// token to use for the query. user must not be empty.
//
// See GetUserDetails for details of the query and rate limit parameters.
//
// See https://developer.okta.com/docs/api/openapi/okta-management/management/tags/userresources/other/listuserdevices for details.
func GetUserDevices(ctx context.Context, cli *http.Client, host, key, user string, lim *RateLimiter, log *logp.Logger) ([]Device, http.Header, error) {
	if user == "" {
		return nil, nil, errors.New("no user specified")
	}

	const endpoint = "/api/v1/users/{user}/devices"
	path := strings.Replace(endpoint, "{user}", user, 1)

	u := &url.URL{
		Scheme: "https",
		Host:   host,
		Path:   path,
	}
	return getDetails[Device](ctx, cli, u, endpoint, key, true, OmitNone, lim, log)
}

// GetGroupRoles returns Okta group roles using the groups API endpoint. host is the
// Okta user domain and key is the API token to use for the query. group must not be empty.
//
// See GetUserDetails for details of the query and rate limit parameters.
//
// See https://developer.okta.com/docs/api/openapi/okta-management/management/tag/RoleAssignmentBGroup/#tag/RoleAssignmentBGroup/operation/listGroupAssignedRoles.
func GetGroupRoles(ctx context.Context, cli *http.Client, host, key, group string, lim *RateLimiter, log *logp.Logger) ([]Role, http.Header, error) {
	if group == "" {
		return nil, nil, errors.New("no group specified")
	}

	const endpoint = "/api/v1/groups/{group}/roles"
	path := strings.Replace(endpoint, "{group}", group, 1)

	u := &url.URL{
		Scheme: "https",
		Host:   host,
		Path:   path,
	}
	return getDetails[Role](ctx, cli, u, endpoint, key, true, OmitNone, lim, log)
}

// GetRolePermissions returns the permissions for an Okta role using the IAM roles API endpoint.
// host is the Okta user domain and key is the API token to use for the query. roleID must not be empty.
//
// This call requires the okta.roles.read OAuth2 scope and only applies to custom roles (type CUSTOM).
//
// See https://developer.okta.com/docs/api/openapi/okta-management/management/tags/roleecustompermission.
func GetRolePermissions(ctx context.Context, cli *http.Client, host, key, roleID string, lim *RateLimiter, log *logp.Logger) ([]Permission, http.Header, error) {
	if roleID == "" {
		return nil, nil, errors.New("no role ID specified")
	}

	const endpoint = "/api/v1/iam/roles/{roleId}/permissions"
	path := strings.Replace(endpoint, "{roleId}", roleID, 1)

	u := &url.URL{
		Scheme: "https",
		Host:   host,
		Path:   path,
	}
	// The permissions endpoint returns {"permissions":[...]} not a plain JSON array,
	// so we use permissionsWrapper with all=false to let getDetails unmarshal it as a
	// single object, then unwrap the slice.
	result, h, err := getDetails[permissionsWrapper](ctx, cli, u, endpoint, key, false, OmitNone, lim, log)
	if err != nil || len(result) == 0 {
		return nil, h, err
	}
	return result[0].Permissions, h, nil
}

// GetDeviceDetails returns Okta device details using the list devices API endpoint. host is the
// Okta user domain and key is the API token to use for the query. If device is not empty,
// details for the specific device are returned, otherwise a list of all devices is returned.
//
// See GetUserDetails for details of the query and rate limit parameters.
//
// See https://developer.okta.com/docs/api/openapi/okta-management/management/tag/Device/#tag/Device/operation/listDevices for details.
func GetDeviceDetails(ctx context.Context, cli *http.Client, host, key, device string, query url.Values, lim *RateLimiter, log *logp.Logger) ([]Device, http.Header, error) {
	var endpoint string
	var path string
	if device == "" {
		endpoint = "/api/v1/devices"
		path = endpoint
	} else {
		endpoint = "/api/v1/devices/{device}"
		path = strings.Replace(endpoint, "{device}", device, 1)
	}

	u := &url.URL{
		Scheme:   "https",
		Host:     host,
		Path:     path,
		RawQuery: query.Encode(),
	}
	return getDetails[Device](ctx, cli, u, endpoint, key, device == "", OmitNone, lim, log)
}

// GetDeviceUsers returns Okta user details for users associated with the provided device identifier
// using the list device users API. host is the Okta user domain and key is the API token to use for
// the query. If device is empty, a nil User slice and header is returned, without error.
//
// See GetUserDetails for details of the query and rate limit parameters.
//
// See https://developer.okta.com/docs/api/openapi/okta-management/management/tag/Device/#tag/Device/operation/listDeviceUsers for details.
func GetDeviceUsers(ctx context.Context, cli *http.Client, host, key, device string, query url.Values, omit Response, lim *RateLimiter, log *logp.Logger) ([]User, http.Header, error) {
	if device == "" {
		// No user associated with a null device. Not an error.
		return nil, nil, nil
	}

	const endpoint = "/api/v1/devices/{device}/users"
	path := strings.Replace(endpoint, "{device}", device, 1)

	u := &url.URL{
		Scheme:   "https",
		Host:     host,
		Path:     path,
		RawQuery: query.Encode(),
	}
	du, h, err := getDetails[devUser](ctx, cli, u, endpoint, key, true, omit, lim, log)
	if err != nil {
		return nil, h, err
	}
	users := make([]User, len(du))
	for i, du := range du {
		users[i] = du.User
	}
	return users, h, nil
}

// SupervisedUser holds the subset of Okta user fields used for the supervises enrichment.
type SupervisedUser struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	// Username is the Okta login field from the user profile, which serves as the unique
	// identifier used for authentication — equivalent to a username.
	// See https://developer.okta.com/docs/reference/api/users/#default-profile-properties for details.
	Username string `json:"username"`
}

// entity is an Okta entity analytics entity.
type entity interface {
	User | Group | Role | Factor | Device | devUser | permissionsWrapper | App | AppGroupAssignment
}

// permissionsWrapper is used to deserialise the /api/v1/iam/roles/{roleId}/permissions
// response, which returns {"permissions":[...]} rather than a plain JSON array.
type permissionsWrapper struct {
	Permissions []Permission `json:"permissions"`
}

type devUser struct {
	User `json:"user"`
}

// getDetails returns Okta details using the API endpoint in u. host is the Okta
// user domain and key is the API token to use for the query. If all is false, details
// for the specific user are returned, otherwise a list of all users is returned.
//
// See GetUserDetails for details of the query and rate limit parameters.
func getDetails[E entity](ctx context.Context, cli *http.Client, u *url.URL, endpoint string, key string, all bool, omit Response, lim *RateLimiter, log *logp.Logger) ([]E, http.Header, error) {
	url := u.String()
	retryCount := 0
	const maxRetries = 5

	for {
		if retryCount > maxRetries {
			return nil, nil, fmt.Errorf("maximum retries (%d) finished without success", maxRetries)
		}
		if retryCount > 0 {
			log.Warnw("retrying...", "retry", retryCount, "max", maxRetries)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("Accept", "application/json")
		contentType := "application/json"
		if omit != OmitNone {
			contentType += "; " + omit.String()
		}
		req.Header.Set("Content-Type", contentType)

		// Set Authorization header based on authentication method
		if key != "" {
			// API token authentication
			req.Header.Set("Authorization", fmt.Sprintf("SSWS %s", key))
		}
		// For OAuth2, the Authorization header is automatically set by the OAuth2 client

		err = lim.Wait(ctx, endpoint, u, log)
		if err != nil {
			return nil, nil, err
		}

		var (
			resp *http.Response
			body bytes.Buffer
		)
		err = func() error {
			resp, err = cli.Do(req) //nolint:bodyclose // closed in the closure; resp is captured so the linter can't trace it
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			err = lim.Update(endpoint, resp.Header, log)
			if err != nil {
				io.Copy(io.Discard, resp.Body) //nolint:errcheck // this is a discard; we don't care about the error
				return err
			}

			if resp.StatusCode == http.StatusTooManyRequests {
				return nil
			}

			n, err := io.Copy(&body, resp.Body)
			if err != nil {
				return err
			}
			if n == 0 {
				return errors.New("empty response body")
			}

			return nil
		}()
		if err != nil {
			return nil, nil, err
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			log.Warnw("received 429 Too Many Requests")
			retryCount++
			continue
		}

		if resp.StatusCode != http.StatusOK {
			return nil, resp.Header, recoverError(body.Bytes())
		}

		if all {
			// List all entities.
			var e []E
			err = json.Unmarshal(body.Bytes(), &e)
			if err != nil {
				err = recoverError(body.Bytes())
			}
			return e, resp.Header, err
		}
		// Get single entity's details.
		var e [1]E
		err = json.Unmarshal(body.Bytes(), &e[0])
		if err != nil {
			err = recoverError(body.Bytes())
		}
		return e[:], resp.Header, err
	}
}

// recoverError returns an error based on the returned Okta API error. Error
// detection here depends on Okta errors being a JSON object while we are
// requesting a JSON array.
func recoverError(msg []byte) error {
	var e Error
	err := json.Unmarshal(msg, &e)
	if err != nil {
		return err
	}
	return &e
}

// Error is an Okta API error value.
type Error struct {
	Code    string  `json:"errorCode,omitempty"`
	Summary string  `json:"errorSummary,omitempty"`
	Link    string  `json:"errorLink,omitempty"`
	ID      string  `json:"errorId,omitempty"`
	Causes  []Error `json:"errorCauses,omitempty"`
}

func (e *Error) Error() string {
	summary := strings.ToLower(strings.TrimRight(e.Summary, "."))
	if len(e.Causes) == 0 {
		return summary
	}
	causes := make([]string, len(e.Causes))
	for i, c := range e.Causes {
		causes[i] = c.Error()
	}
	return fmt.Sprintf("%s: %s", summary, strings.Join(causes, ","))
}

// Next returns the next URL query for a pagination sequence. If no further
// page is available, Next returns io.EOF.
func Next(h http.Header) (query url.Values, err error) {
	for _, v := range h.Values("link") {
		f := strings.Split(v, ";")
		if len(f) == 1 {
			continue
		}
		for _, p := range f[1:] {
			_, rel, ok := strings.Cut(p, "rel")
			if !ok {
				continue
			}
			_, rel, ok = strings.Cut(rel, "=")
			if !ok {
				continue
			}
			if strings.HasPrefix(strings.TrimSpace(rel), `"next"`) {
				u, err := url.Parse(strings.TrimFunc(f[0], func(r rune) bool { return r == '<' || r == '>' }))
				if err != nil {
					return nil, err
				}
				return u.Query(), nil
			}
		}
	}
	return nil, io.EOF
}
