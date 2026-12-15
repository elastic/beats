// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//nolint:gosec // There are no secrets in this file.
package okta

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"golang.org/x/oauth2"

	"github.com/elastic/beats/v7/libbeat/common"
)

func TestOAuth2ConfigValidation(t *testing.T) {
	tests := []struct {
		name    string
		config  *oAuth2Config
		wantErr bool
	}{
		{
			name: "valid oauth2 config with jwk_json",
			config: &oAuth2Config{
				Enabled:  boolPtr(true),
				ClientID: "test-client",
				Scopes:   []string{"okta.users.read"},
				TokenURL: "https://test.okta.com/oauth2/v1/token",
				OktaJWKJSON: common.JSONBlob(`{
					"kty": "RSA",
					"n": "test-n",
					"e": "AQAB",
					"d": "test-d",
					"p": "test-p",
					"q": "test-q",
					"dp": "test-dp",
					"dq": "test-dq",
					"qi": "test-qi"
				}`),
			},
			wantErr: false,
		},
		{
			name: "valid oauth2 config with jwk_pem",
			config: &oAuth2Config{
				Enabled:  boolPtr(true),
				ClientID: "test-client",
				Scopes:   []string{"okta.users.read"},
				TokenURL: "https://test.okta.com/oauth2/v1/token",
				OktaJWKPEM: `
-----BEGIN PRIVATE KEY-----
MIIEvAIBADANBgkqhkiG9w0BAQEFAASCBKYwggSiAgEAAoIBAQCOuef3HMRhohVT
5kSoAJgV+atpDjkwTwkOq+ImnbBlv75GaApG90w8VpjXjhqN/1KJmwfyrKiquiMq
OPu+o/672Dys5rUAaWSbT7wRF1GjLDDZrM0GHRdV4DGxM/LKI8I5yE1Mx3EzV+D5
ZLmcRc5U4oEoMwtGpr0zRZ7uUr6a28UQwcUsVIPItc1/9rERlo1WTv8dcaj4ECC3
2Sc0y/F+9XqwJvLd4Uv6ckzP0Sv4tbDA+7jpD9MneAIUiZ4LVj2cwbBd+YRY6jXx
MkevcCSmSX60clBY1cIFkw1DYHqtdHEwAQcQHLGMoi72xRP2qrdzIPsaTKVYoHVo
WA9vADdHAgMBAAECggEAIlx7jjCsztyYyeQsL05FTzUWoWo9NnYwtgmHnshkCXsK
MiUmJEOxZO1sSqj5l6oakupyFWigCspZYPbrFNCiqVK7+NxqQzkccY/WtT6p9uDS
ufUyPwCN96zMCd952lSVlBe3FH8Hr9a+YQxw60CbFjCZ67WuR0opTsi6JKJjJSDb
TQQZ4qJR97D05I1TgfmO+VO7G/0/dDaNHnnlYz0AnOgZPSyvrU2G5cYye4842EMB
ng81xjHD+xp55JNui/xYkhmYspYhrB2KlEjkKb08OInUjBeaLEAgA1r9yOHsfV/3
DQzDPRO9iuqx5BfJhdIqUB1aifrye+sbxt9uMBtUgQKBgQDVdfO3GYT+ZycOQG9P
QtdMn6uiSddchVCGFpk331u6M6yafCKjI/MlJDl29B+8R5sVsttwo8/qnV/xd3cn
pY14HpKAsE4l6/Ciagzoj+0NqfPEDhEzbo8CyArcd7pSxt3XxECAfZe2+xivEPHe
gFO60vSFjFtvlLRMDMOmqX3kYQKBgQCrK1DISyQTnD6/axsgh2/ESOmT7n+JRMx/
YzA7Lxu3zGzUC8/sRDa1C41t054nf5ZXJueYLDSc4kEAPddzISuCLxFiTD2FQ75P
lHWMgsEzQObDm4GPE9cdKOjoAvtAJwbvZcjDa029CDx7aCaDzbNvdmplZ7EUrznR
55U8Wsm8pwKBgBytxTmzZwfbCgdDJvFKNKzpwuCB9TpL+v6Y6Kr2Clfg+26iAPFU
MiWqUUInGGBuamqm5g6jI5sM28gQWeTsvC4IRXyes1Eq+uCHSQax15J/Y+3SSgNT
9kjUYYkvWMwoRcPobRYWSZze7XkP2L8hFJ7EGvAaZGqAWxzgliS9HtnhAoGAONZ/
UqMw7Zoac/Ga5mhSwrj7ZvXxP6Gqzjofj+eKqrOlB5yMhIX6LJATfH6iq7cAMxxm
Fu/G4Ll4oB3o5wACtI3wldV/MDtYfJBtoCTjBqPsfNOsZ9hMvBATlsc2qwzKjsAb
tFhzTevoOYpSD75EcSS/G8Ec2iN9bagatBnpl00CgYBVqAOFZelNfP7dj//lpk8y
EUAw7ABOq0S9wkpFWTXIVPoBQUipm3iAUqGNPmvr/9ShdZC9xeu5AwKram4caMWJ
ExRhcDP1hFM6CdmSkIYEgBKvN9N0O4Lx1ba34gk74Hm65KXxokjJHOC0plO7c7ok
LNV/bIgMHOMoxiGrwyjAhg==
-----END PRIVATE KEY-----
`,
			},
			wantErr: false,
		},
		{
			name: "invalid - bad jwk_pem data",
			config: &oAuth2Config{
				Enabled:    boolPtr(true),
				ClientID:   "test-client",
				Scopes:     []string{"okta.users.read"},
				TokenURL:   "https://test.okta.com/oauth2/v1/token",
				OktaJWKPEM: "not-valid-pem-data",
			},
			wantErr: true,
		},
		{
			name: "valid oauth2 config with client secret",
			config: &oAuth2Config{
				Enabled:      boolPtr(true),
				ClientID:     "test-client",
				ClientSecret: "test-secret",
				Scopes:       []string{"okta.users.read"},
				TokenURL:     "https://test.okta.com/oauth2/v1/token",
			},
			wantErr: false,
		},
		{
			name: "invalid - missing client.id",
			config: &oAuth2Config{
				Enabled:     boolPtr(true),
				Scopes:      []string{"okta.users.read"},
				TokenURL:    "https://test.okta.com/oauth2/v1/token",
				OktaJWKJSON: common.JSONBlob(`{"kty": "RSA"}`),
			},
			wantErr: true,
		},
		{
			name: "invalid - missing scopes",
			config: &oAuth2Config{
				Enabled:     boolPtr(true),
				ClientID:    "test-client",
				TokenURL:    "https://test.okta.com/oauth2/v1/token",
				OktaJWKJSON: common.JSONBlob(`{"kty": "RSA"}`),
			},
			wantErr: true,
		},
		{
			name: "invalid - missing token_url",
			config: &oAuth2Config{
				Enabled:     boolPtr(true),
				ClientID:    "test-client",
				Scopes:      []string{"okta.users.read"},
				OktaJWKJSON: common.JSONBlob(`{"kty": "RSA"}`),
			},
			wantErr: true,
		},
		{
			name: "invalid - mixing client secret and JWT keys",
			config: &oAuth2Config{
				Enabled:      boolPtr(true),
				ClientID:     "test-client",
				ClientSecret: "test-secret",
				Scopes:       []string{"okta.users.read"},
				TokenURL:     "https://test.okta.com/oauth2/v1/token",
				OktaJWKJSON:  common.JSONBlob(`{"kty": "RSA"}`),
			},
			wantErr: true,
		},
		{
			name: "invalid - no authentication method provided",
			config: &oAuth2Config{
				Enabled:  boolPtr(true),
				ClientID: "test-client",
				Scopes:   []string{"okta.users.read"},
				TokenURL: "https://test.okta.com/oauth2/v1/token",
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.config.Validate()
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOAuth2ConfigIsEnabled(t *testing.T) {
	tests := []struct {
		name   string
		config *oAuth2Config
		want   bool
	}{
		{
			name:   "nil config",
			config: nil,
			want:   false,
		},
		{
			name: "enabled explicitly",
			config: &oAuth2Config{
				Enabled: boolPtr(true),
			},
			want: true,
		},
		{
			name: "disabled explicitly",
			config: &oAuth2Config{
				Enabled: boolPtr(false),
			},
			want: false,
		},
		{
			name: "enabled by default",
			config: &oAuth2Config{
				Enabled: nil,
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.config.isEnabled()
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestConfValidationWithOAuth2(t *testing.T) {
	tests := []struct {
		name    string
		config  conf
		wantErr bool
	}{
		{
			name: "valid oauth2 config",
			config: conf{
				OktaDomain: "test.okta.com",
				OAuth2: &oAuth2Config{
					Enabled:  boolPtr(true),
					ClientID: "test-client",
					Scopes:   []string{"okta.users.read"},
					TokenURL: "https://test.okta.com/oauth2/v1/token",
					OktaJWKJSON: common.JSONBlob(`{
						"kty": "RSA",
						"kid": "test-key",
						"use": "sig",
						"alg": "RS256",
						"n": "test-n",
						"e": "AQAB",
						"d": "test-d",
						"p": "test-p",
						"q": "test-q",
						"dp": "test-dp",
						"dq": "test-dq",
						"qi": "test-qi"
					}`),
				},
				SyncInterval:   24 * time.Hour,
				UpdateInterval: 15 * time.Minute,
			},
			wantErr: false,
		},
		{
			name: "valid api token config",
			config: conf{
				OktaDomain:     "test.okta.com",
				OktaToken:      "test-token",
				SyncInterval:   24 * time.Hour,
				UpdateInterval: 15 * time.Minute,
			},
			wantErr: false,
		},
		{
			name: "no authentication method",
			config: conf{
				OktaDomain:     "test.okta.com",
				SyncInterval:   24 * time.Hour,
				UpdateInterval: 15 * time.Minute,
			},
			wantErr: true,
		},
		{
			name: "both authentication methods",
			config: conf{
				OktaDomain: "test.okta.com",
				OktaToken:  "test-token",
				OAuth2: &oAuth2Config{
					Enabled:  boolPtr(true),
					ClientID: "test-client",
					Scopes:   []string{"okta.users.read"},
					TokenURL: "https://test.okta.com/oauth2/v1/token",
					OktaJWKJSON: common.JSONBlob(`{
						"kty": "RSA",
						"kid": "test-key",
						"use": "sig",
						"alg": "RS256",
						"n": "test-n",
						"e": "AQAB",
						"d": "test-d",
						"p": "test-p",
						"q": "test-q",
						"dp": "test-dp",
						"dq": "test-dq",
						"qi": "test-qi"
					}`),
				},
				SyncInterval:   24 * time.Hour,
				UpdateInterval: 15 * time.Minute,
			},
			wantErr: false, // OAuth2 takes precedence
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.config.Validate()
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestGetAuthToken(t *testing.T) {
	tests := []struct {
		name     string
		config   conf
		expected string
	}{
		{
			name: "oauth2 enabled",
			config: conf{
				OAuth2: &oAuth2Config{
					Enabled: boolPtr(true),
				},
			},
			expected: "",
		},
		{
			name: "oauth2 disabled",
			config: conf{
				OktaToken: "test-token",
				OAuth2: &oAuth2Config{
					Enabled: boolPtr(false),
				},
			},
			expected: "test-token",
		},
		{
			name: "no oauth2 config",
			config: conf{
				OktaToken: "test-token",
			},
			expected: "test-token",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &oktaInput{cfg: tt.config}
			got := p.getAuthToken()
			assert.Equal(t, tt.expected, got)
		})
	}
}

func boolPtr(b bool) *bool {
	return &b
}

// testOktaJWKJSON is a JWK JSON obtained from the Okta integration.
const testOktaJWKJSON = `{ "d": "Cmhokw2MnZfX6da36nnsnQ7IPX9vE6se8_D1NgyL9j9rarYpexhlp45hswcAIFNgWA03NV848Gc0e84AW6wMbyD2E8LPI0Bd8lhdmzRE6L4or2Rxqqjk2Pr2aqGnqs4A0uTijAA7MfPF1zFFdR3EOVx499fEeTiMcLjO83IJCoNiOySDoQgt3KofX5bCbaDy2eiB83rzf0fEcWrWfTY65_Hc2c5lek-1uuF7NpELVzX80p5H-b9MOfLn0BdOGe-mJ2j5bXi-UCQ45Wxj2jdkoA_Qwb4MEtXZjp5LjcM75SrlGfVd99acML2wGZgYLGweJ0sAPDlKzGvj4ve-JT8nNw", "p": "8-UBb4psN0wRPktkh3S48L3ng4T5zR08t7nwXDYNajROrS2j7oq60dtlGY4IwgwcC0c9GDQP7NiN2IpU2uahYkGQ7lDyM_h7UfQWL5fMrsYiKgn2pUgSy5TTT8smkSLbJAD35nAH6PknsQ2PuvOlb4laiC0MXw1Rw4vT9HAEB9M", "q": "0DJkPEN0bECG_6lorlNJgIfoNahVevGKK-Yti1YZ5K-nQCuffPCwPG0oZZo_55y5LODe9W7psxnAt7wxkpAY4lK2hpHTWJSkPjqXWFYIP8trn4RZDShnJXli0i1XqPOqkiVzBZGx5nLtj2bUtmXfIU7-kneHGvLQ5EXcyQW1ISM", "dp": "Ye1PWEPSE5ndSo_m-2RoZXE6pdocmrjkijiEQ-IIHN6HwI0Ux1C4lk5rF4mqBo_qKrUd2Lv-sPB6c7mHPKVhoxwEX0vtE-TvTwacadufeYVgblS1zcNUmJ1XAzDkeV3vc1NYNhRBeM-hmjuBvGTbxh72VLsRvpCQhd186yaW17U", "dq": "jvSK7vZCUrJb_-CLCGgX6DFpuK5FQ43mmg4K58nPLb-Oz_kkId4CpPsu6dToXFi4raAad9wYi-n68i4-u6xF6eFxgyVOQVyPCkug7_7i2ysKUxXFL8u2R3z55edMca4eSQt91y0bQmlXxUeOd0-rzms3UcrQ8igYVyXBXCaXIJE", "qi": "iIY1Y4bzMYIFG7XH7gNP7C-mWi6QH4l9aGRTzPB_gPaFThvc0XKW0S0l82bfp_PPPWg4D4QpDCp7rZ6KhEA8BlNi86Vt3V6F3Hz5XiDa4ikgQNsAXiXLqf83R-y1-cwHjW70PP3U89hmalCRRFfVXcLHV77AVHqbrp9rAIo-X-I", "kty": "RSA", "e": "AQAB", "kid": "koeFQjkyiav_3Qwr3aRinCqCD2LaEHOjFnje7XlkbdI", "n": "xloTY8bAuI5AEo8JursCd7w0LmELCae7JOFaVo9njGrG8tRNqgIdjPyoGY_ABwKkmjcCMLGMA29llFDbry8rB4LTWai-h_jX4_uUUnl52mLX-lO6merL5HEPZF438Ql9Hrxs5yGzT8n865-E_3uwYSBrhTjvlZJeXYUeVHfKo8pJSSsw3RZEjBW4Tt0eFmCZnFErtTyk3oUPaYVP-8YLLAenhUDV4Lm1dC4dxqUj0Oh6XrWgIb-eYHGolMY9g9xbgyd4ir39RodA_1DOjzHWpNfCM-J5ZOtfpuKCAe5__u7L8FT0m56XOxcDoVVsz1J1VNrACWAGbhDWNjyHfL5E2Q" }`

// testOktaPEMKey is generated by https://mkjwk.org/ using the instructions at
// https://developer.okta.com/docs/guides/dpop/nonoktaresourceserver/main/#create-the-json-web-token
const testOktaPEMKey = `
-----BEGIN PRIVATE KEY-----
MIIEvAIBADANBgkqhkiG9w0BAQEFAASCBKYwggSiAgEAAoIBAQCOuef3HMRhohVT
5kSoAJgV+atpDjkwTwkOq+ImnbBlv75GaApG90w8VpjXjhqN/1KJmwfyrKiquiMq
OPu+o/672Dys5rUAaWSbT7wRF1GjLDDZrM0GHRdV4DGxM/LKI8I5yE1Mx3EzV+D5
ZLmcRc5U4oEoMwtGpr0zRZ7uUr6a28UQwcUsVIPItc1/9rERlo1WTv8dcaj4ECC3
2Sc0y/F+9XqwJvLd4Uv6ckzP0Sv4tbDA+7jpD9MneAIUiZ4LVj2cwbBd+YRY6jXx
MkevcCSmSX60clBY1cIFkw1DYHqtdHEwAQcQHLGMoi72xRP2qrdzIPsaTKVYoHVo
WA9vADdHAgMBAAECggEAIlx7jjCsztyYyeQsL05FTzUWoWo9NnYwtgmHnshkCXsK
MiUmJEOxZO1sSqj5l6oakupyFWigCspZYPbrFNCiqVK7+NxqQzkccY/WtT6p9uDS
ufUyPwCN96zMCd952lSVlBe3FH8Hr9a+YQxw60CbFjCZ67WuR0opTsi6JKJjJSDb
TQQZ4qJR97D05I1TgfmO+VO7G/0/dDaNHnnlYz0AnOgZPSyvrU2G5cYye4842EMB
ng81xjHD+xp55JNui/xYkhmYspYhrB2KlEjkKb08OInUjBeaLEAgA1r9yOHsfV/3
DQzDPRO9iuqx5BfJhdIqUB1aifrye+sbxt9uMBtUgQKBgQDVdfO3GYT+ZycOQG9P
QtdMn6uiSddchVCGFpk331u6M6yafCKjI/MlJDl29B+8R5sVsttwo8/qnV/xd3cn
pY14HpKAsE4l6/Ciagzoj+0NqfPEDhEzbo8CyArcd7pSxt3XxECAfZe2+xivEPHe
gFO60vSFjFtvlLRMDMOmqX3kYQKBgQCrK1DISyQTnD6/axsgh2/ESOmT7n+JRMx/
YzA7Lxu3zGzUC8/sRDa1C41t054nf5ZXJueYLDSc4kEAPddzISuCLxFiTD2FQ75P
lHWMgsEzQObDm4GPE9cdKOjoAvtAJwbvZcjDa029CDx7aCaDzbNvdmplZ7EUrznR
55U8Wsm8pwKBgBytxTmzZwfbCgdDJvFKNKzpwuCB9TpL+v6Y6Kr2Clfg+26iAPFU
MiWqUUInGGBuamqm5g6jI5sM28gQWeTsvC4IRXyes1Eq+uCHSQax15J/Y+3SSgNT
9kjUYYkvWMwoRcPobRYWSZze7XkP2L8hFJ7EGvAaZGqAWxzgliS9HtnhAoGAONZ/
UqMw7Zoac/Ga5mhSwrj7ZvXxP6Gqzjofj+eKqrOlB5yMhIX6LJATfH6iq7cAMxxm
Fu/G4Ll4oB3o5wACtI3wldV/MDtYfJBtoCTjBqPsfNOsZ9hMvBATlsc2qwzKjsAb
tFhzTevoOYpSD75EcSS/G8Ec2iN9bagatBnpl00CgYBVqAOFZelNfP7dj//lpk8y
EUAw7ABOq0S9wkpFWTXIVPoBQUipm3iAUqGNPmvr/9ShdZC9xeu5AwKram4caMWJ
ExRhcDP1hFM6CdmSkIYEgBKvN9N0O4Lx1ba34gk74Hm65KXxokjJHOC0plO7c7ok
LNV/bIgMHOMoxiGrwyjAhg==
-----END PRIVATE KEY-----`

func TestOktaTokenSource_Token(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token": "mock",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	defer srv.Close()

	tests := []struct {
		name       string
		oktaJWKPEM string
		oktaJWK    []byte
	}{
		{
			name:       "PEM key",
			oktaJWKPEM: testOktaPEMKey,
		},
		{
			name:    "JWK JSON",
			oktaJWK: []byte(testOktaJWKJSON),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cnf := &oauth2.Config{
				ClientID: "test-client-id",
				Scopes:   []string{"okta.users.read"},
				Endpoint: oauth2.Endpoint{
					TokenURL: srv.URL,
				},
			}
			ts := &oktaTokenSource{
				ctx:        context.Background(),
				conf:       cnf,
				oktaJWKPEM: tc.oktaJWKPEM,
				oktaJWK:    tc.oktaJWK,
				client:     srv.Client(),
			}
			tok, err := ts.Token()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tok.AccessToken != "mock" {
				t.Errorf("unexpected access token: got %q want %q", tok.AccessToken, "mock")
			}
		})
	}
}

// TestFetchOktaOauthClient_JWKJSONRoundTrip exercises the full
// fetchOktaOauthClient path with jwk_json to verify that the JWK
// bytes survive into the token source for refresh. Previously
// jwkData was only stored for the jwk_file case, causing token
// refresh to fail with "unexpected end of JSON input".
func TestFetchOktaOauthClient_JWKJSONRoundTrip(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "mock-access-token",
				"token_type":   "Bearer",
				"expires_in":   3600,
			})
		case "/resource":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := &oAuth2Config{
		ClientID:    "test-client-id",
		Scopes:      []string{"okta.users.read"},
		TokenURL:    srv.URL + "/token",
		OktaJWKJSON: common.JSONBlob(testOktaJWKJSON),
	}

	client, err := cfg.fetchOktaOauthClient(context.Background(), srv.Client(), srv.Client())
	if err != nil {
		t.Fatalf("fetchOktaOauthClient() error: %v", err)
	}

	resp, err := client.Get(srv.URL + "/resource") //nolint:noctx // No need for a context here.
	if err != nil {
		t.Fatalf("GET /resource error: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /resource status = %d; want %d", resp.StatusCode, http.StatusOK)
	}
}
