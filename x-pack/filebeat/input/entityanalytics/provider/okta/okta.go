// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// This file was contributed to by generative AI

// Package okta provides a user identity asset provider for Okta.
package okta

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/go-retryablehttp"
	"go.elastic.co/ecszap"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/pkg/paths"
	"github.com/elastic/beats/v7/pkg/transport/httpcommon"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/internal/kvstore"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider/okta/internal/okta"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/internal/httplog"
)

func init() {
	err := provider.Register(Name, New)
	if err != nil {
		panic(err)
	}
}

// Name of this provider.
const Name = "okta"

// FullName of this provider, including the input name. Prefer using this
// value for full context, especially if the input name isn't present in an
// adjacent log field.
const FullName = "entity-analytics-" + Name

// oktaInput implements the provider.Provider interface.
type oktaInput struct {
	*kvstore.Manager

	cfg conf

	client *http.Client
	lim    *okta.RateLimiter

	metrics *inputMetrics
	logger  *logp.Logger
}

// New creates a new instance of an Okta identity provider.
func New(logger *logp.Logger, path *paths.Path) (provider.Provider, error) {
	p := oktaInput{
		cfg: defaultConfig(),
	}
	p.Manager = &kvstore.Manager{
		Logger:    logger,
		Type:      FullName,
		Configure: p.configure,
		Path:      path,
	}

	return &p, nil
}

// configure configures this provider using the given configuration.
func (p *oktaInput) configure(cfg *config.C) (kvstore.Input, error) {
	err := cfg.Unpack(&p.cfg)
	if err != nil {
		return nil, fmt.Errorf("unable to unpack %s input config: %w", Name, err)
	}
	return p, nil
}

// Name returns the name of this provider.
func (p *oktaInput) Name() string {
	return FullName
}

func (*oktaInput) Test(v2.TestContext) error { return nil }

// Run will start data collection on this provider.
func (p *oktaInput) Run(inputCtx v2.Context, store *kvstore.Store, client beat.Client) error {
	inputCtx.UpdateStatus(status.Starting, "")
	p.logger = inputCtx.Logger.With("provider", Name, "domain", p.cfg.OktaDomain)
	p.metrics = newMetrics(inputCtx.MetricsRegistry, p.logger)

	lastSyncTime, _ := getLastSync(store)
	syncWaitTime := time.Until(lastSyncTime.Add(p.cfg.SyncInterval))
	lastUpdateTime, _ := getLastUpdate(store)
	updateWaitTime := time.Until(lastUpdateTime.Add(p.cfg.UpdateInterval))

	syncTimer := time.NewTimer(syncWaitTime)
	updateTimer := time.NewTimer(updateWaitTime)

	// Allow a single fetch operation to obtain limits from the API.
	p.lim = okta.NewRateLimiter(p.cfg.LimitWindow, p.cfg.LimitFixed)

	if p.cfg.Tracer != nil {
		resolved, err := httplog.ResolveTraceFilename(inputCtx.Agent.Paths, Name, inputCtx.IDWithoutName, p.cfg.Tracer.Filename)
		if err != nil {
			return err
		}
		p.cfg.Tracer.Filename = resolved
	}

	var err error
	p.client, err = newClient(inputCtx.Cancelation, p.cfg, p.logger)
	if err != nil {
		return err
	}

	inputCtx.UpdateStatus(status.Running, "")
	for {
		select {
		case <-inputCtx.Cancelation.Done():
			if !errors.Is(inputCtx.Cancelation.Err(), context.Canceled) {
				err := inputCtx.Cancelation.Err()
				inputCtx.UpdateStatus(status.Stopping, err.Error())
				return err
			}
			inputCtx.UpdateStatus(status.Stopping, "Deadline passed")
			return nil
		case <-syncTimer.C:
			start := time.Now()
			if err := p.runFullSync(inputCtx, store, client); err != nil {
				if provider.SyncInterrupted(inputCtx, err) {
					p.logger.Infow(provider.SyncInterruptedMsg, "error", err)
				} else {
					msg := "Error running full sync"
					p.logger.Errorw(msg, "error", err)
					inputCtx.UpdateStatus(status.Degraded, fmt.Sprintf("%s: %v", msg, err))
				}
				p.metrics.syncError.Inc()
			} else {
				inputCtx.UpdateStatus(status.Running, "Successful full sync")
			}
			p.metrics.syncTotal.Inc()
			p.metrics.syncProcessingTime.Update(time.Since(start).Nanoseconds())

			syncTimer.Reset(p.cfg.SyncInterval)
			p.logger.Debugf("Next sync expected at: %v", time.Now().Add(p.cfg.SyncInterval))

			// Reset the update timer and wait the configured interval. If the
			// update timer has already fired, then drain the timer's channel
			// before resetting.
			if !updateTimer.Stop() {
				<-updateTimer.C
			}
			updateTimer.Reset(p.cfg.UpdateInterval)
			p.logger.Debugf("Next update expected at: %v", time.Now().Add(p.cfg.UpdateInterval))
		case <-updateTimer.C:
			start := time.Now()
			if err := p.runIncrementalUpdate(inputCtx, store, client); err != nil {
				if provider.SyncInterrupted(inputCtx, err) {
					p.logger.Infow(provider.SyncInterruptedMsg, "error", err)
				} else {
					msg := "Error running incremental update"
					p.logger.Errorw(msg, "error", err)
					inputCtx.UpdateStatus(status.Degraded, fmt.Sprintf("%s: %v", msg, err))
				}
				p.metrics.updateError.Inc()
			} else {
				inputCtx.UpdateStatus(status.Running, "Successful incremental update")
			}
			p.metrics.updateTotal.Inc()
			p.metrics.updateProcessingTime.Update(time.Since(start).Nanoseconds())
			updateTimer.Reset(p.cfg.UpdateInterval)
			p.logger.Debugf("Next update expected at: %v", time.Now().Add(p.cfg.UpdateInterval))
		}
	}
}

