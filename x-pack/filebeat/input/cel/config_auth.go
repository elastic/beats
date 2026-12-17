// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package cel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
	"golang.org/x/oauth2/endpoints"
	"golang.org/x/oauth2/google"

	"github.com/elastic/beats/v7/libbeat/common"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/internal/jwtauth"
	"github.com/elastic/beats/v7/x-pack/libbeat/common/aws"
	"github.com/elastic/beats/v7/x-pack/libbeat/common/identityfederation"
)

type authConfig struct {
	Basic  *basicAuthConfig       `config:"basic"`
	Token  *tokenAuthConfig       `config:"token"`
	Digest *digestAuthConfig      `config:"digest"`
	File   *fileAuthConfig        `config:"file"`
	OAuth2 *oAuth2Config          `config:"oauth2"`
	JWT    *jwtAuthConfig         `config:"jwt"`
	AWS    *aws.SignerInputConfig `config:"aws"`
}

const (
	defaultFileAuthHeader          = "Authorization"
	defaultFileAuthRefreshInterval = time.Minute
)

func (c authConfig) Validate() error {
	var n int
	if c.Basic.isEnabled() {
		n++
	}
	if c.Token.isEnabled() {
		n++
	}
	if c.Digest.isEnabled() {
		n++
	}
	if c.File.isEnabled() {
		n++
	}
	if c.OAuth2.isEnabled() {
		n++
	}
	if c.JWT.isEnabled() {
		n++
	}
	if c.AWS.IsEnabled() {
		n++
	}
	if n > 1 {
		return errors.New("only one kind of auth can be enabled")
	}
	return nil
}

// secrets returns the secret values in the authentication configuration, so
// that the request tracer can mask them.
//
// Signing keys (okta.jwk_pem, okta.dpop_key_pem, box.private_key and the
// Google credentials and JWT JSON) are left out. They sign locally, so only
// the signed result is sent, in fields that the tracer masks by name, such as
// client_assertion and assertion. The client secret in a Box or Google
// credentials file is masked by name in the same way.
func (c authConfig) secrets() []string {
	var s []string
	if c.Basic != nil {
		s = append(s, c.Basic.Password)
	}
	if c.Token != nil {
		s = append(s, c.Token.Value)
	}
	if c.Digest != nil {
		s = append(s, c.Digest.Password)
	}
	if c.OAuth2 != nil {
		s = append(s, maybeString(c.OAuth2.ClientSecret), c.OAuth2.Password)
	}
	if c.AWS != nil {
		s = append(s, c.AWS.SecretAccessKey, c.AWS.SessionToken)
	}
	if c.JWT != nil {
		s = append(s, c.JWT.ClientSecret)
	}
	return s
}

type basicAuthConfig struct {
	Enabled  *bool  `config:"enabled"`
	User     string `config:"user"`
	Password string `config:"password"`
}

// isEnabled returns true if the `enable` field is set to true in the yaml.
func (b *basicAuthConfig) isEnabled() bool {
	return b != nil && (b.Enabled == nil || *b.Enabled)
}

// Validate checks if oauth2 config is valid.
func (b *basicAuthConfig) Validate() error {
	if !b.isEnabled() {
		return nil
	}

	if b.User == "" || b.Password == "" {
		return errors.New("both user and password must be set")
	}

	return nil
}

type tokenAuthConfig struct {
	Enabled *bool  `config:"enabled"`
	Type    string `config:"type"`
	Value   string `config:"value"`
}

// isEnabled returns true if the `enable` field is set to true in the yaml.
func (b *tokenAuthConfig) isEnabled() bool {
	return b != nil && (b.Enabled == nil || *b.Enabled)
}

// Validate checks if token authentication config is valid.
func (b *tokenAuthConfig) Validate() error {
	if !b.isEnabled() {
		return nil
	}

	if b.Type == "" || b.Value == "" {
		return errors.New("both type and value must be set")
	}

	return nil
}

type digestAuthConfig struct {
	Enabled  *bool  `config:"enabled"`
	User     string `config:"user"`
	Password string `config:"password"`
	NoReuse  *bool  `config:"no_reuse"`
}

// isEnabled returns true if the `enable` field is set to true in the yaml.
func (d *digestAuthConfig) isEnabled() bool {
	return d != nil && (d.Enabled == nil || *d.Enabled)
}

