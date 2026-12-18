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

package filestreambench

import (
	"fmt"

	"go.yaml.in/yaml/v3"
)

// sinkFilename is output.file's filename; files are named <sinkFilename>-<date>[-n].ndjson.
const sinkFilename = "delivered"

// beatConfig holds what varies in filebeat.yml between runs.
type beatConfig struct {
	CorpusGlob string
	SinkDir    string
	SinkBytes  int64 // expected size of the sink
	HTTPPort   int
}

// filebeatYML is filebeat.yml. The input sets only id and paths: everything
// else is the filestream default under test. Every other setting exists to
// observe the run.
type filebeatYML struct {
	Inputs  []filestreamYML `yaml:"filebeat.inputs"`
	Output  fileOutputYML   `yaml:"output.file"`
	Level   string          `yaml:"logging.level"`
	ToFiles bool            `yaml:"logging.to_files"`
	HTTP    bool            `yaml:"http.enabled"`
	Host    string          `yaml:"http.host"`
	Port    int             `yaml:"http.port"`
}

type filestreamYML struct {
	Type  string   `yaml:"type"`
	ID    string   `yaml:"id"`
	Paths []string `yaml:"paths"`
}

// fileOutputYML writes each event's original line. Rotation would delete
// delivered lines, so the active file is sized to hold the whole sink.
type fileOutputYML struct {
	Path          string `yaml:"path"`
	Filename      string `yaml:"filename"`
	Format        string `yaml:"codec.format.string"`
	RotateEveryKB int64  `yaml:"rotate_every_kb"`
	NumberOfFiles int    `yaml:"number_of_files"`
}

func renderBeatConfig(c beatConfig) ([]byte, error) {
	out, err := yaml.Marshal(filebeatYML{
		Inputs: []filestreamYML{{Type: "filestream", ID: "filestreambench", Paths: []string{c.CorpusGlob}}},
		Output: fileOutputYML{
			Path:          c.SinkDir,
			Filename:      sinkFilename,
			Format:        "%{[message]}",
			RotateEveryKB: 2*c.SinkBytes/1024 + 1024,
			NumberOfFiles: 2,
		},
		Level:   "info",
		ToFiles: true,
		HTTP:    true,
		Host:    "localhost",
		Port:    c.HTTPPort,
	})
	if err != nil {
		return nil, fmt.Errorf("render filebeat.yml: %w", err)
	}
	return out, nil
}