func newClient(ctx context.Context, cfg conf, log *logp.Logger) (*http.Client, error) {
	c, err := cfg.Request.Transport.Client(clientOptions(cfg.Request.KeepAlive.settings(), log)...)
	if err != nil {
		return nil, err
	}

	c = requestTrace(ctx, c, cfg, log)

	c.CheckRedirect = checkRedirect(cfg.Request, log)

	// If OAuth2 is configured, use OAuth2 client
	if cfg.OAuth2 != nil && cfg.OAuth2.isEnabled() {
		oauthClient, err := cfg.OAuth2.fetchOktaOauthClient(ctx, c)
		if err != nil {
			return nil, fmt.Errorf("failed to create OAuth2 client: %w", err)
		}
		return oauthClient, nil
	}

	// Fall back to retryable HTTP client for API token authentication
	client := &retryablehttp.Client{
		HTTPClient:   c,
		Logger:       newRetryLog(log),
		RetryWaitMin: cfg.Request.Retry.getWaitMin(),
		RetryWaitMax: cfg.Request.Retry.getWaitMax(),
		RetryMax:     cfg.Request.Retry.getMaxAttempts(),
		CheckRetry:   retryablehttp.DefaultRetryPolicy,
		Backoff:      retryablehttp.DefaultBackoff,
	}
	return client.StandardClient(), nil
}

// requestTrace decorates cli with an httplog.LoggingRoundTripper if cfg.Tracer
// is non-nil.
func requestTrace(ctx context.Context, cli *http.Client, cfg conf, log *logp.Logger) *http.Client {
	if cfg.Tracer == nil {
		return cli
	}
	if !cfg.Tracer.enabled() {
		// We have a trace log name, but we are not enabled,
		// so remove all trace logs we own.
		httplog.CleanTraceFiles(cfg.Tracer.Filename, log)
		return cli
	}

	w := zapcore.AddSync(cfg.Tracer)
	go func() {
		// Close the logger when we are done.
		<-ctx.Done()
		cfg.Tracer.Close()
	}()
	core := ecszap.NewCore(
		ecszap.NewDefaultEncoderConfig(),
		w,
		zap.DebugLevel,
	)
	traceLogger := zap.New(core)

	maxBodyLen := cfg.Tracer.MaxSize * 1e6 / 10 // 10% of file max
	cli.Transport = httplog.NewLoggingRoundTripper(cli.Transport, traceLogger, maxBodyLen, []string{"Authorization"}, log)
	return cli
}

// clientOption returns constructed client configuration options, including
// setting up http+unix and http+npipe transports if requested.
func clientOptions(keepalive httpcommon.WithKeepaliveSettings, logger *logp.Logger) []httpcommon.TransportOption {
	return []httpcommon.TransportOption{
		httpcommon.WithLogger(logger),
		httpcommon.WithAPMHTTPInstrumentation(),
		keepalive,
	}
}

func checkRedirect(cfg *requestConfig, log *logp.Logger) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		log.Debug("http client: checking redirect")
		if len(via) >= cfg.RedirectMaxRedirects {
			log.Debug("http client: max redirects exceeded")
			return fmt.Errorf("stopped after %d redirects", cfg.RedirectMaxRedirects)
		}

		if !cfg.RedirectForwardHeaders || len(via) == 0 {
			log.Debugf("http client: nothing to do while checking redirects - forward_headers: %v, via: %#v", cfg.RedirectForwardHeaders, via)
			return nil
		}

		prev := via[len(via)-1] // previous request to get headers from

		log.Debugf("http client: forwarding headers from previous request: %v", slices.Sorted(maps.Keys(prev.Header)))
		req.Header = prev.Header.Clone()

		if req.URL.Host != prev.URL.Host || (prev.URL.Scheme == "https" && req.URL.Scheme == "http") {
			for _, k := range sensitiveHeaders(cfg.RedirectSensitiveHeaders) {
				log.Debugf("http client: cross-origin redirect to %s: removing sensitive header %s", req.URL.Host, k)
				req.Header.Del(k)
			}
		}

		for _, k := range cfg.RedirectHeadersBanList {
			log.Debugf("http client: ban header %v", k)
			req.Header.Del(k)
		}

		return nil
	}
}

