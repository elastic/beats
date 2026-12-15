// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// This file was contributed to by generative AI

// Package azuread provides an identity asset provider for Azure Active Directory.
package azuread

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gofrs/uuid/v5"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/pkg/paths"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/internal/collections"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/internal/kvstore"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider/azuread/authenticator"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider/azuread/authenticator/oauth2"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider/azuread/fetcher"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider/azuread/fetcher/graph"
	"github.com/elastic/go-concert/ctxtool"
)

func init() {
	if err := provider.Register(Name, New); err != nil {
		panic(err)
	}
}

// Name of this provider.
const Name = "azure-ad"

// FullName of this provider, including the input name. Prefer using this
// value for full context, especially if the input name isn't present in an
// adjacent log field.
const FullName = "entity-analytics-" + Name

var _ provider.Provider = &azure{}

// azure implements the provider.Provider interface.
type azure struct {
	*kvstore.Manager

	cfg  *config.C
	conf conf

	logger  *logp.Logger
	auth    authenticator.Authenticator
	fetcher fetcher.Fetcher

	ctx v2.Context
}

// New creates a new instance of an Azure Active Directory identity provider.
func New(logger *logp.Logger, path *paths.Path) (provider.Provider, error) {
	p := azure{
		conf: defaultConf(),
	}
	p.Manager = &kvstore.Manager{
		Logger:    logger,
		Type:      FullName,
		Configure: p.configure,
		Path:      path,
	}

	return &p, nil
}

// Name returns the name of this provider.
func (p *azure) Name() string {
	return FullName
}

// Test will test the provider by verifying an OAuth2 token can be obtained.
func (p *azure) Test(testCtx v2.TestContext) error {
	p.logger = testCtx.Logger.With("tenant_id", p.conf.TenantID, "provider", Name)
	p.auth.SetLogger(p.logger)

	ctx := ctxtool.FromCanceller(testCtx.Cancelation)
	if _, err := p.auth.Token(ctx); err != nil {
		return fmt.Errorf("%s test failed: %w", Name, err)
	}

	return nil
}

// Run will start data collection on this provider.
func (p *azure) Run(inputCtx v2.Context, store *kvstore.Store, client beat.Client) error {
	inputCtx.UpdateStatus(status.Starting, "")
	p.logger = inputCtx.Logger.With("tenant_id", p.conf.TenantID, "provider", Name)
	p.ctx = inputCtx

	var err error
	p.auth, err = oauth2.New(p.cfg, p.Manager.Logger)
	if err != nil {
		return fmt.Errorf("unable to create authenticator: %w", err)
	}
	p.auth.SetLogger(p.logger)

	p.fetcher, err = graph.New(ctxtool.FromCanceller(p.ctx.Cancelation), p.ctx.ID, p.cfg, p.Manager.Logger, p.auth, p.ctx.Agent.Paths)
	if err != nil {
		return fmt.Errorf("unable to create fetcher: %w", err)
	}
	p.fetcher.SetLogger(p.logger)

	metrics := provider.NewSyncMetrics(inputCtx.MetricsRegistry, inputCtx.Logger)

	lastSyncTime, _ := getLastSync(store)
	lastUpdateTime, _ := getLastUpdate(store)

	loop := provider.SyncLoop{
		Logger:         p.logger,
		Metrics:        metrics,
		SyncInterval:   p.conf.SyncInterval,
		UpdateInterval: p.conf.UpdateInterval,
		LastSync:       lastSyncTime,
		LastUpdate:     lastUpdateTime,
		FullSync: func() error {
			return p.runFullSync(inputCtx, store, client)
		},
		IncrementalUpdate: func() error {
			return p.runIncrementalUpdate(inputCtx, store, client)
		},
	}
	return loop.Run(inputCtx)
}

type noopReporter struct{}

func (noopReporter) UpdateStatus(status.Status, string) {}