// Validate checks if oauth2 config is valid.
func (d *digestAuthConfig) Validate() error {
	if !d.isEnabled() {
		return nil
	}

	if d.User == "" || d.Password == "" {
		return errors.New("both user and password must be set")
	}

	return nil
}

type fileAuthConfig struct {
	Enabled            *bool          `config:"enabled"`
	Path               string         `config:"path"`
	Header             string         `config:"header"`
	Prefix             string         `config:"prefix"`
	RefreshInterval    *time.Duration `config:"refresh_interval"`
	RelaxedPermissions bool           `config:"relaxed_permissions"`
}

func (f *fileAuthConfig) isEnabled() bool {
	return f != nil && (f.Enabled == nil || *f.Enabled)
}

func (f *fileAuthConfig) Validate() error {
	if !f.isEnabled() {
		return nil
	}
	if f.Path == "" {
		return errors.New("path must be set")
	}
	if f.RefreshInterval != nil && (*f.RefreshInterval <= 0) {
		return errors.New("refresh_interval must be greater than 0")
	}

	// Note: File existence check is performed later during transport initialization
	// (in newFileAuthTransport) to allow configuration validation to complete first.
	// This ensures proper error precedence: configuration errors (like multiple auth
	// methods) are reported before runtime errors (like missing files).

	return nil
}

func (f *fileAuthConfig) headerName() string {
	if f == nil || strings.TrimSpace(f.Header) == "" {
		return defaultFileAuthHeader
	}
	return f.Header
}

func (f *fileAuthConfig) refreshInterval() time.Duration {
	if f == nil || f.RefreshInterval == nil {
		return defaultFileAuthRefreshInterval
	}
	return *f.RefreshInterval
}

// An oAuth2Provider represents a supported oauth provider.
type oAuth2Provider string

const (
	oAuth2ProviderDefault oAuth2Provider = ""       // oAuth2ProviderDefault means no specific provider is set.
	oAuth2ProviderAzure   oAuth2Provider = "azure"  // oAuth2ProviderAzure AzureAD.
	oAuth2ProviderBox     oAuth2Provider = "box"    // oAuth2ProviderBox Box.
	oAuth2ProviderGoogle  oAuth2Provider = "google" // oAuth2ProviderGoogle Google.
	oAuth2ProviderOkta    oAuth2Provider = "okta"   // oAuth2ProviderOkta Okta.
)

func (p *oAuth2Provider) Unpack(in string) error {
	*p = oAuth2Provider(in)
	return nil
}

func (p oAuth2Provider) canonical() oAuth2Provider {
	return oAuth2Provider(strings.ToLower(string(p)))
}

type oAuth2Config struct {
	Enabled *bool `config:"enabled"`

	// common oauth fields
	AuthStyle      string              `config:"auth_style"`
	ClientID       string              `config:"client.id"`
	ClientSecret   *string             `config:"client.secret"`
	EndpointParams map[string][]string `config:"endpoint_params"`
	Password       string              `config:"password"`
	Provider       oAuth2Provider      `config:"provider"`
	Scopes         []string            `config:"scopes"`
	TokenURL       string              `config:"token_url"`
	User           string              `config:"user"`

	// google specific
	GoogleCredentialsFile  string          `config:"google.credentials_file"`
	GoogleCredentialsJSON  common.JSONBlob `config:"google.credentials_json"`
	GoogleJWTFile          string          `config:"google.jwt_file"`
	GoogleJWTJSON          common.JSONBlob `config:"google.jwt_json"`
	GoogleDelegatedAccount string          `config:"google.delegated_account"`

	// microsoft azure specific
	AzureTenantID string `config:"azure.tenant_id"`
	AzureResource string `config:"azure.resource"`
	// AzureUseCloudConnectors replaces client.secret with a workload-identity-issuer token.
	AzureUseCloudConnectors bool `config:"azure.use_cloud_connectors"`

	// okta specific RSA JWK private key
	OktaJWKFile string          `config:"okta.jwk_file"`
	OktaJWKJSON common.JSONBlob `config:"okta.jwk_json"`
	OktaJWKPEM  string          `config:"okta.jwk_pem"`
	DPoPKeyPEM  string          `config:"okta.dpop_key_pem"`

	// box specific
	BoxConfigFile   string          `config:"box.config_file"`
	BoxConfigJSON   common.JSONBlob `config:"box.config_json"`
	BoxEnterpriseID string          `config:"box.enterprise_id"`
	BoxPublicKeyID  string          `config:"box.public_key_id"`
	BoxPrivateKey   string          `config:"box.private_key"`
	BoxPassphrase   string          `config:"box.passphrase"`
	BoxSubjectType  string          `config:"box.subject_type"`
	BoxSubjectID    string          `config:"box.subject_id"`
}