// defaultSensitiveHeaders are removed on cross-origin redirects when
// redirect.sensitive_headers is not configured. The default is applied here
// rather than in defaultConfig because go-ucfg merges a configured list into
// a default list element by element, so a configured list could not replace
// the defaults and an empty list could not disable them.
var defaultSensitiveHeaders = []string{"Authorization", "Proxy-Authorization", "Cookie"}

// sensitiveHeaders returns the configured headers, or the defaults if the
// option is unset. An empty, non-nil list disables stripping.
func sensitiveHeaders(configured []string) []string {
	if configured == nil {
		return defaultSensitiveHeaders
	}
	return configured
}

// retryLog is a shim for the retryablehttp.Client.Logger.
type retryLog struct{ log *logp.Logger }

func newRetryLog(log *logp.Logger) *retryLog {
	return &retryLog{log: log.Named("retryablehttp").WithOptions(zap.AddCallerSkip(1))}
}

func (l *retryLog) Error(msg string, kv ...any) { l.log.Errorw(msg, kv...) }
func (l *retryLog) Info(msg string, kv ...any)  { l.log.Infow(msg, kv...) }
func (l *retryLog) Debug(msg string, kv ...any) { l.log.Debugw(msg, kv...) }
func (l *retryLog) Warn(msg string, kv ...any)  { l.log.Warnw(msg, kv...) }

// runFullSync performs a full synchronization. It will fetch user and group
// identities from Azure Active Directory, enrich users with group memberships,
// and publishes all known users (regardless if they have been modified) to the
// given beat.Client.
func (p *oktaInput) runFullSync(inputCtx v2.Context, store *kvstore.Store, client beat.Client) error {
	p.logger.Debugf("Running full sync...")

	p.logger.Debugf("Opening new transaction...")
	state, err := newStateStore(store)
	if err != nil {
		return fmt.Errorf("unable to begin transaction: %w", err)
	}
	p.logger.Debugf("Transaction opened")
	defer func() { // If commit is successful, call to this close will be no-op.
		closeErr := state.close(false)
		if closeErr != nil {
			p.logger.Errorw("Error rolling back full sync transaction", "error", closeErr)
		}
	}()

	wantUsers := p.cfg.wantUsers()
	wantDevices := p.cfg.wantDevices()
	wantGroups := p.cfg.wantGroups()
	if wantUsers || wantDevices || wantGroups {
		ctx := inputCtx.Cancelation
		p.logger.Debugf("Starting fetch...")

		tracker := kvstore.NewTxTracker(ctx)

		start := time.Now()
		p.publishMarker(start, start, inputCtx.ID, true, client, tracker)

		if wantUsers {
			err = p.doFetchUsers(ctx, state, true, func(u *User) {
				p.publishUser(u, state, inputCtx.ID, client, tracker)
			})
			if err != nil {
				return err
			}
		}
		if wantDevices {
			err = p.doFetchDevices(ctx, state, true, func(d *Device) {
				p.publishDevice(d, state, inputCtx.ID, client, tracker)
			})
			if err != nil {
				return err
			}
		}
		if wantGroups {
			err = p.doFetchGroups(ctx, state, true, func(g *Group) {
				p.publishGroup(g, state, inputCtx.ID, client, tracker)
			})
			if err != nil {
				return err
			}
		}

		end := time.Now()
		p.publishMarker(end, end, inputCtx.ID, false, client, tracker)

		tracker.Wait()

		if ctx.Err() != nil {
			return ctx.Err()
		}
	}

	state.lastSync = time.Now()
	err = state.close(true)
	if err != nil {
		return fmt.Errorf("unable to commit state: %w", err)
	}

	return nil
}

// runIncrementalUpdate will run an incremental update. The process is similar
// to full synchronization, except only users which have changed (newly
// discovered, modified, or deleted) will be published.
func (p *oktaInput) runIncrementalUpdate(inputCtx v2.Context, store *kvstore.Store, client beat.Client) error {
	p.logger.Debugf("Running incremental update...")

	state, err := newStateStore(store)
	if err != nil {
		return fmt.Errorf("unable to begin transaction: %w", err)
	}
	defer func() { // If commit is successful, call to this close will be no-op.
		closeErr := state.close(false)
		if closeErr != nil {
			p.logger.Errorw("Error rolling back incremental update transaction", "error", closeErr)
		}
	}()

	ctx := inputCtx.Cancelation
	tracker := kvstore.NewTxTracker(ctx)

	if p.cfg.wantUsers() {
		p.logger.Debugf("Fetching changed users...")
		err = p.doFetchUsers(ctx, state, false, func(u *User) {
			p.publishUser(u, state, inputCtx.ID, client, tracker)
		})
		if err != nil {
			return err
		}
	}
	if p.cfg.wantDevices() {
		p.logger.Debugf("Fetching changed devices...")
		err = p.doFetchDevices(ctx, state, false, func(d *Device) {
			p.publishDevice(d, state, inputCtx.ID, client, tracker)
		})
		if err != nil {
			return err
		}
	}
	if p.cfg.wantGroups() {
		p.logger.Debugf("Fetching changed groups...")
		err = p.doFetchGroups(ctx, state, false, func(g *Group) {
			p.publishGroup(g, state, inputCtx.ID, client, tracker)
		})
		if err != nil {
			return err
		}
	}

	tracker.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}

	state.lastUpdate = time.Now()
	if err = state.close(true); err != nil {
		return fmt.Errorf("unable to commit state: %w", err)
	}

	return nil
}

