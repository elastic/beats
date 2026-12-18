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

package syslog

import (
	"fmt"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/elastic/beats/v7/filebeat/harvester"
	"github.com/elastic/beats/v7/filebeat/inputsource"
	"github.com/elastic/beats/v7/filebeat/inputsource/common/streaming"
	"github.com/elastic/beats/v7/filebeat/inputsource/tcp"
	"github.com/elastic/beats/v7/filebeat/inputsource/udp"
	"github.com/elastic/beats/v7/filebeat/inputsource/unix"
	"github.com/elastic/beats/v7/libbeat/common/cfgtype"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
)

type config struct {
	harvester.ForwarderConfig `config:",inline"`
	Format                    syslogFormat      `config:"format"`
	Protocol                  conf.Namespace    `config:"protocol"`
	Timezone                  *cfgtype.Timezone `config:"timezone"`
}

type syslogFormat int

const (
	syslogFormatRFC3164 = iota
	syslogFormatRFC5424
	syslogFormatAuto
)

var syslogFormats = map[string]syslogFormat{
	"rfc3164": syslogFormatRFC3164,
	"rfc5424": syslogFormatRFC5424,
	"auto":    syslogFormatAuto,
}

// defaultConfig returns a new config on every call because Unpack writes the
// configured timezone into Timezone, which inputs must not share.
func defaultConfig() config {
	return config{
		Type:     "syslog",
		Format:   syslogFormatRFC3164,
		Timezone: cfgtype.MustNewTimezone("Local"),
	}
}

type syslogTCP struct {
	tcp.Config    `config:",inline"`
	LineDelimiter string                `config:"line_delimiter" validate:"nonzero"`
	Framing       streaming.FramingType `config:"framing"`
}

var defaultTCP = syslogTCP{
	Config: tcp.Config{
		Timeout:        time.Minute * 5,
		MaxMessageSize: 20 * humanize.MiByte,
	},
	LineDelimiter: "\n",
}

type syslogUnix struct {
	unix.Config `config:",inline"`
}

func defaultUnix() syslogUnix {
	return syslogUnix{
		Config: unix.Config{
			Timeout:        time.Minute * 5,
			MaxMessageSize: 20 * humanize.MiByte,
			LineDelimiter:  "\n",
		},
	}
}

var defaultUDP = udp.Config{
	MaxMessageSize: 10 * humanize.KiByte,
	Timeout:        time.Minute * 5,
}

func factory(
	nf inputsource.NetworkFunc,
	config conf.Namespace,
	logger *logp.Logger,
) (inputsource.Network, error) {
	n, cfg := config.Name(), config.Config()

	switch n {
	case tcp.Name:
		config := defaultTCP
		if err := cfg.Unpack(&config); err != nil {
			return nil, err
		}

		splitFunc, err := streaming.SplitFunc(config.Framing, []byte(config.LineDelimiter))
		if err != nil {
			return nil, err
		}

		tcpLogger := logger.Named("input.syslog.tcp").With("address", config.Config.Host)
		factory := streaming.SplitHandlerFactory(inputsource.FamilyTCP, tcpLogger, tcp.MetadataCallback, nf, splitFunc)

		return tcp.New(&config.Config, factory, tcpLogger)
	case unix.Name:
		config := defaultUnix()
		if err := cfg.Unpack(&config); err != nil {
			return nil, err
		}

		unixLogger := logger.Named("input.syslog.unix").With("path", config.Config.Path)

		return unix.New(unixLogger, &config.Config, nf)

	case udp.Name:
		config := defaultUDP
		if err := cfg.Unpack(&config); err != nil {
			return nil, err
		}
		udpLogger := logger.Named("input.syslog.udp").With("address", config.Host)
		return udp.New(&config, nf, udpLogger), nil
	default:
		return nil, fmt.Errorf("you must choose between TCP or UDP")
	}
}

func (f *syslogFormat) Unpack(value string) error {
	format, ok := syslogFormats[value]
	if !ok {
		return fmt.Errorf("invalid format '%s'", value)
	}
	*f = format
	return nil
}