// isEnabled returns true if the `enable` field is set to true in the yaml.
func (o *oAuth2Config) isEnabled() bool {
	return o != nil && (o.Enabled == nil || *o.Enabled)
}

// clientCredentialsGrant creates http client from token_url and client credentials
// held by the receiver.
func (o *oAuth2Config) clientCredentialsGrant(ctx context.Context, _ *http.Client) *http.Client {
	creds := clientcredentials.Config{
		ClientID:       o.ClientID,
		ClientSecret:   maybeString(o.ClientSecret),
		TokenURL:       o.getTokenURL(),
		Scopes:         o.Scopes,
		EndpointParams: o.getEndpointParams(),
		AuthStyle:      o.authStyle(),
	}
	return creds.Client(ctx)
}

// Client wraps the given http.Client and returns a new one that will use the oauth authentication.
func (o *oAuth2Config) client(ctx context.Context, client *http.Client, log *logp.Logger) (*http.Client, error) {
	ctx = context.WithValue(ctx, oauth2.HTTPClient, client)

	switch o.getProvider() {
	case oAuth2ProviderDefault:
		if o.User != "" || o.Password != "" {
			conf := &oauth2.Config{
				ClientID:     o.ClientID,
				ClientSecret: maybeString(o.ClientSecret),
				Endpoint: oauth2.Endpoint{
					TokenURL:  o.TokenURL,
					AuthStyle: o.authStyle(),
				},
			}
			token, err := conf.PasswordCredentialsToken(ctx, o.User, o.Password)
			if err != nil {
				return nil, fmt.Errorf("oauth2 client: error loading credentials using user and password: %w", err)
			}
			return conf.Client(ctx, token), nil
		} else {
			return o.clientCredentialsGrant(ctx, client), nil
		}
	case oAuth2ProviderAzure:
		if o.AzureUseCloudConnectors {
			ts, err := identityfederation.AzureNewWIIOAuth2TokenSourceFromEnv(ctx, o.getTokenURL(), o.ClientID, o.Scopes, o.getEndpointParams(), log)
			if err != nil {
				return nil, fmt.Errorf("oauth2 client: %w", err)
			}
			return oauth2.NewClient(ctx, ts), nil
		}
		return o.clientCredentialsGrant(ctx, client), nil
	case oAuth2ProviderBox:
		return o.fetchBoxOauthClient(ctx)
	case oAuth2ProviderGoogle:
		if len(o.GoogleJWTJSON) != 0 {
			cfg, err := google.JWTConfigFromJSON(o.GoogleJWTJSON, o.Scopes...)
			if err != nil {
				return nil, fmt.Errorf("oauth2 client: error loading jwt credentials: %w", err)
			}
			cfg.Subject = o.GoogleDelegatedAccount
			return cfg.Client(ctx), nil
		}

		var creds *google.Credentials
		var err error
		if len(o.GoogleCredentialsJSON) != 0 {
			creds, err = google.CredentialsFromJSON(ctx, o.GoogleCredentialsJSON, o.Scopes...)
			if err != nil {
				return nil, fmt.Errorf("oauth2 client: error loading credentials: %w", err)
			}
		} else {
			creds, err = findDefaultGoogleCredentials(ctx, o.Scopes...)
			if err != nil {
				return nil, fmt.Errorf("oauth2 client: no valid auth specified: %w", err)
			}
		}
		return oauth2.NewClient(ctx, creds.TokenSource), nil
	case oAuth2ProviderOkta:
		return o.fetchOktaOauthClient(ctx)
	default:
		return nil, errors.New("oauth2 client: unknown provider")
	}
}

// maybeString returns the string pointed to by p or "" if p in nil.
func maybeString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// getTokenURL returns the TokenURL.
func (o *oAuth2Config) getTokenURL() string {
	switch o.getProvider() {
	case oAuth2ProviderAzure:
		if o.TokenURL == "" {
			return endpoints.AzureAD(o.AzureTenantID).TokenURL
		}
	case oAuth2ProviderBox:
		if o.TokenURL == "" {
			return boxTokenURL
		}
	}

	return o.TokenURL
}