// runFullSync performs a full synchronization. It will fetch user and group
// identities from Azure Active Directory, enrich users with group memberships,
// and publishes all known users (regardless if they have been modified) to the
// given beat.Client.
func (p *azure) runFullSync(inputCtx v2.Context, store *kvstore.Store, client beat.Client) error {
	p.logger.Debugf("Running full sync...")

	p.logger.Debugf("Opening new transaction...")
	state, err := newStateStore(store)
	if err != nil {
		return fmt.Errorf("unable to begin transaction: %w", err)
	}
	p.logger.Debugf("Transaction opened")
	defer func() { // If commit is successful, call to this close will be no-op.
		if closeErr := state.close(false); closeErr != nil {
			p.logger.Errorw("Error rolling back full sync transaction", "error", closeErr)
		}
	}()

	ctx := ctxtool.FromCanceller(inputCtx.Cancelation)
	p.logger.Debugf("Starting fetch...")
	// A kind that the listing emptied keeps its stored entities, but their
	// group memberships are only partly refreshed from the group listing,
	// and may still name removed groups, until a full sync lists that kind
	// again. If the groups were emptied, users and devices keep their
	// stored groups. The rest is published and committed, and the sync
	// then reports the error.
	_, _, fetchErr := p.doFetch(ctx, state, true)
	if fetchErr != nil && !errors.As(fetchErr, new(emptiedError)) {
		return fetchErr
	}

	wantUsers := p.conf.wantUsers()
	wantDevices := p.conf.wantDevices()
	if (len(state.users) != 0 && wantUsers) || (len(state.devices) != 0 && wantDevices) {
		tracker := kvstore.NewTxTracker(ctx)

		start := time.Now()
		p.publishMarker(start, start, inputCtx.ID, true, client, tracker)

		if len(state.users) != 0 && wantUsers {
			p.logger.Debugw("publishing users", "count", len(state.users))
			for _, u := range state.users {
				p.publishUser(u, state, inputCtx.ID, client, tracker)
			}
		}

		if len(state.devices) != 0 && wantDevices {
			p.logger.Debugw("publishing devices", "count", len(state.devices))
			for _, d := range state.devices {
				p.publishDevice(d, state, inputCtx.ID, client, tracker)
			}
		}

		end := time.Now()
		p.publishMarker(end, end, inputCtx.ID, false, client, tracker)

		tracker.Wait()
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	// A sync that emptied a kind failed, so it is not recorded as the last
	// sync, and a restart runs a full sync at once.
	if fetchErr == nil {
		state.lastSync = time.Now()
	}
	if err = state.close(true); err != nil {
		return fmt.Errorf("unable to commit state: %w", err)
	}

	return fetchErr
}

// runIncrementalUpdate will run an incremental update. The process is similar
// to full synchronization, except only users which have changed (newly
// discovered, modified, or deleted) will be published.
func (p *azure) runIncrementalUpdate(inputCtx v2.Context, store *kvstore.Store, client beat.Client) error {
	p.logger.Debugf("Running incremental update...")

	state, err := newStateStore(store)
	if err != nil {
		return fmt.Errorf("unable to begin transaction: %w", err)
	}
	defer func() { // If commit is successful, call to this close will be no-op.
		if closeErr := state.close(false); closeErr != nil {
			p.logger.Errorw("Error rolling back incremental update transaction", "error", closeErr)
		}
	}()

	ctx := ctxtool.FromCanceller(inputCtx.Cancelation)
	updatedUsers, updatedDevices, err := p.doFetch(ctx, state, false)
	if err != nil {
		return err
	}

	if updatedUsers.Len() != 0 || updatedDevices.Len() != 0 {
		tracker := kvstore.NewTxTracker(ctx)

		if updatedUsers.Len() != 0 {
			updatedUsers.ForEach(func(id uuid.UUID) {
				u, ok := state.users[id]
				if !ok {
					p.logger.Warnf("Unable to lookup user %q", id)
					return
				}
				p.publishUser(u, state, inputCtx.ID, client, tracker)
			})
		}

		if updatedDevices.Len() != 0 {
			updatedDevices.ForEach(func(id uuid.UUID) {
				d, ok := state.devices[id]
				if !ok {
					p.logger.Warnf("Unable to lookup device %q", id)
					return
				}
				p.publishDevice(d, state, inputCtx.ID, client, tracker)
			})
		}

		tracker.Wait()
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	state.lastUpdate = time.Now()
	if err = state.close(true); err != nil {
		return fmt.Errorf("unable to commit state: %w", err)
	}

	return nil
}

// doFetch handles fetching user and group identities from Azure Active Directory
// and enriching users with group memberships. If fullSync is true, then any
// existing deltaLink will be ignored, forcing a full synchronization from
// Azure Active Directory, and the stored entities are replaced with those
// listed, so that entities and memberships that no longer exist are removed.
// If a stored delta link has expired, the entities of that kind are listed
// again from the start. Returns the sets of modified users and devices by ID.
func (p *azure) doFetch(ctx context.Context, state *stateStore, fullSync bool) (updatedUsers, updatedDevices collections.UUIDSet, err error) {
	var usersDeltaLink, devicesDeltaLink, groupsDeltaLink string

	// Get user changes.
	if !fullSync {
		usersDeltaLink = state.usersLink
		devicesDeltaLink = state.devicesLink
		groupsDeltaLink = state.groupsLink
	}

	var (
		wantUsers    = p.conf.wantUsers()
		changedUsers []*fetcher.User
		userLink     string
	)
	if wantUsers {
		changedUsers, userLink, err = fetchDelta(ctx, p.fetcher.Users, usersDeltaLink, "users", p.logger)
		if err != nil {
			return updatedUsers, updatedDevices, err
		}
		p.logger.Debugf("Received %d users from API", len(changedUsers))
	} else {
		p.logger.Debugf("Skipping user collection from API: dataset=%s", p.conf.Dataset)
	}

	var (
		wantDevices    = p.conf.wantDevices()
		changedDevices []*fetcher.Device
		deviceLink     string
	)
	if wantDevices {
		changedDevices, deviceLink, err = fetchDelta(ctx, p.fetcher.Devices, devicesDeltaLink, "devices", p.logger)
		if err != nil {
			return updatedUsers, updatedDevices, err
		}
		p.logger.Debugf("Received %d devices from API", len(changedDevices))
	} else {
		p.logger.Debugf("Skipping device collection from API: dataset=%s", p.conf.Dataset)
	}

	// Get group changes. Groups are required for both users and devices.
	// So always collect these.
	changedGroups, groupLink, err := fetchDelta(ctx, p.fetcher.Groups, groupsDeltaLink, "groups", p.logger)
	if err != nil {
		return updatedUsers, updatedDevices, err
	}
	p.logger.Debugf("Received %d groups from API", len(changedGroups))

	var emptied emptiedError
	if fullSync {
		updatedUsers, updatedDevices, err = state.replace(changedUsers, changedDevices, changedGroups, wantUsers, wantDevices)
		if err != nil && !errors.As(err, &emptied) {
			return updatedUsers, updatedDevices, err
		}
	} else {
		for _, v := range changedUsers {
			if _, ok := state.users[v.ID]; v.Deleted && !ok {
				// Already removed: a deletion may be reported again.
				continue
			}
			updatedUsers.Add(v.ID)
			state.storeUser(v)
		}
		for _, v := range changedDevices {
			if _, ok := state.devices[v.ID]; v.Deleted && !ok {
				continue
			}
			updatedDevices.Add(v.ID)
			state.storeDevice(v)
		}
		for _, v := range changedGroups {
			state.storeGroup(v)
		}
	}

	// An emptied kind keeps its delta link with its stored state.
	if emptied.users == 0 {
		state.usersLink = userLink
	}
	if emptied.devices == 0 {
		state.devicesLink = deviceLink
	}
	if emptied.groups == 0 {
		state.groupsLink = groupLink
	} else {
		// The stored groups and relationships are kept as they are.
		changedGroups = nil
	}

	// Populate group relationships tree.
	for _, g := range changedGroups {
		if g.Deleted {
			// Remove the group from its direct members, and work out
			// the memberships of its members again without it.
			if wantUsers {
				for _, u := range state.users {
					if u.MemberOf.Contains(g.ID) || u.TransitiveMemberOf.Contains(g.ID) {
						u.MemberOf.Remove(g.ID)
						updatedUsers.Add(u.ID)
					}
				}
			}
			if wantDevices {
				for _, d := range state.devices {
					if d.MemberOf.Contains(g.ID) || d.TransitiveMemberOf.Contains(g.ID) {
						d.MemberOf.Remove(g.ID)
						updatedDevices.Add(d.ID)
					}
				}
			}
			state.relationships.RemoveVertex(g.ID)
			continue
		}

		for _, member := range g.Members {
			switch member.Type {
			case fetcher.MemberGroup:
				// The members of the nested group become, or stop
				// being, transitive members of g. A full sync
				// updates every user and device already.
				if wantUsers && !fullSync {
					for _, u := range state.users {
						if u.TransitiveMemberOf.Contains(member.ID) {
							updatedUsers.Add(u.ID)
						}
					}
				}
				if wantDevices && !fullSync {
					for _, d := range state.devices {
						if d.TransitiveMemberOf.Contains(member.ID) {
							updatedDevices.Add(d.ID)
						}
					}
				}
				if member.Deleted {
					state.relationships.RemoveEdge(member.ID, g.ID)
				} else {
					state.relationships.AddEdge(member.ID, g.ID)
				}

			case fetcher.MemberUser:
				if !wantUsers {
					break
				}
				if u, ok := state.users[member.ID]; ok {
					updatedUsers.Add(u.ID)
					if member.Deleted {
						u.MemberOf.Remove(g.ID)
					} else {
						u.MemberOf.Add(g.ID)
					}
				}

			case fetcher.MemberDevice:
				if !wantDevices {
					break
				}
				if d, ok := state.devices[member.ID]; ok {
					updatedDevices.Add(d.ID)
					if member.Deleted {
						d.MemberOf.Remove(g.ID)
					} else {
						d.MemberOf.Add(g.ID)
					}
				}
			}
		}
	}

	// Expand user group memberships.
	if wantUsers {
		updatedUsers.ForEach(func(userID uuid.UUID) {
			u, ok := state.users[userID]
			if !ok {
				p.logger.Debugf("Unable to find user %q in state", userID)
				return
			}
			u.Modified = true
			if u.Deleted {
				p.logger.Debugw("not expanding membership for deleted user", "user", userID)
				return
			}

			// Copy the set: assigning it would share its map with MemberOf.
			u.TransitiveMemberOf = collections.NewUUIDSet(u.MemberOf.Values()...)
			state.relationships.ExpandFromSet(u.MemberOf).ForEach(func(elem uuid.UUID) {
				u.TransitiveMemberOf.Add(elem)
			})
		})
	}

	// Enrich users with MFA registration details if requested. MFA enrichment
	// is best-effort: changes to MFA state alone do not independently trigger
	// incremental user updates. MFA data is only refreshed when at least one
	// user identity delta has occurred (or during a full sync), so published
	// user documents will reflect the latest MFA state at the time of the
	// triggering delta, not necessarily at the moment the MFA state changed.
	// Skip the MFA API call on no-op incremental updates since no user
	// documents will be published anyway.
	if wantUsers && p.conf.wantMFA() && (fullSync || updatedUsers.Len() != 0) {
		for _, u := range state.users {
			u.MFA = nil
		}
		mfaDetails, err := p.fetcher.UserMFADetails(ctx)
		if err != nil {
			p.logger.Warnf("Failed to fetch MFA registration details, skipping MFA enrichment: %v", err)
		} else {
			for userID, details := range mfaDetails {
				if u, ok := state.users[userID]; ok {
					u.MFA = details
				}
			}
		}
	}

	// Enrich users with sign-in activity if requested. Sign-in activity
	// enrichment is best-effort: changes to sign-in timestamps alone do not
	// independently trigger incremental user updates. Sign-in activity data is
	// only refreshed when at least one user identity delta has occurred (or
	// during a full sync), so published user documents will reflect the latest
	// sign-in activity at the time of the triggering delta, not necessarily at
	// the moment of the sign-in event. Skip the sign-in activity API call on
	// no-op incremental updates since no user documents will be published anyway.
	if wantUsers && p.conf.wantSignInActivity() && (fullSync || updatedUsers.Len() != 0) {
		for _, u := range state.users {
			u.SignInActivity = nil
		}
		signInActivity, err := p.fetcher.UserSignInActivity(ctx)
		if err != nil {
			p.logger.Warnf("Failed to fetch sign-in activity, skipping sign-in activity enrichment: %v", err)
		} else {
			for userID, details := range signInActivity {
				if u, ok := state.users[userID]; ok {
					u.SignInActivity = details
				}
			}
		}
	}

	// Expand device group memberships.
	if wantDevices {
		updatedDevices.ForEach(func(devID uuid.UUID) {
			d, ok := state.devices[devID]
			if !ok {
				p.logger.Debugf("Unable to find device %q in state", devID)
				return
			}
			d.Modified = true
			if d.Deleted {
				p.logger.Debugw("not expanding membership for deleted device", "device", devID)
				return
			}

			// Copy the set: assigning it would share its map with MemberOf.
			d.TransitiveMemberOf = collections.NewUUIDSet(d.MemberOf.Values()...)
			state.relationships.ExpandFromSet(d.MemberOf).ForEach(func(elem uuid.UUID) {
				d.TransitiveMemberOf.Add(elem)
			})
		})
	}

	if emptied != (emptiedError{}) {
		return updatedUsers, updatedDevices, emptied
	}
	return updatedUsers, updatedDevices, nil
}

// fetchDelta fetches the entities that changed since deltaLink with fetch,
// or all of them if deltaLink is empty. If deltaLink has expired, it fetches
// all of them. In that case the entities deleted since deltaLink are not
// reported; the next full sync finds them. kind names the entities in logs.
func fetchDelta[E any](ctx context.Context, fetch func(context.Context, string) ([]E, string, error), deltaLink, kind string, log *logp.Logger) ([]E, string, error) {
	entities, link, err := fetch(ctx, deltaLink)
	if deltaLink == "" || !errors.Is(err, fetcher.ErrDeltaExpired) {
		return entities, link, err
	}
	log.Warnw("delta link expired, listing all again", "kind", kind, "error", err)
	return fetch(ctx, "")
}

// publishMarker will publish a write marker document using the given beat.Client.
// If start is true, then it will be a start marker, otherwise an end marker.
func (p *azure) publishMarker(ts, eventTime time.Time, inputID string, start bool, client beat.Client, tracker *kvstore.TxTracker) {
	fields := mapstr.M{}
	_, _ = fields.Put("labels.identity_source", inputID)

	if start {
		_, _ = fields.Put("event.action", "started")
		_, _ = fields.Put("event.start", eventTime)
	} else {
		_, _ = fields.Put("event.action", "completed")
		_, _ = fields.Put("event.end", eventTime)
	}

	event := beat.Event{
		Timestamp: ts,
		Fields:    fields,
		Private:   tracker,
	}
	tracker.Add()
	if start {
		p.logger.Debug("Publishing start write marker")
	} else {
		p.logger.Debug("Publishing end write marker")
	}

	client.Publish(event)
}

// publishUser will publish a user document using the given beat.Client.
func (p *azure) publishUser(u *fetcher.User, state *stateStore, inputID string, client beat.Client, tracker *kvstore.TxTracker) {
	userDoc := mapstr.M{}

	// Publish a copy of the fields, so that the enrichments added below
	// are not stored with the user and published again after they are
	// removed or fail to be fetched.
	azureAD := u.Fields.Clone()
	if p.conf.wantMFA() {
		delete(azureAD, "mfa")
		if u.MFA != nil {
			azureAD["mfa"] = u.MFA
		}
	}
	if p.conf.wantSignInActivity() {
		delete(azureAD, "signInActivity")
		if u.SignInActivity != nil {
			azureAD["signInActivity"] = u.SignInActivity
		}
	}
	_, _ = userDoc.Put("azure_ad", azureAD)
	_, _ = userDoc.Put("labels.identity_source", inputID)
	_, _ = userDoc.Put("user.id", u.ID.String())

	if u.Deleted {
		_, _ = userDoc.Put("event.action", "user-deleted")
	} else if u.Discovered {
		_, _ = userDoc.Put("event.action", "user-discovered")
	} else if u.Modified {
		_, _ = userDoc.Put("event.action", "user-modified")
	}

	var groups []fetcher.GroupECS
	u.TransitiveMemberOf.ForEach(func(groupID uuid.UUID) {
		g, ok := state.groups[groupID]
		if !ok {
			p.logger.Warnf("Unable to lookup group %q for user %q", groupID, u.ID)
			return
		}
		groups = append(groups, g.ToECS())
	})
	if len(groups) != 0 {
		_, _ = userDoc.Put("user.group", groups)
	}

	event := beat.Event{
		Timestamp: time.Now(),
		Fields:    userDoc,
		Private:   tracker,
	}
	tracker.Add()

	p.logger.Debugf("Publishing user %q", u.ID)

	client.Publish(event)
}

// publishDevice will publish a device document using the given beat.Client.
func (p *azure) publishDevice(d *fetcher.Device, state *stateStore, inputID string, client beat.Client, tracker *kvstore.TxTracker) {
	deviceDoc := mapstr.M{}

	_, _ = deviceDoc.Put("azure_ad", d.Fields)
	_, _ = deviceDoc.Put("labels.identity_source", inputID)
	_, _ = deviceDoc.Put("device.id", d.ID.String())

	if d.Deleted {
		_, _ = deviceDoc.Put("event.action", "device-deleted")
	} else if d.Discovered {
		_, _ = deviceDoc.Put("event.action", "device-discovered")
	} else if d.Modified {
		_, _ = deviceDoc.Put("event.action", "device-modified")
	}

	var groups []fetcher.GroupECS
	d.TransitiveMemberOf.ForEach(func(groupID uuid.UUID) {
		g, ok := state.groups[groupID]
		if !ok {
			p.logger.Warnf("Unable to lookup group %q for device %q", groupID, d.ID)
			return
		}
		groups = append(groups, g.ToECS())
	})
	if len(groups) != 0 {
		_, _ = deviceDoc.Put("device.group", groups)
	}

	owners := make([]mapstr.M, 0, d.RegisteredOwners.Len())
	d.RegisteredOwners.ForEach(func(userID uuid.UUID) {
		u, ok := state.users[userID]
		if !ok {
			p.logger.Warnf("Unable to lookup registered owner %q for device %q", userID, d.ID)
			return
		}
		m := u.Fields.Clone()
		_, _ = m.Put("user.id", u.ID.String())
		owners = append(owners, m)
	})
	if len(owners) != 0 {
		_, _ = deviceDoc.Put("device.registered_owners", owners)
	}

	users := make([]mapstr.M, 0, d.RegisteredUsers.Len())
	d.RegisteredUsers.ForEach(func(userID uuid.UUID) {
		u, ok := state.users[userID]
		if !ok {
			p.logger.Warnf("Unable to lookup registered user %q for device %q", userID, d.ID)
			return
		}
		m := u.Fields.Clone()
		_, _ = m.Put("user.id", u.ID.String())
		users = append(users, m)
	})
	if len(users) != 0 {
		_, _ = deviceDoc.Put("device.registered_users", users)
	}

	event := beat.Event{
		Timestamp: time.Now(),
		Fields:    deviceDoc,
		Private:   tracker,
	}
	tracker.Add()

	p.logger.Debugf("Publishing device %q", d.ID)

	client.Publish(event)
}

// configure configures this provider using the given configuration.
func (p *azure) configure(cfg *config.C) (kvstore.Input, error) {
	if err := cfg.Unpack(&p.conf); err != nil {
		return nil, fmt.Errorf("unable to unpack %s input config: %w", Name, err)
	}
	p.cfg = cfg
	return p, nil
}
