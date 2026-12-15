// Licensed to Elasticsearch B.V. under one or more contributor
// license agreements. See the NOTICE file distributed with
// this work for additional information regarding copyright
// ownership. Elasticsearch B.V. licenses this file to you under
// the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package v2

import (
	"fmt"

	"github.com/elastic/beats/v7/libbeat/feature"
)

// Plugin describes an input type. Input types should provide a constructor
// function that requires dependencies to be passed and fills out the Plugin structure.
// The Manager is used to finally create and manage inputs of the same type.
// The input-stateless and input-cursor packages, as well as the ConfigureWith function provide
// sample input managers.
//
// Example (stateless input):
//
//	func Plugin() input.Plugin {
//	    return input.Plugin{
//	        Name: "myservice",
//	        Stability: feature.Stable,
//	        Deprecated: false,
//	        Info: "collect data from myservice",
//	        Manager: stateless.NewInputManager(configure),
//	    }
//	}
type Plugin struct {
	// Name of the input type.
	Name string

	// Configure the input stability. If the stability is not 'Stable' a message
	// is logged when the input type is configured.
	Stability feature.Stability

	// Deprecated marks the plugin as deprecated. If set a deprecation message is logged if
	// an input is configured.
	Deprecated bool

	// Info contains a short description of the input type.
	Info string

	// Doc contains an optional longer description.
	Doc string

	// Manager MUST be configured. The manager is used to create the inputs.
	Manager InputManager

	// ExcludeFromFIPS indicates whether this plugin should not be usable in
	// FIPS-capable Filebeat distributions. If set to true, FIPS-capable Filebeat
	// distributions will exit with an error if this plugin is configured for use.
	ExcludeFromFIPS bool

	// Stateful says the input carries state in memory from one cycle to the
	// next (see Context.Schedule) that it cannot rebuild from what it
	// persists. CEL is an example: only the cursor of a program's state is
	// persisted. A runtime that schedules cycles itself must keep such an
	// input alive between cycles rather than create it again for each one.
	// Standalone Filebeat and the Beats receivers keep every input alive and
	// ignore it.
	Stateful bool
}

func (p Plugin) validate() error {
	if p.Name == "" {
		return fmt.Errorf("input plugin without name found")
	}
	switch p.Stability {
	case feature.Beta, feature.Experimental, feature.Stable:
		break
	default:
		return fmt.Errorf("plugin '%v' has stability not set", p.Name)
	}
	if p.Manager == nil {
		return fmt.Errorf("invalid plugin (%v) structure detected", p.Name)
	}
	return nil
}