// doFetchUsers handles fetching user identities from Okta. If fullSync is true, then
// any existing deltaLink will be ignored, forcing a full synchronization from Okta.
// Returns a set of modified users by ID.
func (p *oktaInput) doFetchUsers(ctx context.Context, state *stateStore, fullSync bool, publish func(u *User)) error {
	if !p.cfg.wantUsers() {
		p.logger.Debugf("Skipping user collection from API: dataset=%s", p.cfg.Dataset)
		return nil
	}

	var (
		query url.Values
		err   error
	)

	// Get user changes.
	if !fullSync && state.nextUsers != "" {
		query, err = url.ParseQuery(state.nextUsers)
		if err != nil {
			p.logger.Warnf("failed to parse next query: %v", err)
		}
	}
	if query == nil {
		// Use "search" because of recommendation on Okta dev documentation:
		// https://developer.okta.com/docs/reference/user-query/.
		// Search term of "status pr" is required so that we get DEPROVISIONED
		// users; a nil query is more efficient, but excludes these users.
		query = url.Values{"search": []string{"status pr"}}
	}
	if p.cfg.BatchSize > 0 {
		// If limit is not specified, the API default is used in the case
		// that we are using, this is 200.
		//
		// See:
		//  https://developer.okta.com/docs/api/openapi/okta-management/management/tag/User/#tag/User/operation/listUsers!in=query&path=limit&t=request
		query.Set("limit", strconv.Itoa(p.cfg.BatchSize))
	}

	const omit = okta.OmitCredentials | okta.OmitCredentialsLinks | okta.OmitTransitioningToStatus

	// When supervises enrichment is enabled, buffer all users before publishing.
	// Supervises relationships are derived from the profile.managerId field already
	// present in the bulk fetch response, so no additional API calls are needed.
	// Buffering ensures state.users is fully populated before we build the map.
	wantSupervises := slices.Contains(p.cfg.EnrichWith, "supervises")
	var supervisesBuffer []*User

	doPublish := publish
	if wantSupervises {
		doPublish = func(u *User) {
			supervisesBuffer = append(supervisesBuffer, u)
		}
	}

	// permsCache avoids redundant API calls for permissions: custom role definitions
	// are org-wide, so if multiple users share the same role, permissions are fetched
	// once and reused. The cache is scoped to this run so that changes between syncs
	// are picked up on the next run.
	permsCache := make(map[string][]okta.Permission)

	var (
		n           int
		lastUpdated time.Time
	)
	for {
		batch, h, err := okta.GetUserDetails(ctx, p.client, p.cfg.OktaDomain, p.getAuthToken(), "", query, omit, p.lim, p.logger)
		if err != nil {
			p.logger.Debugf("received %d users from API", n)
			return err
		}
		p.logger.Debugf("received batch of %d users from API", len(batch))

		if fullSync {
			for _, u := range batch {
				doPublish(p.addUserMetadata(ctx, u, state, permsCache))
				if u.LastUpdated.After(lastUpdated) {
					lastUpdated = u.LastUpdated
				}
			}
		} else {
			for _, u := range batch {
				su := p.addUserMetadata(ctx, u, state, permsCache)
				doPublish(su)
				n++
				if u.LastUpdated.After(lastUpdated) {
					lastUpdated = u.LastUpdated
				}
			}
		}

		next, err := okta.Next(h)
		if err != nil {
			if err == io.EOF {
				break
			}
			p.logger.Debugf("received %d users from API", n)
			return err
		}
		query = next
	}

	if wantSupervises {
		// Snapshot current supervises before recomputing so we can detect
		// managers that changed but are not in this batch (incremental update).
		oldSupervises := make(map[string][]okta.SupervisedUser, len(state.users))
		for id, u := range state.users {
			oldSupervises[id] = u.Supervises
		}

		bufferedIDs := make(map[string]struct{}, len(supervisesBuffer))
		for _, u := range supervisesBuffer {
			bufferedIDs[u.ID] = struct{}{}
		}

		p.assignSupervises(state)

		for _, u := range supervisesBuffer {
			publish(u)
		}

		// On incremental updates, a manager may not be in the current batch
		// but its Supervises may have changed (e.g. a subordinate changed
		// managerId). Publish any such manager so the stored document stays
		// current without waiting for the next full sync.
		for id, u := range state.users {
			if _, inBatch := bufferedIDs[id]; inBatch {
				continue
			}
			if !supervisesEqual(oldSupervises[id], u.Supervises) {
				publish(u)
			}
		}
	}

	// Prepare query for next update. This is any record that was updated
	// at or after the last updated record we saw this round. Use this rather
	// than time.Now() since we may have received stale records. Use ge
	// rather than gt since timestamps are second resolution, so we may not
	// have a complete set from that timestamp.
	query = url.Values{}
	query.Add("search", fmt.Sprintf(`lastUpdated ge "%s" and status pr`, lastUpdated.Format(okta.ISO8601)))
	state.nextUsers = query.Encode()

	p.logger.Debugf("received %d users from API", n)
	return nil
}

