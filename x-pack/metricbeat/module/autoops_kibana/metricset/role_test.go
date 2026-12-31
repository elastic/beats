// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package metricset

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/elastic/beats/v7/pkg/mapstr"
)

func TestResolveRole(t *testing.T) {
	component := func(c string) mapstr.M { return mapstr.M{"ece": mapstr.M{"component": c}} }

	for _, tc := range []struct {
		name   string
		cfg    string
		fields mapstr.M
		role   Role
		source RoleSource
	}{
		{"setting ui", "ui", nil, RoleUI, ReasonRoleSetting},
		{"setting background_tasks", "background_tasks", nil, RoleBackgroundTasks, ReasonRoleSetting},
		{"setting single", "single", nil, RoleSingle, ReasonRoleSetting},
		{"setting wins over the component", "ui", component("kibana-background-tasks"), RoleUI, ReasonRoleSetting},
		{"component kibana-ui", "", component("kibana-ui"), RoleUI, ReasonECEComponent},
		{"component kibana-background-tasks", "", component("kibana-background-tasks"), RoleBackgroundTasks, ReasonECEComponent},
		{"component kibana", "", component("kibana"), RoleSingle, ReasonECEComponent},
		{"component as a plain map", "", mapstr.M{"ece": map[string]any{"component": "kibana-ui"}}, RoleUI, ReasonECEComponent},
		{"invalid setting falls back to the component", "primary", component("kibana-ui"), RoleUI, ReasonECEComponent},
		{"neither", "", nil, RoleUnknown, ""},
		{"fields without ece", "", mapstr.M{"other": "x"}, RoleUnknown, ""},
		{"other component", "", component("elasticsearch"), RoleUnknown, ""},
		{"invalid setting and no component", "primary", nil, RoleUnknown, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			role, source := ResolveRole(tc.cfg, tc.fields)
			assert.Equal(t, tc.role, role)
			assert.Equal(t, tc.source, source)
		})
	}
}

func TestNodeRoles(t *testing.T) {
	assert.Equal(t, "ui", RoleUI.NodeRoles())
	assert.Equal(t, "background_tasks", RoleBackgroundTasks.NodeRoles())
	assert.Equal(t, "background_tasks,ui", RoleSingle.NodeRoles())
	assert.Equal(t, "background_tasks,ui", RoleUnknown.NodeRoles())
}