// getProvider returns provider in its canonical form.
func (o oAuth2Config) getProvider() oAuth2Provider {
	return o.Provider.canonical()
}

// getEndpointParams returns endpoint params with any provider ones combined.
func (o oAuth2Config) getEndpointParams() url.Values {
	switch o.getProvider() {
	case oAuth2ProviderAzure:
		if o.AzureResource != "" {
			if o.EndpointParams == nil {
				o.EndpointParams = url.Values{}
			}
			o.EndpointParams["resource"] = []string{o.AzureResource}
		}
	}

	return o.EndpointParams
}

// authStyle returns how the client credentials are sent in a token request.
// Unless the configuration says otherwise, the style is detected by trying
// the Authorization header first and then the request body.
func (o *oAuth2Config) authStyle() oauth2.AuthStyle {
	switch o.AuthStyle {
	case authStyleInHeader:
		return oauth2.AuthStyleInHeader
	case authStyleInParams:
		return oauth2.AuthStyleInParams
	default:
		return oauth2.AuthStyleAutoDetect
	}
}

// Validate checks if oauth2 config is valid.
func (o *oAuth2Config) Validate() error {
	if !o.isEnabled() {
		return nil
	}
	if o.AzureUseCloudConnectors && o.getProvider() != oAuth2ProviderAzure {
		return errors.New("azure.use_cloud_connectors requires provider: azure")
	}

	err := o.validateAuthStyle()
	if err != nil {
		return err
	}

	switch o.getProvider() {
	case oAuth2ProviderAzure:
		return o.validateAzureProvider()
	case oAuth2ProviderBox:
		return o.validateBoxProvider()
	case oAuth2ProviderGoogle:
		return o.validateGoogleProvider()
	case oAuth2ProviderOkta:
		return o.validateOktaProvider()
	case oAuth2ProviderDefault:
		if (o.User != "" && o.Password == "") || (o.User == "" && o.Password != "") {
			return errors.New("both user and password credentials must be provided")
		}
		if o.TokenURL == "" || ((o.ClientID == "" || o.ClientSecret == nil) && (o.User == "" || o.Password == "")) {
			return errors.New("both token_url and client credentials must be provided")
		}
	default:
		return fmt.Errorf("unknown provider %q", o.getProvider())
	}

	return nil
}

// validateAuthStyle checks that auth_style is a known style and that the
// provider uses it. The providers that run their own token flow, and the Azure
// identity federation token source, do not make use of it. An unknown provider is reported by Validate.
func (o *oAuth2Config) validateAuthStyle() error {
	switch o.AuthStyle {
	case "":
		return nil
	case authStyleAutoDetect, authStyleInHeader, authStyleInParams:
	default:
		return fmt.Errorf("unsupported auth_style %q: must be one of %s, %s or %s", o.AuthStyle, authStyleAutoDetect, authStyleInHeader, authStyleInParams)
	}
	switch o.getProvider() {
	case oAuth2ProviderBox, oAuth2ProviderGoogle, oAuth2ProviderOkta:
		return fmt.Errorf("auth_style cannot be used with the %q provider", o.getProvider())
	case oAuth2ProviderAzure:
		if o.AzureUseCloudConnectors {
			return errors.New("auth_style cannot be used with azure.use_cloud_connectors")
		}
	}
	return nil
}

// The styles in which client credentials are sent in a token request.
const (
	authStyleAutoDetect = "auto_detect"
	authStyleInHeader   = "in_header"
	authStyleInParams   = "in_params"
)

// findDefaultGoogleCredentials will default to google.FindDefaultCredentials and will only be changed for testing purposes
var findDefaultGoogleCredentials = google.FindDefaultCredentials

