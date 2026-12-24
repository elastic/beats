// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package oauth2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
)

func testSetupServer(t *testing.T, expectedClientSecret string, tokenValue string, expiresIn int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := authResponse{
			TokenType:    "Bearer",
			AccessToken:  tokenValue,
			ExpiresIn:    expiresIn,
			ExtExpiresIn: expiresIn,
		}
		data, err := json.Marshal(payload)
		require.NoError(t, err)
		require.Equal(t, expectedClientSecret, r.FormValue("client_secret"))

		_, err = w.Write(data)
		require.NoError(t, err)

		w.Header().Add("Content-Type", "application/json")
	}))
}

func testSetupErrServer(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := authResponse{
			Error:            "invalid client",
			ErrorDescription: "AADSTS7000215: Invalid client secret provided. Ensure the secret being sent in the request is the client secret value, not the client secret ID, for a secret added to app 'TEST-APP'.\\r\\nTrace ID: TRACE-ID\\r\\nCorrelation ID: CORRELATION-ID\\r\\nTimestamp: 2023-04-21 14:01:54Z",
			ErrorCodes:       []int{7000215},
			TraceID:          "TRACE-ID",
			CorrelationID:    "CORRELATION-ID",
			ErrorURI:         "https://login.microsoftonline.com/error?code=7000215",
		}
		data, err := json.Marshal(payload)
		require.NoError(t, err)

		w.WriteHeader(http.StatusUnauthorized)
		_, err = w.Write(data)
		require.NoError(t, err)

		w.Header().Add("Content-Type", "application/json")
	}))
}

func TestRenew(t *testing.T) {
	t.Run("new-token", func(t *testing.T) {
		value := "test-value"
		expiresIn := 1000

		clientSecret := "value&chars=to|escape" // #nosec G101
		srv := testSetupServer(t, clientSecret, value, expiresIn)
		defer srv.Close()

		cfg, err := config.NewConfigFrom(&conf{
			Endpoint: "http://" + srv.Listener.Addr().String(),
			Secret:   clientSecret,
			ClientID: "client-id",
			TenantID: "tenant-id",
		})
		require.NoError(t, err)

		auth, err := New(cfg, logp.L())
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		gotToken, err := auth.Token(ctx)
		require.NoError(t, err)

		require.WithinDuration(t, time.Now().Add(time.Duration(expiresIn)*time.Second), auth.(*oauth2).expires, 5*time.Second)
		require.Equal(t, value, gotToken)
	})

	t.Run("cached-token", func(t *testing.T) {
		cachedToken := "cached-value"
		expireTime := time.Now().Add(1000 * time.Second)

		srv := testSetupServer(t, "no-client-secret-used", cachedToken, 1000)
		defer srv.Close()

		cfg, err := config.NewConfigFrom(&conf{
			Endpoint: "http://" + srv.Listener.Addr().String(),
			Secret:   "value",
			ClientID: "client-id",
			TenantID: "tenant-id",
		})
		require.NoError(t, err)

		auth, err := New(cfg, logp.L())
		require.NoError(t, err)

		auth.(*oauth2).expires = expireTime
		auth.(*oauth2).token = cachedToken

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		gotToken, err := auth.Token(ctx)
		require.NoError(t, err)

		require.Equal(t, expireTime, auth.(*oauth2).expires)
		require.Equal(t, cachedToken, gotToken)
	})

	t.Run("invalid-token", func(t *testing.T) {
		srv := testSetupErrServer(t)
		defer srv.Close()

		cfg, err := config.NewConfigFrom(&conf{
			Endpoint: "http://" + srv.Listener.Addr().String(),
			Secret:   "value",
			ClientID: "client-id",
			TenantID: "tenant-id",
		})
		require.NoError(t, err)

		auth, err := New(cfg, logp.L())
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, err = auth.Token(ctx)
		require.Error(t, err)

		require.ErrorContains(t, err, "invalid client")
		require.ErrorContains(t, err, "Invalid client secret provided")
	})
}

// TestNewTimeout checks that token requests time out by default.
func TestNewTimeout(t *testing.T) {
	cfg, err := config.NewConfigFrom(map[string]any{
		"client_id": "client",
		"tenant_id": "tenant",
		"secret":    "secret",
	})
	if err != nil {
		t.Fatalf("make config: %v", err)
	}
	a, err := New(cfg, logp.NewNopLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	impl, ok := a.(*oauth2)
	if !ok {
		t.Fatalf("New returned a %T; want *oauth2", a)
	}
	if got, want := impl.client.Timeout, 90*time.Second; got != want {
		t.Errorf("client timeout = %v; want %v", got, want)
	}
}
