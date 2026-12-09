// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package metricset

import (
	"sync"

	"github.com/elastic/beats/v7/metricbeat/mb"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/mapstr"
)

// ModuleName is the name of the module the metricsets belong to.
const ModuleName = "autoops_kibana"

// Module is shared by the metricsets of one module entry, which polls one
// Kibana process for each of its hosts. It lives here and not in the module
// package because the metricsets use it, and the module package imports this one.
type Module struct {
	mb.BaseModule
	role       Role
	roleSource RoleSource
	limiter    LogLimiter

	mu    sync.Mutex
	hosts map[string]*host // by host:port
	open  int              // metricsets that are not closed
}

// host is what the metricsets of one host:port share.
type host struct {
	state  HostState
	client *Client // created by the first request, so a config check opens nothing
}

// NewModule is the factory of the module. It only reads the config, and a
// `role` that is not a role is ignored.
func NewModule(base mb.BaseModule) (mb.Module, error) {
	var cfg struct {
		Role   string   `config:"role"`
		Fields mapstr.M `config:"fields"`
	}
	if err := base.UnpackConfig(&cfg); err != nil {
		return nil, err
	}
	m := &Module{BaseModule: base, hosts: make(map[string]*host)}
	m.role, m.roleSource = ResolveRole(cfg.Role, cfg.Fields)
	if cfg.Role != "" && m.roleSource != ReasonRoleSetting {
		base.Logger.Warnf("ignoring the role %q: it is not one of ui, background_tasks, single", cfg.Role)
	}
	return m, nil
}

// attach registers a metricset of the host:port and returns the state it shares.
func (m *Module) attach(hostPort string) *HostState {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.open++
	h, ok := m.hosts[hostPort]
	if !ok {
		h = new(host)
		m.hosts[hostPort] = h
	}
	return &h.state
}

// client returns the client of the host, which the first call creates.
func (m *Module) client(hd mb.HostData, l *logp.Logger) (*Client, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.hosts[hd.Host]
	if h.client == nil {
		c, err := NewClient(m, hd, l)
		if err != nil {
			return nil, err
		}
		h.client = c
	}
	return h.client, nil
}

// release is called by a closing metricset; the last one closes the clients.
func (m *Module) release() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.open--; m.open > 0 {
		return
	}
	for _, h := range m.hosts {
		if h.client != nil {
			h.client.Close()
		}
	}
}