func (o *oAuth2Config) validateGoogleProvider() error {
	if o.TokenURL != "" || o.ClientID != "" || o.ClientSecret != nil ||
		o.AzureTenantID != "" || o.AzureResource != "" || len(o.EndpointParams) != 0 {
		return errors.New("none of token_url, client credentials, azure_tenant_id, azure_resource or endpoint_params can be used with the google provider; use google.credentials_file, google.jwt_file, google.credentials_json or ADC instead")
	}

	// credentials_json
	if len(o.GoogleCredentialsJSON) != 0 {
		if o.GoogleDelegatedAccount != "" {
			return errors.New("google.delegated_account can only be provided with a jwt_file")
		}
		return nil
	}

	// credentials_file
	if o.GoogleCredentialsFile != "" {
		if o.GoogleDelegatedAccount != "" {
			return errors.New("google.delegated_account can only be provided with a jwt_file")
		}
		return populateJSONFromFile(o.GoogleCredentialsFile, &o.GoogleCredentialsJSON)
	}

	// jwt_file
	if o.GoogleJWTFile != "" {
		return populateJSONFromFile(o.GoogleJWTFile, &o.GoogleJWTJSON)
	}

	// jwt_json
	if len(o.GoogleJWTJSON) != 0 {
		return nil
	}

	// Application Default Credentials (ADC)
	ctx := context.Background()
	if _, err := findDefaultGoogleCredentials(ctx, o.Scopes...); err == nil {
		return nil
	}

	return fmt.Errorf("no authentication credentials were configured or detected (ADC)")
}

func (o *oAuth2Config) validateOktaProvider() error {
	if o.TokenURL == "" || o.ClientID == "" || len(o.Scopes) == 0 {
		return errors.New("okta validation error: token_url, client_id, scopes must be provided")
	}
	var n int
	if o.OktaJWKJSON != nil {
		n++
	}
	if o.OktaJWKFile != "" {
		n++
	}
	if o.OktaJWKPEM != "" {
		n++
	}
	if n != 1 {
		return errors.New("okta validation error: one of okta.jwk_json, okta.jwk_file or okta.jwk_pem must be provided")
	}
	// jwk_pem
	if o.OktaJWKPEM != "" {
		_, err := jwtauth.ParsePrivateKey([]byte(o.OktaJWKPEM), "")
		if err != nil {
			return fmt.Errorf("okta validation error: %w", err)
		}
		return err
	}
	// jwk_file
	if o.OktaJWKFile != "" {
		return populateJSONFromFile(o.OktaJWKFile, &o.OktaJWKJSON)
	}
	// jwk_json
	if len(o.OktaJWKJSON) != 0 {
		return nil
	}

	return fmt.Errorf("okta validation error: no authentication credentials were configured or detected")
}

func populateJSONFromFile(file string, dst *common.JSONBlob) error {
	if _, err := os.Stat(file); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("the file %q cannot be found", file)
	}

	b, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("the file %q cannot be read", file)
	}

	if !json.Valid(b) {
		return fmt.Errorf("the file %q does not contain valid JSON", file)
	}

	*dst = b

	return nil
}

func (o *oAuth2Config) validateAzureProvider() error {
	if o.TokenURL == "" && o.AzureTenantID == "" {
		return errors.New("at least one of token_url or tenant_id must be provided")
	}
	if o.TokenURL != "" && o.AzureTenantID != "" {
		return errors.New("only one of token_url and tenant_id can be used")
	}
	if o.ClientID == "" || (o.ClientSecret == nil && !o.AzureUseCloudConnectors) {
		return errors.New("client credentials must be provided")
	}
	if o.AzureUseCloudConnectors && o.ClientSecret != nil {
		return errors.New("client.secret can't be used with azure.use_cloud_connectors")
	}
	if o.AzureUseCloudConnectors {
		for _, k := range []string{"client_secret", "client_assertion", "client_assertion_type"} {
			if _, ok := o.EndpointParams[k]; ok {
				return fmt.Errorf("endpoint_params.%s can't be used with azure.use_cloud_connectors", k)
			}
		}
	}
	// tenant_id gives the Entra v2 endpoint, which needs scopes; a token_url can be a v1 endpoint, which takes azure.resource.
	if o.AzureUseCloudConnectors && len(o.Scopes) == 0 && (o.TokenURL == "" || o.AzureResource == "") {
		return errors.New("azure.use_cloud_connectors requires scopes, or token_url with azure.resource")
	}
	if o.AzureUseCloudConnectors && o.TokenURL != "" {
		if err := identityfederation.AzureCheckPublicCloud(o.TokenURL); err != nil {
			return err
		}
	}
	if o.AzureUseCloudConnectors {
		// getEndpointParams gives the resource the token request sends: azure.resource, or else endpoint_params.resource.
		for _, r := range slices.Concat(o.getEndpointParams()["resource"], o.Scopes) {
			if err := identityfederation.AzureCheckPublicCloudResource(r); err != nil {
				return err
			}
		}
	}

	return nil
}