func (p *oktaInput) addUserMetadata(ctx context.Context, u okta.User, state *stateStore, permsCache map[string][]okta.Permission) *User {
	su := state.storeUser(u)
	switch len(p.cfg.EnrichWith) {
	case 1:
		if p.cfg.EnrichWith[0] != "none" {
			break
		}
		fallthrough
	case 0:
		return su
	}
	if slices.Contains(p.cfg.EnrichWith, "groups") {
		groups, _, err := okta.GetUserGroupDetails(ctx, p.client, p.cfg.OktaDomain, p.getAuthToken(), u.ID, p.lim, p.logger)
		if err != nil {
			p.logger.Warnf("failed to get user group membership for %s: %v", u.ID, err)
		} else {
			// Only the identity and profile are kept. The endpoint returns the
			// group's kind and timestamps too, but the user document has never
			// carried them and the user data stream does not declare them, so
			// retaining them here would change a shipped document's shape and
			// add undeclared fields. The group document carries the full object.
			membership := make([]okta.Group, 0, len(groups))
			for _, g := range groups {
				membership = append(membership, okta.Group{ID: g.ID, Profile: g.Profile})
			}
			su.Groups = membership
		}
	}
	if slices.Contains(p.cfg.EnrichWith, "factors") {
		factors, _, err := okta.GetUserFactors(ctx, p.client, p.cfg.OktaDomain, p.getAuthToken(), u.ID, p.lim, p.logger)
		if err != nil {
			p.logger.Warnf("failed to get user factors for %s: %v", u.ID, err)
		} else {
			su.Factors = factors
		}
	}
	if slices.Contains(p.cfg.EnrichWith, "roles") || slices.Contains(p.cfg.EnrichWith, "perms") {
		roles, _, err := okta.GetUserRoles(ctx, p.client, p.cfg.OktaDomain, p.getAuthToken(), u.ID, p.lim, p.logger)
		if err != nil {
			p.logger.Warnf("failed to get user roles for %s: %v", u.ID, err)
		} else {
			if slices.Contains(p.cfg.EnrichWith, "perms") {
				for i, role := range roles {
					if role.Type != "CUSTOM" {
						// The permissions API only supports custom roles;
						// standard built-in roles have no associated permissions endpoint.
						continue
					}
					// Use the role definition ID as cache key. Multiple users can share
					// the same custom role definition, so we fetch permissions once per
					// run and reuse them to avoid O(users * custom_roles) API calls.
					perms, cached := permsCache[role.RoleID]
					if !cached {
						perms, _, err = okta.GetRolePermissions(ctx, p.client, p.cfg.OktaDomain, p.getAuthToken(), role.RoleID, p.lim, p.logger)
						if err != nil {
							p.logger.Warnf("failed to get permissions for role %s: %v", role.RoleID, err)
							continue
						}
						permsCache[role.RoleID] = perms
					}
					roles[i].Permissions = perms
				}
			}
			su.Roles = roles
		}
	}
	if slices.Contains(p.cfg.EnrichWith, "devices") {
		devices, _, err := okta.GetUserDevices(ctx, p.client, p.cfg.OktaDomain, p.getAuthToken(), u.ID, p.lim, p.logger)
		if err != nil {
			p.logger.Warnf("failed to get enrolled devices for user %s: %v", u.ID, err)
		} else {
			su.Devices = devices
		}
	}
	return su
}

// assignSupervises derives the supervises relationship for every user in state
// by examining the profile.managerId field that Okta includes in the standard
// user profile. No additional API calls are made: the relationship is computed
// from the already-fetched user set.
func (p *oktaInput) assignSupervises(state *stateStore) {
	managerMap := make(map[string][]okta.SupervisedUser)
	for _, u := range state.users {
		managerID, _ := u.Profile["managerId"].(string)
		if managerID == "" {
			continue
		}
		email, _ := u.Profile["email"].(string)
		login, _ := u.Profile["login"].(string)
		managerMap[managerID] = append(managerMap[managerID], okta.SupervisedUser{
			ID:       u.ID,
			Email:    email,
			Username: login,
		})
	}
	for id := range managerMap {
		slices.SortFunc(managerMap[id], func(a, b okta.SupervisedUser) int {
			return strings.Compare(a.ID, b.ID)
		})
	}
	for id, u := range state.users {
		u.Supervises = managerMap[id]
	}
}

