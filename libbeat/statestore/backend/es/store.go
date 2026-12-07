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

package es

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/esleg/eslegclient"
	"github.com/elastic/beats/v7/libbeat/statestore/backend"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
)

// The current typical usage of the state storage is such that the consumer
// of the storage fetches all the keys and caches them at the start of the beat.
// Then the key value gets updated (Set is called) possibly frequently, so we want these operations to happen fairly fast
// and not block waiting on Elasticsearch refresh, thus the slight trade-off for performance instead of consistency.
// The value is not normally retrieved after a modification, so the inconsistency (potential refresh delay) is acceptable for our use cases.
//
// If consistency becomes a strict requirement, the storage would need to implement possibly some caching mechanism
// that would guarantee the consistency between Set/Remove/Get/Each operations at least for a given "in-memory" instance of the storage.

type store struct {
	ctx      context.Context
	cn       context.CancelFunc
	log      *logp.Logger
	name     string
	notifier *Notifier
	info     beat.Info

	chReady chan struct{}
	once    sync.Once

	// cliErr holds the error from the latest connection attempt, if it
	// failed. It is nil while an attempt is in progress. It is read
	// without mx, so that waiting for the store does not wait for a
	// connection attempt in progress.
	cliErr atomic.Pointer[error]

	mx  sync.Mutex
	cli *eslegclient.Connection

	base *baseStore
}

func openStore(ctx context.Context, log *logp.Logger, name string, notifier *Notifier, info beat.Info) (*store, error) {
	ctx, cn := context.WithCancel(ctx)
	s := &store{
		ctx:      ctx,
		cn:       cn,
		log:      log.With("name", name).With("backend", "elasticsearch"),
		name:     name,
		notifier: notifier,
		info:     info,
		chReady:  make(chan struct{}),
	}

	chCfg := make(chan *conf.C)

	unsubFn := s.notifier.Subscribe(func(c *conf.C) {
		select {
		case chCfg <- c:
		case <-ctx.Done():
		}
	})

	go s.loop(ctx, cn, unsubFn, chCfg)

	return s, nil
}

var _ backend.ReadyWaiter = (*store)(nil)

// WaitReady blocks until the store has received an Elasticsearch output
// configuration and tried to connect with it, ctx is done, or the store is
// closed. It returns the connection error if the connection failed.
func (s *store) WaitReady(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		return s.ctx.Err()
	case <-s.chReady:
		// A connection attempt ended by Close fails with a connection
		// error; report that the store is closed instead.
		if err := s.ctx.Err(); err != nil {
			return err
		}
		if err := s.cliErr.Load(); err != nil {
			return *err
		}
		return nil
	}
}

func (s *store) waitReady() error {
	return s.WaitReady(s.ctx)
}

func (s *store) Close() error {
	// Cancel before taking mx, which configure holds while it connects,
	// so that Close ends a connection attempt instead of waiting for it.
	if s.cn != nil {
		s.cn()
	}

	s.mx.Lock()
	defer s.mx.Unlock()

	if s.cli != nil {
		err := s.cli.Close()
		s.cli = nil
		return err
	}
	return nil
}

func (s *store) Has(key string) (bool, error) {
	if err := s.waitReady(); err != nil {
		return false, err
	}
	s.mx.Lock()
	defer s.mx.Unlock()

	return s.base.Has(key)
}

func (s *store) Get(key string, to any) error {
	if err := s.waitReady(); err != nil {
		return err
	}
	s.mx.Lock()
	defer s.mx.Unlock()

	return s.base.Get(key, to)
}

func (s *store) Set(key string, value any) error {
	if err := s.waitReady(); err != nil {
		return err
	}
	s.mx.Lock()
	defer s.mx.Unlock()

	return s.base.Set(key, value)
}

func (s *store) Remove(key string) error {
	if err := s.waitReady(); err != nil {
		return err
	}
	s.mx.Lock()
	defer s.mx.Unlock()

	return s.base.Remove(key)
}

func (s *store) Each(fn func(string, backend.ValueDecoder) (bool, error)) error {
	if err := s.waitReady(); err != nil {
		return err
	}

	s.mx.Lock()
	defer s.mx.Unlock()

	return s.base.Each(fn)
}

func (s *store) configure(ctx context.Context, c *conf.C) {
	s.log.Info("Configuring ES store")
	s.mx.Lock()
	defer s.mx.Unlock()

	if s.cli != nil {
		_ = s.cli.Close()
		s.cli = nil
	}
	s.cliErr.Store(nil)

	cli, err := eslegclient.NewConnectedClient(ctx, c, s.info)
	switch {
	case err != nil && ctx.Err() != nil:
		s.log.Debugf("ES store, connection attempt cancelled: %v", err)
		s.cliErr.Store(&err)
	case err != nil:
		s.log.Errorf("ES store, failed to create elasticsearch client: %v", err)
		s.cliErr.Store(&err)
	default:
		s.base = NewStore(ctx, s.log, cli, s.name)
		s.cli = cli
	}

	// Signal store is ready
	s.once.Do(func() {
		close(s.chReady)
	})

}

func (s *store) loop(ctx context.Context, cn context.CancelFunc, unsubFn UnsubscribeFunc, chCfg chan *conf.C) {
	defer cn()

	// Unsubscribe on exit
	defer unsubFn()

	defer s.log.Debug("ES store exit main loop")

	for {
		select {
		case <-ctx.Done():
			return
		case cu := <-chCfg:
			s.configure(ctx, cu)
		}
	}
}
