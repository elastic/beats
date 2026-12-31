// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package metricset

import "github.com/elastic/beats/v7/pkg/mapstr"

// Role is what a Kibana process does in a deployment that splits the UI from
// the background tasks.
type Role string

const (
	RoleUnknown         Role = "unknown"
	RoleUI              Role = "ui"
	RoleBackgroundTasks Role = "background_tasks"
	RoleSingle          Role = "single"
)

// RoleSource says where a resolved role came from, as the reason code of a
// role_not_applicable status: ReasonRoleSetting, ReasonECEComponent, or empty
// when the role is unknown.
type RoleSource = Reason

// ResolveRole returns the role set in the module config, else the one the
// `ece.component` field of the entry names, else RoleUnknown. A config value
// that is not a role is ignored.
func ResolveRole(cfg string, fields mapstr.M) (Role, RoleSource) {
	switch role := Role(cfg); role {
	case RoleUI, RoleBackgroundTasks, RoleSingle:
		return role, ReasonRoleSetting
	}

	component, _ := fields.GetValue("ece.component")
	switch component {
	case "kibana":
		return RoleSingle, ReasonECEComponent
	case "kibana-ui":
		return RoleUI, ReasonECEComponent
	case "kibana-background-tasks":
		return RoleBackgroundTasks, ReasonECEComponent
	}
	return RoleUnknown, ""
}

// NodeRoles returns the value of the `service.node.roles` resource attribute.
// A process of unknown role is polled like a single one, so it reports both roles.
func (r Role) NodeRoles() string {
	switch r {
	case RoleUI:
		return "ui"
	case RoleBackgroundTasks:
		return "background_tasks"
	}
	return "background_tasks,ui"
}