// supervisesEqual reports whether two SupervisedUser slices are equal by ID.
func supervisesEqual(a, b []okta.SupervisedUser) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// doFetchDevices handles fetching device and associated user identities from Okta.
// If fullSync is true, then any existing deltaLink will be ignored, forcing a full
// synchronization from Okta.
// Returns a set of modified devices by ID.
func (p *oktaInput) doFetchDevices(ctx context.Context, state *stateStore, fullSync bool, publish func(d *Device)) error {
	if !p.cfg.wantDevices() {
		p.logger.Debugf("Skipping device collection from API: dataset=%s", p.cfg.Dataset)
		return nil
	}

	var (
		deviceQuery   url.Values
		userQueryInit url.Values
		err           error
	)

	// Get user changes.
	if !fullSync && state.nextDevices != "" {
		deviceQuery, err = url.ParseQuery(state.nextDevices)
		if err != nil {
			p.logger.Warnf("failed to parse next query: %v", err)
		}
	}
	if deviceQuery == nil {
		// Use "search" because of recommendation on Okta dev documentation:
		// https://developer.okta.com/docs/reference/user-query/.
		// Search term of "status pr" is required so that we get DEPROVISIONED
		// users; a nil query is more efficient, but excludes these users.
		// There is no equivalent documentation for devices, so we assume the
		// behaviour is the same.
		deviceQuery = url.Values{"search": []string{"status pr"}}
	}
	if p.cfg.BatchSize > 0 {
		// If limit is not specified, the API default is used in the case
		// that we are using, this is 200.
		//
		// See:
		//  https://developer.okta.com/docs/api/openapi/okta-management/management/tag/User/#tag/User/operation/listUsers!in=query&path=limit&t=request
		deviceQuery.Set("limit", strconv.Itoa(p.cfg.BatchSize))
	}
	// Start user queries from the same time point. This must not
	// be mutated since we may perform multiple batched gets over
	// multiple devices.
	userQueryInit = cloneURLValues(deviceQuery)

	var (
		n           int
		lastUpdated time.Time
	)
	for {
		batch, h, err := okta.GetDeviceDetails(ctx, p.client, p.cfg.OktaDomain, p.getAuthToken(), "", deviceQuery, p.lim, p.logger)
		if err != nil {
			p.logger.Debugf("received %d devices from API", n)
			return err
		}
		p.logger.Debugf("received batch of %d devices from API", len(batch))

		for i, d := range batch {
			userQuery := cloneURLValues(userQueryInit)
			for {
				// TODO: Consider softening the response to errors here. If we fail to get users
				// from a device, do we want to fail completely? There are arguments in both
				// directions. We _could_ keep a multierror and return that in the end, which
				// would guarantee progression, but may result in holes in the data. What we are
				// doing at the moment (both here and in doFetchUsers) guarantees no holes, but
				// at the cost of potentially not making progress.

				const omit = okta.OmitCredentials | okta.OmitCredentialsLinks | okta.OmitTransitioningToStatus

				users, h, err := okta.GetDeviceUsers(ctx, p.client, p.cfg.OktaDomain, p.getAuthToken(), d.ID, userQuery, omit, p.lim, p.logger)
				if err != nil {
					p.logger.Debugf("received %d device users from API", len(users))
					return err
				}
				p.logger.Debugf("received batch of %d device users from API", len(users))

				// Users are not stored in the state as they are in doFetchUsers. We expect
				// them to already have been discovered/stored from that call and are stored
				// associated with the device undecorated with discovery state. Or, if the
				// the dataset is set to "devices", then we have been asked not to care about
				// this detail.
				batch[i].Users = append(batch[i].Users, users...)

				next, err := okta.Next(h)
				if err != nil {
					if err == io.EOF {
						break
					}
					p.logger.Debugf("received %d devices from API", n)
					return err
				}
				userQuery = next
			}
		}

		if fullSync {
			for _, d := range batch {
				publish(state.storeDevice(d))
				if d.LastUpdated.After(lastUpdated) {
					lastUpdated = d.LastUpdated
				}
			}
		} else {
			for _, d := range batch {
				sd := state.storeDevice(d)
				publish(sd)
				n++
				if d.LastUpdated.After(lastUpdated) {
					lastUpdated = d.LastUpdated
				}
			}
		}

		next, err := okta.Next(h)
		if err != nil {
			if err == io.EOF {
				break
			}
			p.logger.Debugf("received %d devices from API", n)
			return err
		}
		deviceQuery = next
	}

	// Prepare query for next update. This is any record that was updated
	// at or after the last updated record we saw this round. Use this rather
	// than time.Now() since we may have received stale records. Use ge
	// rather than gt since timestamps are second resolution, so we may not
	// have a complete set from that timestamp.
	deviceQuery = url.Values{}
	deviceQuery.Add("search", fmt.Sprintf(`lastUpdated ge "%s" and status pr`, lastUpdated.Format(okta.ISO8601)))
	state.nextDevices = deviceQuery.Encode()

	p.logger.Debugf("received %d devices from API", n)
	return nil
}

