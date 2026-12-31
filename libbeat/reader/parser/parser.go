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

package parser

import (
	"errors"
	"fmt"
	"io"

	"github.com/dustin/go-humanize"

	"github.com/elastic/beats/v7/libbeat/common/cfgtype"
	"github.com/elastic/beats/v7/libbeat/reader"
	"github.com/elastic/beats/v7/libbeat/reader/auditd"
	"github.com/elastic/beats/v7/libbeat/reader/filter"
	"github.com/elastic/beats/v7/libbeat/reader/multiline"
	"github.com/elastic/beats/v7/libbeat/reader/readfile"
	"github.com/elastic/beats/v7/libbeat/reader/readjson"
	"github.com/elastic/beats/v7/libbeat/reader/syslog"
	"github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
)

var (
	ErrNoSuchParser = errors.New("no such parser")
)

// parser transforms or translates the Content attribute of a Message.
// They are able to aggregate two or more Messages into a single one.
type Parser interface {
	io.Closer
	Next() (reader.Message, error)
}

type CommonConfig struct {
	MaxBytes       cfgtype.ByteSize        `config:"max_bytes"`
	LineTerminator readfile.LineTerminator `config:"line_terminator"`
}

type Config struct {
	Suffix string

	pCfg CommonConfig
	// parsers holds one unpacked and validated config per parser, in chain
	// order. Parsers built by Create share them, so they must not be mutated.
	parsers []any
}

func (c *Config) Unpack(cc *config.C) error {
	tmp := struct {
		Common  CommonConfig       `config:",inline"`
		Parsers []config.Namespace `config:"parsers"`
	}{
		CommonConfig{
			MaxBytes:       10 * humanize.MiByte,
			LineTerminator: readfile.AutoLineTerminator,
		},
		nil,
	}
	err := cc.Unpack(&tmp)
	if err != nil {
		return err
	}

	newC, err := NewConfig(tmp.Common, tmp.Parsers)
	if err != nil {
		return err
	}
	*c = *newC

	return nil
}

func NewConfig(pCfg CommonConfig, parsers []config.Namespace) (*Config, error) {
	var suffix string
	// gcs and azureblobstorage detect an unset reader config with
	// reflect.DeepEqual, so "parsers: []" must stay distinct from no parsers.
	var cfgs []any
	if parsers != nil {
		cfgs = make([]any, 0, len(parsers))
	}
	for _, ns := range parsers {
		name := ns.Name()
		var cfg any
		switch name {
		case "multiline":
			cfg = &multiline.Config{}
		case "ndjson":
			cfg = &readjson.ParserConfig{}
		case "container":
			c := readjson.DefaultContainerConfig()
			cfg = &c
		case "syslog":
			c := syslog.DefaultConfig()
			cfg = &c
		case "include_message":
			c := filter.DefaultConfig()
			cfg = &c
		case "auditd":
			c := auditd.DefaultConfig()
			cfg = &c
		default:
			return nil, fmt.Errorf("%s: %w", name, ErrNoSuchParser)
		}

		if err := ns.Config().Unpack(cfg); err != nil {
			return nil, fmt.Errorf("error while parsing %s parser config: %w", name, err)
		}

		if c, ok := cfg.(*readjson.ContainerJSONConfig); ok && c.Stream != readjson.All {
			if suffix != "" {
				return nil, fmt.Errorf("only one stream selection is allowed")
			}
			suffix = c.Stream.String()
		}

		cfgs = append(cfgs, cfg)
	}

	return &Config{
		Suffix:  suffix,
		pCfg:    pCfg,
		parsers: cfgs,
	}, nil
}

// Create builds the configured parser chain on top of in. It is safe for
// concurrent use. On error, in is left open for the caller to close.
func (c *Config) Create(in reader.Reader, log *logp.Logger) (Parser, error) {
	p := in
	for _, cfg := range c.parsers {
		switch cfg := cfg.(type) {
		case *multiline.Config:
			var err error
			p, err = multiline.New(p, "\n", int(c.pCfg.MaxBytes), cfg, log)
			if err != nil {
				return nil, fmt.Errorf("error while creating multiline parser: %w", err)
			}
		case *readjson.ParserConfig:
			p = readjson.NewJSONParser(p, cfg, log)
		case *readjson.ContainerJSONConfig:
			p = readjson.NewContainerParser(p, cfg, int(c.pCfg.MaxBytes), log)
		case *syslog.Config:
			p = syslog.NewParser(p, cfg, log)
		case *filter.Config:
			p = filter.NewParser(p, cfg, log)
		case *auditd.Config:
			p = auditd.NewParser(p, *cfg, log)
		default:
			return nil, fmt.Errorf("unsupported parser config type %T", cfg)
		}
	}

	return p, nil
}