// doFetchGroups fetches the org's groups. If fullSync is true any stored
// pagination cursor is ignored, forcing a full listing.
//
// The listing is org-wide rather than derived from the groups seen on each
// user, because a group with no members appears in no user's membership and
// would otherwise never be collected at all. The org-wide response also
// carries the group's type and timestamps, which the per-user endpoint omits.
func (p *oktaInput) doFetchGroups(ctx context.Context, state *stateStore, fullSync bool, publish func(g *Group)) error {
	if !p.cfg.wantGroups() {
		p.logger.Debugf("Skipping group collection from API: dataset=%s", p.cfg.Dataset)
		return nil
	}

	var (
		query url.Values
		err   error
	)
	if !fullSync && state.nextGroups != "" {
		query, err = url.ParseQuery(state.nextGroups)
		if err != nil {
			p.logger.Warnf("failed to parse next groups query: %v", err)
		}
	}
	if query == nil {
		query = url.Values{}
	}
	if p.cfg.BatchSize > 0 {
		query.Set("limit", strconv.Itoa(p.cfg.BatchSize))
	}

	// The application assignments are fetched once for the whole sync, not
	// once per group. A failure here is not fatal: the group nodes are still
	// worth collecting without the roles they grant.
	var appRoles *groupAppRoles
	if p.cfg.wantGroupAppRoles() {
		appRoles, err = p.fetchGroupAppRoles(ctx)
		if err != nil {
			p.logger.Warnf("failed to collect group application roles: %v", err)
		}
	}

	var (
		n           int
		lastUpdated time.Time
	)
	for {
		batch, h, err := okta.GetGroups(ctx, p.client, p.cfg.OktaDomain, p.getAuthToken(), query, p.lim, p.logger)
		if err != nil {
			p.logger.Debugf("received %d groups from API", n)
			return err
		}
		p.logger.Debugf("received batch of %d groups from API", len(batch))

		for _, g := range batch {
			sg := state.storeGroup(g)
			groupName, _ := g.Profile["name"].(string)
			sg.AppAssignments = appRoles.forGroup(g.ID, groupName)
			publish(sg)
			n++
			if g.LastUpdated != nil && g.LastUpdated.After(lastUpdated) {
				lastUpdated = *g.LastUpdated
			}
		}

		next, err := okta.Next(h)
		if err != nil {
			if err == io.EOF {
				break
			}
			p.logger.Debugf("received %d groups from API", n)
			return err
		}
		query = next
	}

	// Prepare the query for the next update. The cursor tracks lastUpdated,
	// which covers renames and profile edits. Membership changes move
	// lastMembershipUpdated instead and are deliberately not tracked: the
	// group document carries no members, membership reaches the graph from
	// the user side.
	if !lastUpdated.IsZero() {
		query = url.Values{}
		query.Add("search", fmt.Sprintf(`lastUpdated ge "%s"`, lastUpdated.Format(okta.ISO8601)))
		state.nextGroups = query.Encode()
	}

	p.logger.Debugf("received %d groups from API", n)
	return nil
}

// fetchGroupAppRoles returns, per group ID, the application assignments that
// grant it roles. The listing is per application rather than per group: one
// call finds the applications, then one paged listing per application returns
// every group assigned to it. That keeps the cost proportional to the number
// of federation applications, which is small, rather than to the number of
// groups.
func (p *oktaInput) fetchGroupAppRoles(ctx context.Context) (*groupAppRoles, error) {
	out := &groupAppRoles{byGroupID: make(map[string][]okta.AppAssignment)}

	for _, name := range p.cfg.groupAppNames() {
		query := url.Values{}
		query.Set("filter", fmt.Sprintf(`name eq %q`, name))
		if p.cfg.BatchSize > 0 {
			query.Set("limit", strconv.Itoa(p.cfg.BatchSize))
		}

		var apps []okta.App
		for {
			batch, h, err := okta.GetApps(ctx, p.client, p.cfg.OktaDomain, p.getAuthToken(), query, p.lim, p.logger)
			if err != nil {
				return nil, fmt.Errorf("failed to list %s applications: %w", name, err)
			}
			apps = append(apps, batch...)

			next, err := okta.Next(h)
			if err != nil {
				if err == io.EOF {
					break
				}
				return nil, err
			}
			query = next
		}
		if len(apps) == 0 {
			p.logger.Infof("no %s application found, no group roles to collect", name)
			continue
		}

		for _, app := range apps {
			// With group mapping enabled the application derives roles from
			// group names and stores nothing on the assignment, usually
			// dropping the explicit assignment altogether. Listing its groups
			// would return an empty set, so take the mapper instead.
			mapper, err := okta.NewGroupRoleMapper(app)
			if err != nil {
				return nil, err
			}
			if mapper != nil {
				p.logger.Infof("application %s maps roles from group names", app.ID)
				out.mappers = append(out.mappers, mapper)
				continue
			}

			groupQuery := url.Values{}
			if p.cfg.BatchSize > 0 {
				groupQuery.Set("limit", strconv.Itoa(p.cfg.BatchSize))
			}
			for {
				batch, h, err := okta.GetAppGroupAssignments(ctx, p.client, p.cfg.OktaDomain, p.getAuthToken(), app.ID, groupQuery, p.lim, p.logger)
				if err != nil {
					return nil, fmt.Errorf("failed to list group assignments for application %s: %w", app.ID, err)
				}
				for _, a := range batch {
					out.byGroupID[a.ID] = append(out.byGroupID[a.ID], okta.AppAssignment{
						AppID:    app.ID,
						AppName:  app.Name,
						AppLabel: app.Label,
						Profile:  a.Profile,
						Roles:    okta.NormalizeSAMLRoles(a.Profile),
					})
				}

				next, err := okta.Next(h)
				if err != nil {
					if err == io.EOF {
						break
					}
					return nil, err
				}
				groupQuery = next
			}
		}
	}

	return out, nil
}

// groupAppRoles holds the result of reading the configured applications. The
// two fields are the two ways an application can express what it grants a
// group: byGroupID for applications that store roles on the assignment, and
// mappers for those that derive them from the group's name.
type groupAppRoles struct {
	byGroupID map[string][]okta.AppAssignment
	mappers   []*okta.GroupRoleMapper
}

// forGroup returns everything the configured applications grant one group.
func (g *groupAppRoles) forGroup(id, name string) []okta.AppAssignment {
	if g == nil {
		return nil
	}
	assignments := g.byGroupID[id]
	for _, m := range g.mappers {
		if a := m.Assignment(name); a != nil {
			assignments = append(assignments, *a)
		}
	}
	return assignments
}

func cloneURLValues(a url.Values) url.Values {
	b := make(url.Values, len(a))
	for k, v := range a {
		b[k] = append(v[:0:0], v...)
	}
	return b
}

type entity interface {
	*User | *Device | *Group | okta.User
}

// publishMarker will publish a write marker document using the given beat.Client.
// If start is true, then it will be a start marker, otherwise an end marker.
func (p *oktaInput) publishMarker(ts, eventTime time.Time, inputID string, start bool, client beat.Client, tracker *kvstore.TxTracker) {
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
func (p *oktaInput) publishUser(u *User, state *stateStore, inputID string, client beat.Client, tracker *kvstore.TxTracker) {
	userDoc := mapstr.M{}

	_, _ = userDoc.Put("okta", u.User)
	_, _ = userDoc.Put("labels.identity_source", inputID)
	_, _ = userDoc.Put("user.id", u.ID)
	_, _ = userDoc.Put("groups", u.Groups)
	_, _ = userDoc.Put("roles", u.Roles)
	_, _ = userDoc.Put("factors", u.Factors)
	_, _ = userDoc.Put("devices", u.Devices)
	_, _ = userDoc.Put("supervises", u.Supervises)

	switch u.State {
	case Deleted:
		_, _ = userDoc.Put("event.action", "user-deleted")
	case Discovered:
		_, _ = userDoc.Put("event.action", "user-discovered")
	case Modified:
		_, _ = userDoc.Put("event.action", "user-modified")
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
func (p *oktaInput) publishDevice(d *Device, state *stateStore, inputID string, client beat.Client, tracker *kvstore.TxTracker) {
	devDoc := mapstr.M{}

	_, _ = devDoc.Put("okta", d.Device)
	_, _ = devDoc.Put("labels.identity_source", inputID)
	_, _ = devDoc.Put("device.id", d.ID)

	switch d.State {
	case Deleted:
		_, _ = devDoc.Put("event.action", "device-deleted")
	case Discovered:
		_, _ = devDoc.Put("event.action", "device-discovered")
	case Modified:
		_, _ = devDoc.Put("event.action", "device-modified")
	}

	event := beat.Event{
		Timestamp: time.Now(),
		Fields:    devDoc,
		Private:   tracker,
	}
	tracker.Add()

	p.logger.Debugf("Publishing device %q", d.ID)

	client.Publish(event)
}

// publishGroup will publish a group document using the given beat.Client.
func (p *oktaInput) publishGroup(g *Group, state *stateStore, inputID string, client beat.Client, tracker *kvstore.TxTracker) {
	groupDoc := mapstr.M{}

	_, _ = groupDoc.Put("okta", g.Group)
	_, _ = groupDoc.Put("labels.identity_source", inputID)
	_, _ = groupDoc.Put("group.id", g.ID)
	_, _ = groupDoc.Put("app_assignments", g.AppAssignments)

	switch g.State {
	case Deleted:
		_, _ = groupDoc.Put("event.action", "group-deleted")
	case Discovered:
		_, _ = groupDoc.Put("event.action", "group-discovered")
	case Modified:
		_, _ = groupDoc.Put("event.action", "group-modified")
	}

	event := beat.Event{
		Timestamp: time.Now(),
		Fields:    groupDoc,
		Private:   tracker,
	}
	tracker.Add()

	p.logger.Debugf("Publishing group %q", g.ID)

	client.Publish(event)
}

// getAuthToken returns the appropriate authentication token for API calls.
// For OAuth2 authentication, it returns an empty string since the OAuth2 client
// handles authentication automatically. For API token authentication, it returns
// the configured token.
func (p *oktaInput) getAuthToken() string {
	if p.cfg.OAuth2 != nil && p.cfg.OAuth2.isEnabled() {
		return ""
	}
	return p.cfg.OktaToken
}
