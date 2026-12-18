// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package httplog

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"

	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

var maskHeaderTests = []struct {
	name      string
	in        http.Header
	sensitive []string
	want      http.Header
}{
	{
		name: "non_canonical_authorization",
		in:   http.Header{"authorization": {"Bearer abc"}},
		want: http.Header{"authorization": {"Bearer REDACTED"}},
	},
	{
		name: "basic_scheme_kept",
		in:   http.Header{"Authorization": {"Basic dXNlcjpwYXNz"}},
		want: http.Header{"Authorization": {"Basic REDACTED"}},
	},
	{
		name: "unknown_scheme_masked",
		in:   http.Header{"Authorization": {"Custom abc"}},
		want: http.Header{"Authorization": {"REDACTED"}},
	},
	{
		name: "no_scheme_masked",
		in:   http.Header{"Authorization": {"rawsecret"}},
		want: http.Header{"Authorization": {"REDACTED"}},
	},
	{
		name: "proxy_authorization",
		in:   http.Header{"Proxy-Authorization": {"Basic abc"}},
		want: http.Header{"Proxy-Authorization": {"Basic REDACTED"}},
	},
	{
		name: "deny_set",
		in: http.Header{
			"Cookie":    {"session=abc"},
			"X-Api-Key": {"k1"},
			"X-Apikeys": {"accessKey=a;secretKey=b"},
		},
		want: http.Header{
			"Cookie":    {"REDACTED"},
			"X-Api-Key": {"REDACTED"},
			"X-Apikeys": {"REDACTED"},
		},
	},
	{
		name: "url_headers",
		in: http.Header{
			"Location":         {"https://s3.example.com/obj?X-Amz-Signature=abc&limit=1"},
			"Content-Location": {"https://user:pw@example.com/x"},
			"Referer":          {"https://example.com/p?token=abc"},
		},
		want: http.Header{
			"Location":         {"https://s3.example.com/obj?X-Amz-Signature=REDACTED&limit=1"},
			"Content-Location": {"https://REDACTED:REDACTED@example.com/x"},
			"Referer":          {"https://example.com/p?token=REDACTED"},
		},
	},
	{
		name: "url_header_without_credentials_unchanged",
		in:   http.Header{"Location": {"/next?page=2"}},
		want: http.Header{"Location": {"/next?page=2"}},
	},
	{
		name: "url_header_that_does_not_parse",
		in:   http.Header{"Location": {"https://example.com/%zz?sig=1"}},
		want: http.Header{"Location": {"REDACTED"}},
	},
	{
		name: "link_header",
		in:   http.Header{"Link": {`<https://api.example.com/items?page=2&sig=qqq>; rel="next", <https://api.example.com/items?page=1>; rel="prev"`}},
		want: http.Header{"Link": {`<https://api.example.com/items?page=2&sig=REDACTED>; rel="next", <https://api.example.com/items?page=1>; rel="prev"`}},
	},
	{
		name: "link_header_without_credentials_unchanged",
		in:   http.Header{"Link": {`<https://api.example.com/items?page=2>; rel="next"`}},
		want: http.Header{"Link": {`<https://api.example.com/items?page=2>; rel="next"`}},
	},
	{
		name: "link_header_unclosed",
		in:   http.Header{"Link": {`<https://api.example.com/items?sig=1; rel="next"`}},
		want: http.Header{"Link": {"REDACTED"}},
	},
	{
		name: "error_code_headers_visible",
		in:   http.Header{"X-Error-Code": {"429"}, "X-Ms-Error-Code": {"ResourceNotFound"}},
		want: http.Header{"X-Error-Code": {"429"}, "X-Ms-Error-Code": {"ResourceNotFound"}},
	},
	{
		name:      "caller_list_overrides_error_code_safe_list",
		in:        http.Header{"X-Error-Code": {"429"}},
		sensitive: []string{"X-Error-Code"},
		want:      http.Header{"X-Error-Code": {"REDACTED"}},
	},
	{
		name: "every_value_of_a_header",
		in:   http.Header{"Set-Cookie": {"a=1", "b=2"}},
		want: http.Header{"Set-Cookie": {"REDACTED", "REDACTED"}},
	},
	{
		name:      "caller_list_ignores_case",
		in:        http.Header{"x-custom": {"v"}},
		sensitive: []string{"X-Custom"},
		want:      http.Header{"x-custom": {"REDACTED"}},
	},
	{
		name: "classifier",
		in:   http.Header{"X-Amz-Security-Token": {"t"}},
		want: http.Header{"X-Amz-Security-Token": {"REDACTED"}},
	},
	{
		name: "non_sensitive_untouched",
		in: http.Header{
			"Accept":       {"*/*"},
			"Content-Type": {"application/json"},
			"User-Agent":   {"test"},
		},
		want: http.Header{
			"Accept":       {"*/*"},
			"Content-Type": {"application/json"},
			"User-Agent":   {"test"},
		},
	},
}

func TestMaskerHeader(t *testing.T) {
	for _, test := range maskHeaderTests {
		t.Run(test.name, func(t *testing.T) {
			before := test.in.Clone()
			got := newMasker(test.sensitive).header(test.in)
			if !cmp.Equal(test.want, got) {
				t.Errorf("unexpected header:\n--- want:\n+++ got:\n%s", cmp.Diff(test.want, got))
			}
			if !cmp.Equal(before, test.in) {
				t.Errorf("input was modified:\n%s", cmp.Diff(before, test.in))
			}
		})
	}
}

var maskURLTests = []struct {
	name         string
	in           string
	wantOriginal string
	wantQuery    string
}{
	{
		name:         "listed_parameter_masked_cursor_kept",
		in:           "https://example.com/p?nextPageToken=abc&key=SECRET&limit=5",
		wantOriginal: "https://example.com/p?key=REDACTED&limit=5&nextPageToken=abc",
		wantQuery:    "key=REDACTED&limit=5&nextPageToken=abc",
	},
	{
		name:         "oauth_and_token_names",
		in:           "https://example.com/?token=a&refresh_token=b&id_token=c&secret=d&assertion=e&limit=1",
		wantOriginal: "https://example.com/?assertion=REDACTED&id_token=REDACTED&limit=1&refresh_token=REDACTED&secret=REDACTED&token=REDACTED",
		wantQuery:    "assertion=REDACTED&id_token=REDACTED&limit=1&refresh_token=REDACTED&secret=REDACTED&token=REDACTED",
	},
	{
		name:         "camel_and_hyphen_names",
		in:           "https://example.com/?api-key=1&subscription-key=2&sessionToken=3&accessToken=4&nextPageToken=5",
		wantOriginal: "https://example.com/?accessToken=REDACTED&api-key=REDACTED&nextPageToken=5&sessionToken=REDACTED&subscription-key=REDACTED",
		wantQuery:    "accessToken=REDACTED&api-key=REDACTED&nextPageToken=5&sessionToken=REDACTED&subscription-key=REDACTED",
	},
	{
		name:         "more_credential_names",
		in:           "https://example.com/?X-Goog-Signature=a&code_verifier=b&client_key=c&private_key=d&secret_key=e&passwd=f&limit=1",
		wantOriginal: "https://example.com/?X-Goog-Signature=REDACTED&client_key=REDACTED&code_verifier=REDACTED&limit=1&passwd=REDACTED&private_key=REDACTED&secret_key=REDACTED",
		wantQuery:    "X-Goog-Signature=REDACTED&client_key=REDACTED&code_verifier=REDACTED&limit=1&passwd=REDACTED&private_key=REDACTED&secret_key=REDACTED",
	},
	{
		name:         "name_ignores_case",
		in:           "https://example.com/?Access_Token=abc",
		wantOriginal: "https://example.com/?Access_Token=REDACTED",
		wantQuery:    "Access_Token=REDACTED",
	},
	{
		name:         "unmasked_query_is_unchanged",
		in:           "https://example.com/?z=1&a=2",
		wantOriginal: "https://example.com/?z=1&a=2",
		wantQuery:    "z=1&a=2",
	},
	{
		name:         "no_query",
		in:           "https://example.com/p",
		wantOriginal: "https://example.com/p",
		wantQuery:    "",
	},
	{ //nolint:gosec // fake credentials in a test
		name:         "user_and_password",
		in:           "https://user:pass@example.com/x",
		wantOriginal: "https://REDACTED:REDACTED@example.com/x",
		wantQuery:    "",
	},
	{
		name:         "user_only",
		in:           "https://apikey123@example.com/x",
		wantOriginal: "https://REDACTED@example.com/x",
		wantQuery:    "",
	},
	{
		name:      "unparseable_query",
		in:        "https://example.com/?a=%zz",
		wantQuery: unparsedQuery,
	},
}

func TestMaskerURL(t *testing.T) {
	for _, test := range maskURLTests {
		t.Run(test.name, func(t *testing.T) {
			u, err := url.Parse(test.in)
			if err != nil {
				t.Fatalf("failed to parse test URL: %v", err)
			}
			original, query := newMasker(nil).url(u)
			if test.wantOriginal != "" && original != test.wantOriginal {
				t.Errorf("unexpected original URL: got:%q want:%q", original, test.wantOriginal)
			}
			if query != test.wantQuery {
				t.Errorf("unexpected query: got:%q want:%q", query, test.wantQuery)
			}
			if u.String() != test.in {
				t.Errorf("input URL was modified: got:%q want:%q", u.String(), test.in)
			}
		})
	}
}

const (
	formType = "application/x-www-form-urlencoded"
	jsonType = "application/json"
)

var maskBodyTests = []struct {
	name        string
	contentType string
	body        string
	want        string
}{
	// Forms.
	{
		name:        "form_client_credentials",
		contentType: formType,
		body:        "client_id=id&client_secret=S3CRET&grant_type=client_credentials",
		want:        "client_id=id&client_secret=REDACTED&grant_type=client_credentials",
	},
	{
		name:        "form_password_grant",
		contentType: formType,
		body:        "grant_type=password&password=hunter2&username=u",
		want:        "grant_type=password&password=REDACTED&username=u",
	},
	{
		name:        "form_client_assertion_type_visible",
		contentType: formType,
		body:        "client_assertion=JWT&client_assertion_type=urn%3Aietf%3Aparams%3Aoauth%3Aclient-assertion-type%3Ajwt-bearer",
		want:        "client_assertion=REDACTED&client_assertion_type=urn%3Aietf%3Aparams%3Aoauth%3Aclient-assertion-type%3Ajwt-bearer",
	},
	{
		name:        "json_declared_as_form",
		contentType: formType,
		body:        `{"access_token":"A","ok":"b"}`,
		want:        `{"access_token":"REDACTED","ok":"b"}`,
	},
	{
		name:        "form_missing_content_type",
		contentType: "",
		body:        "client_secret=S&a=b",
		want:        "a=b&client_secret=REDACTED",
	},
	// JSON.
	{
		name:        "json_token_response",
		contentType: jsonType,
		body:        `{"access_token":"A","token_type":"Bearer","expires_in":3600}`,
		want:        `{"access_token":"REDACTED","expires_in":3600,"token_type":"Bearer"}`,
	},
	{
		name:        "json_camel_and_hyphen_names",
		contentType: jsonType,
		body:        `{"accessToken":"a","refreshToken":"b","clientSecret":"c","sessionToken":"d","id-token":"e","token_type":"Bearer","nextPageToken":"p"}`,
		want:        `{"accessToken":"REDACTED","clientSecret":"REDACTED","id-token":"REDACTED","nextPageToken":"p","refreshToken":"REDACTED","sessionToken":"REDACTED","token_type":"Bearer"}`,
	},
	{
		// No shorter listed name is inside this one, so only a normalised
		// search of the body finds it.
		name:        "json_hyphenated_api_key",
		contentType: jsonType,
		body:        `{"api-key":"a","limit":1}`,
		want:        `{"api-key":"REDACTED","limit":1}`,
	},
	{
		name:        "json_more_credential_names",
		contentType: jsonType,
		body:        `{"code_verifier":"b","clientKey":"c","private-key":"d","secretKey":"e","passwd":"f","limit":1}`,
		want:        `{"clientKey":"REDACTED","code_verifier":"REDACTED","limit":1,"passwd":"REDACTED","private-key":"REDACTED","secretKey":"REDACTED"}`,
	},
	{
		// The oauth2 package reads a text/plain token response as a form.
		name:        "form_in_text_plain",
		contentType: "text/plain",
		body:        "access_token=abc123&token_type=bearer",
		want:        "access_token=REDACTED&token_type=bearer",
	},
	{
		name:        "form_in_text_plain_with_charset",
		contentType: "text/plain; charset=utf-8",
		body:        "access_token=abc123&token_type=bearer",
		want:        "access_token=REDACTED&token_type=bearer",
	},
	{
		name:        "text_plain_that_is_not_a_form_unchanged",
		contentType: "text/plain",
		body:        "access_token=abc123;note=a;b",
		want:        "access_token=abc123;note=a;b",
	},
	{
		name:        "text_plain_with_equals_and_no_credential_name_unchanged",
		contentType: "text/plain",
		body:        "status=ok&count=3",
		want:        "status=ok&count=3",
	},
	{
		name:        "form_token_names",
		contentType: formType,
		body:        "api_token=a&auth_token=b&session_token=c&signature=d&grant_type=g",
		want:        "api_token=REDACTED&auth_token=REDACTED&grant_type=g&session_token=REDACTED&signature=d",
	},
	{
		name:        "json_charset_parameter",
		contentType: "application/json; charset=utf-8",
		body:        `{"access_token":"A"}`,
		want:        `{"access_token":"REDACTED"}`,
	},
	{
		name:        "json_vendor_type",
		contentType: "application/vnd.api+json",
		body:        `{"access_token":"A"}`,
		want:        `{"access_token":"REDACTED"}`,
	},
	{
		name:        "json_jamf_token_response",
		contentType: jsonType,
		body:        `{"token":"T","expires":"2026-01-01T00:00:00Z"}`,
		want:        `{"expires":"2026-01-01T00:00:00Z","token":"REDACTED"}`,
	},
	{
		name:        "json_nested_at_any_depth",
		contentType: jsonType,
		body:        `{"data":{"access_token":"A","ok":"b"},"items":[{"access_token":"C"}]}`,
		want:        `{"data":{"access_token":"REDACTED","ok":"b"},"items":[{"access_token":"REDACTED"}]}`,
	},
	{
		name:        "json_array_root",
		contentType: jsonType,
		body:        `[{"access_token":"A"},{"ok":1}]`,
		want:        `[{"access_token":"REDACTED"},{"ok":1}]`,
	},
	{
		name:        "json_below_a_listed_name",
		contentType: jsonType,
		body:        `{"password":{"value":"a","hint":"b"}}`,
		want:        `{"password":{"hint":"REDACTED","value":"REDACTED"}}`,
	},
	{
		name:        "json_numbers_and_html_kept",
		contentType: jsonType,
		body:        `{"password":"p","big":12345678901234567890,"u":"a<b&c"}`,
		want:        `{"big":12345678901234567890,"password":"REDACTED","u":"a<b&c"}`,
	},
	{
		name:        "json_number_under_listed_name",
		contentType: jsonType,
		body:        `{"password":123456789}`,
		want:        `{"password":"REDACTED"}`,
	},
	{
		name:        "ndjson",
		contentType: "application/x-ndjson",
		body:        "{\"token\":\"a\"}\n{\"n\":1}\n",
		want:        "{\"token\":\"REDACTED\"}\n{\"n\":1}",
	},
	{
		name:        "concatenated_json_with_json_type",
		contentType: jsonType,
		body:        `{"token":"a"}{"n":1}`,
		want:        "{\"token\":\"REDACTED\"}\n{\"n\":1}",
	},
	{
		name:        "json_in_text_plain",
		contentType: "text/plain",
		body:        `{"password":"p"}`,
		want:        `{"password":"REDACTED"}`,
	},
	{
		name:        "json_missing_content_type",
		contentType: "",
		body:        `{"password":"p"}`,
		want:        `{"password":"REDACTED"}`,
	},
	// Bodies that stay as they are.
	{
		name:        "json_error_body_with_word_token_unchanged",
		contentType: jsonType,
		body:        `{"error":"invalid_client","error_description":"Bad token provided","code":401}`,
		want:        `{"error":"invalid_client","error_description":"Bad token provided","code":401}`,
	},
	{
		name:        "json_token_type_unchanged",
		contentType: jsonType,
		body:        `{"token_type":"Bearer"}`,
		want:        `{"token_type":"Bearer"}`,
	},
	{
		name:        "json_code_field_unchanged",
		contentType: jsonType,
		body:        `{"error":{"code":"forbidden","message":"no"},"secretary":"x"}`,
		want:        `{"error":{"code":"forbidden","message":"no"},"secretary":"x"}`,
	},
	{
		name:        "html_with_listed_word_unchanged",
		contentType: "text/html",
		body:        "<p>Enter your password</p>",
		want:        "<p>Enter your password</p>",
	},
	{
		name:        "text_with_listed_word_unchanged",
		contentType: "text/plain",
		body:        "The access token is invalid",
		want:        "The access token is invalid",
	},
	{
		name:        "unparseable_json_without_listed_name_unchanged",
		contentType: jsonType,
		body:        `{"a":`,
		want:        `{"a":`,
	},
	{
		name:        "empty_body",
		contentType: jsonType,
		body:        "",
		want:        "",
	},
	// Bodies that are replaced.
	{
		name:        "unparseable_json_with_listed_name",
		contentType: jsonType,
		body:        `{"access_token":"A"`,
		want:        unparsedBody,
	},
	{
		name:        "unparseable_form_with_listed_name",
		contentType: formType,
		body:        "client_secret=S&a=%zz",
		want:        unparsedBody,
	},
}

func TestMaskBody(t *testing.T) {
	for _, test := range maskBodyTests {
		t.Run(test.name, func(t *testing.T) {
			got := string(newMasker(nil).body(test.contentType, []byte(test.body)))
			if got != test.want {
				t.Errorf("body(%q, %q) = %q; want %q", test.contentType, test.body, got, test.want)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func newTestTracer(t *testing.T, maxBodyLen int, next http.RoundTripper) (*LoggingRoundTripper, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	core := zapcore.NewCore(
		zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
		zapcore.AddSync(&buf),
		zap.DebugLevel,
	)
	log := logptest.NewTestingLogger(t, "test")
	return NewLoggingRoundTripper(next, zap.New(core), maxBodyLen, []string{"Authorization"}, log), &buf
}

func response(status int, contentType, body string, header http.Header) *http.Response {
	h := header.Clone()
	if h == nil {
		h = http.Header{}
	}
	h.Set("Content-Type", contentType)
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestLoggingRoundTripperMasksCredentials(t *testing.T) {
	const (
		secret = "FAKE-SECRET-7Q2" //nolint:gosec // fake credential in a test
		token  = "FAKE-TOKEN-9K1"  //nolint:gosec // fake credential in a test
	)
	tests := []struct {
		name        string
		req         func() *http.Request
		status      int
		contentType string
		body        string
		header      http.Header
		wantAbsent  []string
		wantPresent []string
	}{
		{
			name: "token_request_and_error_response",
			req: func() *http.Request {
				body := "client_id=id&client_secret=" + secret + "&grant_type=client_credentials"
				req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.com/token", strings.NewReader(body))
				req.Header.Set("Content-Type", formType)
				req.Header.Set("Authorization", "Basic "+secret)
				return req
			},
			status:      http.StatusUnauthorized,
			contentType: jsonType,
			body:        `{"error":"invalid_client"}`,
			header:      http.Header{"Set-Cookie": {"s=" + token}},
			wantAbsent:  []string{secret, token},
			wantPresent: []string{"client_secret=REDACTED", "invalid_client", `"http.response.status_code":401`, "Basic REDACTED"},
		},
		{
			name: "token_response",
			req: func() *http.Request {
				req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.com/token", strings.NewReader("grant_type=client_credentials"))
				req.Header.Set("Content-Type", formType)
				return req
			},
			status:      http.StatusOK,
			contentType: jsonType,
			body:        `{"access_token":"` + token + `","token_type":"Bearer","expires_in":3600}`,
			wantAbsent:  []string{token},
			wantPresent: []string{"token_type", "Bearer", "expires_in", `"http.response.status_code":200`},
		},
		{
			name: "query_parameter_and_user_info",
			req: func() *http.Request {
				req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://user:"+secret+"@example.com/api?key="+token+"&nextPageToken=cursor", nil)
				return req
			},
			status:      http.StatusOK,
			contentType: jsonType,
			body:        `{}`,
			wantAbsent:  []string{secret, token},
			wantPresent: []string{"nextPageToken=cursor", "key=REDACTED"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			next := roundTripFunc(func(*http.Request) (*http.Response, error) {
				return response(test.status, test.contentType, test.body, test.header), nil
			})
			rt, buf := newTestTracer(t, 1<<20, next)
			resp, err := rt.RoundTrip(test.req())
			if err != nil {
				t.Fatalf("unexpected error from RoundTrip: %v", err)
			}
			defer resp.Body.Close()
			_, err = io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("failed to read response body: %v", err)
			}
			out := buf.String()
			for _, s := range test.wantAbsent {
				if strings.Contains(out, s) {
					t.Errorf("trace must not contain %q:\n%s", s, out)
				}
			}
			for _, s := range test.wantPresent {
				if !strings.Contains(out, s) {
					t.Errorf("trace must contain %q:\n%s", s, out)
				}
			}
		})
	}
}

func TestLoggingRoundTripperDoesNotChangeTraffic(t *testing.T) {
	const reqBody = "client_secret=S3CRET&grant_type=client_credentials"
	const respBody = `{"access_token":"TOKEN"}`
	var gotReq string
	next := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(req.Body)
		gotReq = string(b)
		return response(http.StatusOK, jsonType, respBody, nil), nil
	})
	rt, _ := newTestTracer(t, 1<<20, next)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.com/token", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", formType)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("unexpected error from RoundTrip: %v", err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if gotReq != reqBody {
		t.Errorf("request body sent = %q; want %q", gotReq, reqBody)
	}
	if string(got) != respBody {
		t.Errorf("response body received = %q; want %q", got, respBody)
	}
}

func TestLogRequestMasksBeforeTruncating(t *testing.T) {
	const secret = "FAKE-SECRET-7Q2" //nolint:gosec // fake credential in a test
	body := `{"pad":"` + strings.Repeat("x", 64) + `","client_secret":"` + secret + `"}`

	var buf bytes.Buffer
	core := zapcore.NewCore(
		zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
		zapcore.AddSync(&buf),
		zap.DebugLevel,
	)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.com/x", strings.NewReader(body))
	req.Header.Set("Content-Type", jsonType)
	LogRequest(zap.New(core), req, nil, 100)

	out := buf.String()
	if strings.Contains(out, secret) {
		t.Errorf("trace must not contain the secret:\n%s", out)
	}
	if !strings.Contains(out, `"http.request.body.truncated":true`) {
		t.Errorf("trace must report the body as truncated:\n%s", out)
	}
	if !strings.Contains(out, `"http.request.body.bytes":`+strconv.Itoa(len(body))) {
		t.Errorf("trace must report the original body length %d:\n%s", len(body), out)
	}
}

// TestAutoDetectRetryDoesNotTraceCredentials reproduces the case where the
// client credentials are sent in a Basic header, rejected, and then sent in
// the form body. Neither the secret nor the access token may be traced.
func TestAutoDetectRetryDoesNotTraceCredentials(t *testing.T) {
	const (
		clientID = "tracer-probe-id"
		secret   = "FAKE-SECRET-tracer-probe-7Q2" //nolint:gosec // fake credential in a test
		token    = "FAKE-ACCESS-TOKEN-probe-9K1"
	)

	var calls []string
	server := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/token" {
			calls = append(calls, "api: Authorization="+req.Header.Get("Authorization"))
			return response(http.StatusOK, jsonType, `{"ok":true}`, nil), nil
		}
		b, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(b))
		_ = req.ParseForm()
		if _, _, basic := req.BasicAuth(); basic {
			calls = append(calls, "token: Basic header -> 401")
			return response(http.StatusUnauthorized, jsonType, `{"error":"invalid_client"}`, nil), nil
		}
		if req.PostForm.Get("client_id") == clientID && req.PostForm.Get("client_secret") == secret {
			calls = append(calls, "token: form body credentials -> 200")
			return response(http.StatusOK, jsonType, `{"access_token":"`+token+`","token_type":"Bearer","expires_in":3600}`, nil), nil
		}
		calls = append(calls, "token: no credentials -> 401")
		return response(http.StatusUnauthorized, jsonType, `{"error":"invalid_client"}`, nil), nil
	})

	rt, buf := newTestTracer(t, 1<<20, server)
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, &http.Client{Transport: rt})
	creds := clientcredentials.Config{ //nolint:gosec // fake credentials in a test
		ClientID:       clientID,
		ClientSecret:   secret,
		TokenURL:       "https://example.test/token",
		EndpointParams: map[string][]string{"grant_type": {"client_credentials"}},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/api", nil)
	if err != nil {
		t.Fatalf("failed to make request: %v", err)
	}
	resp, err := creds.Client(ctx).Do(req)
	if err != nil {
		t.Fatalf("unexpected error from request: %v", err)
	}
	resp.Body.Close()

	want := []string{
		"token: Basic header -> 401",
		"token: form body credentials -> 200",
		"api: Authorization=Bearer " + token,
	}
	if !cmp.Equal(want, calls) {
		t.Fatalf("unexpected server calls (the retry did not happen as expected):\n--- want:\n+++ got:\n%s", cmp.Diff(want, calls))
	}

	out := buf.String()
	for _, s := range []string{secret, token} {
		if strings.Contains(out, s) {
			t.Errorf("trace must not contain %q:\n%s", s, out)
		}
	}
	for _, s := range []string{"client_secret=REDACTED", "invalid_client", `"http.response.status_code":401`, "Bearer REDACTED"} {
		if !strings.Contains(out, s) {
			t.Errorf("trace must contain %q:\n%s", s, out)
		}
	}
}

func TestLogRequestTruncationIsAboutTheMaskedBody(t *testing.T) {
	// Masking shrinks this body from well over the limit to under it.
	body := `{"client_secret":"` + strings.Repeat("s", 200) + `"}`

	var buf bytes.Buffer
	core := zapcore.NewCore(
		zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
		zapcore.AddSync(&buf),
		zap.DebugLevel,
	)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.com/x", strings.NewReader(body))
	req.Header.Set("Content-Type", jsonType)
	LogRequest(zap.New(core), req, nil, 100)

	out := buf.String()
	if !strings.Contains(out, `"http.request.body.truncated":false`) {
		t.Errorf("trace must report the masked body as not truncated:\n%s", out)
	}
	if !strings.Contains(out, `"http.request.body.bytes":`+strconv.Itoa(len(body))) {
		t.Errorf("trace must report the original body length %d:\n%s", len(body), out)
	}
	if !strings.Contains(out, `{\"client_secret\":\"REDACTED\"}`) {
		t.Errorf("trace must contain the masked body:\n%s", out)
	}
}

func TestNormalised(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"access_token", "accesstoken"},
		{"accessToken", "accesstoken"},
		{"ACCESS-TOKEN", "accesstoken"},
		{"token_type", "tokentype"},
		{"nextPageToken", "nextpagetoken"},
		{"", ""},
	}
	for _, test := range tests {
		if got := normalised(test.in); got != test.want {
			t.Errorf("normalised(%q) = %q; want %q", test.in, got, test.want)
		}
	}
}

// A secret that, as written, differs from its URL query escaping.
const (
	plainSecret   = "FAKE-CRED-value-1234" //nolint:gosec // fake credential in a test
	escapedSecret = "FAKE cred+value"      //nolint:gosec // fake credential in a test
	queryEscaped  = "FAKE+cred%2Bvalue"    //nolint:gosec // fake credential in a test
	shortSecret   = "short"
)

var maskBodySecretsTests = []struct {
	name        string
	secrets     []string
	contentType string
	body        string
	want        string
}{
	{
		name:        "json_unlisted_field",
		secrets:     []string{plainSecret},
		contentType: jsonType,
		body:        `{"note":"see ` + plainSecret + ` here"}`,
		want:        `{"note":"REDACTED"}`,
	},
	{
		name:        "json_listed_field",
		secrets:     []string{plainSecret},
		contentType: jsonType,
		body:        `{"password":"` + plainSecret + `"}`,
		want:        `{"password":"REDACTED"}`,
	},
	{
		name:        "form_unlisted_field",
		secrets:     []string{plainSecret},
		contentType: formType,
		body:        "note=" + plainSecret + "&a=b",
		want:        "a=b&note=REDACTED",
	},
	{
		name:        "plain_text",
		secrets:     []string{plainSecret},
		contentType: "text/plain",
		body:        "error for " + plainSecret,
		want:        "error REDACTED",
	},
	{
		name:        "plain_text_url_escaped",
		secrets:     []string{escapedSecret},
		contentType: "text/plain",
		body:        "x=" + queryEscaped,
		want:        "REDACTED",
	},
	{
		name:        "unparseable_json_secret_only",
		secrets:     []string{plainSecret},
		contentType: jsonType,
		body:        `{"note":"` + plainSecret + `"`,
		want:        `{"REDACTED"`,
	},
	{
		name:        "unparseable_json_listed_name_and_secret",
		secrets:     []string{plainSecret},
		contentType: jsonType,
		body:        `{"access_token":"` + plainSecret + `"`,
		want:        unparsedBody,
	},
	{
		name:        "json_bare_string_body",
		secrets:     []string{plainSecret},
		contentType: jsonType,
		body:        `"` + plainSecret + `"`,
		want:        `"REDACTED"`,
	},
	{
		name:        "json_secret_as_key",
		secrets:     []string{plainSecret},
		contentType: jsonType,
		body:        `{"` + plainSecret + `":"x"}`,
		want:        `{"REDACTED"}`,
	},
	{
		name:        "form_secret_as_key",
		secrets:     []string{plainSecret},
		contentType: formType,
		body:        plainSecret + "=x",
		want:        "REDACTED",
	},
	{
		name:        "json_escaped_secret",
		secrets:     []string{`p&ss<word>"x\y`},
		contentType: jsonType,
		body:        `{"note":"p\u0026ss\u003cword\u003e\"x\\y"}`,
		want:        `{"note":"REDACTED"}`,
	},
	{
		// Four characters are eight bytes, which is not enough characters.
		name:        "multibyte_secret_counts_characters",
		secrets:     []string{"éééé"},
		contentType: "text/plain",
		body:        "éééé",
		want:        "éééé",
	},
	{
		// Text that looks like a form is a form only if it names a
		// credential field, so a secret in it is masked as text.
		name:        "plain_text_form_with_secret",
		secrets:     []string{plainSecret},
		contentType: "text/plain",
		body:        "note=" + plainSecret + "&a=b",
		want:        "REDACTED=b",
	},
	{
		name:        "plain_text_form_with_listed_field_and_secret",
		secrets:     []string{plainSecret},
		contentType: "text/plain",
		body:        "access_token=abc123&note=" + plainSecret,
		want:        "access_token=REDACTED&REDACTED",
	},
	{
		// Prose that contains an equals sign is not written again as a form.
		name:        "plain_text_prose_with_equals_and_secret",
		secrets:     []string{plainSecret},
		contentType: "text/plain",
		body:        "Login failed for user=bob, wrong value " + plainSecret + " given today.",
		want:        "Login failed for user=bob, wrong REDACTED today.",
	},
	{
		// Plain text that is not a form is searched as text.
		name:        "plain_text_that_is_not_a_form_with_secret",
		secrets:     []string{plainSecret},
		contentType: "text/plain",
		body:        "note=" + plainSecret + ";x=1",
		want:        "REDACTED=1",
	},
	{
		name:        "short_secret_ignored",
		secrets:     []string{shortSecret},
		contentType: "text/plain",
		body:        "a " + shortSecret + " body",
		want:        "a " + shortSecret + " body",
	},
	{
		name:        "secret_that_is_a_prefix_of_another",
		secrets:     []string{plainSecret, plainSecret + "-extended"},
		contentType: "text/plain",
		body:        plainSecret + "-extended and " + plainSecret,
		want:        "REDACTED",
	},
}

func TestMaskerBodySecrets(t *testing.T) {
	for _, test := range maskBodySecretsTests {
		t.Run(test.name, func(t *testing.T) {
			got := string(secretMasker(test.secrets...).body(test.contentType, []byte(test.body)))
			if got != test.want {
				t.Errorf("body(%q, %q) = %q; want %q", test.contentType, test.body, got, test.want)
			}
		})
	}
}

func TestMaskerSecretsInHeadersAndURLs(t *testing.T) {
	m := secretMasker(plainSecret)

	h := m.header(http.Header{
		"X-Custom": {"prefix-" + plainSecret + "-suffix"},
		"Accept":   {"*/*"},
	})
	want := http.Header{"X-Custom": {"REDACTED"}, "Accept": {"*/*"}}
	if !cmp.Equal(want, h) {
		t.Errorf("unexpected header:\n--- want:\n+++ got:\n%s", cmp.Diff(want, h))
	}

	// A secret in a URL-valued header is masked as well, whether it is in
	// the query or elsewhere in the URL.
	loc := m.header(http.Header{"Location": {"https://example.com/" + plainSecret + "/next?note=" + plainSecret + "&limit=5"}})
	wantLoc := http.Header{"Location": {"https://example.REDACTED?limit=5&note=REDACTED"}}
	if !cmp.Equal(wantLoc, loc) {
		t.Errorf("unexpected Location header:\n--- want:\n+++ got:\n%s", cmp.Diff(wantLoc, loc))
	}

	u, err := url.Parse("https://example.com/" + plainSecret + "/path?note=" + plainSecret + "&limit=5")
	if err != nil {
		t.Fatalf("failed to parse test URL: %v", err)
	}
	original, query := m.url(u)
	if wantOriginal := "https://example.REDACTED?limit=5&note=REDACTED"; original != wantOriginal {
		t.Errorf("unexpected original URL: got:%q want:%q", original, wantOriginal)
	}
	if wantQuery := "limit=5&note=REDACTED"; query != wantQuery {
		t.Errorf("unexpected query: got:%q want:%q", query, wantQuery)
	}

	// A secret with a slash and a space is escaped in a path as the URL
	// writes it, which differs from the escaping of a path segment.
	slashed := secretMasker("FAKE/cred value1")
	u, err = url.Parse("https://example.com/api/FAKE/cred%20value1/x")
	if err != nil {
		t.Fatalf("failed to parse test URL: %v", err)
	}
	original, _ = slashed.url(u)
	if wantOriginal := "https://example.com/REDACTED"; original != wantOriginal {
		t.Errorf("unexpected original URL for a path with a slash: got:%q want:%q", original, wantOriginal)
	}

	// A secret with a space is escaped differently in a path and in a query.
	spaced := secretMasker(escapedSecret)
	u, err = url.Parse("https://example.com/" + url.PathEscape(escapedSecret) + "/path")
	if err != nil {
		t.Fatalf("failed to parse test URL: %v", err)
	}
	original, _ = spaced.url(u)
	if wantOriginal := "https://example.REDACTED"; original != wantOriginal {
		t.Errorf("unexpected original URL for a path-escaped secret: got:%q want:%q", original, wantOriginal)
	}
}

func TestLoggingRoundTripperSetSecrets(t *testing.T) {
	next := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusBadRequest, jsonType, `{"error":"bad value `+plainSecret+`"}`, nil), nil
	})
	rt, buf := newTestTracer(t, 1<<20, next)
	rt.SetSecrets(plainSecret, shortSecret)

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://example.com/api/"+plainSecret+"?note="+plainSecret, nil)
	req.Header.Set("User-Agent", "agent "+plainSecret)
	req.Header.Set("X-Custom", plainSecret)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("unexpected error from RoundTrip: %v", err)
	}
	defer resp.Body.Close()

	out := buf.String()
	if strings.Contains(out, plainSecret) {
		t.Errorf("trace must not contain the secret:\n%s", out)
	}
	for _, s := range []string{"bad REDACTED", "note=REDACTED", `"user_agent.original":"REDACTED"`, `"url.path":"/REDACTED"`} {
		if !strings.Contains(out, s) {
			t.Errorf("trace must contain %q:\n%s", s, out)
		}
	}
}

var secretSetMaskTests = []struct {
	name   string
	secret string
	text   string
	want   string
}{
	{name: "whole_text", secret: "hunter2hunter", text: "hunter2hunter", want: "REDACTED"},
	{name: "no_match", secret: "hunter2hunter", text: "nothing to see", want: "nothing to see"},
	{name: "neighbours_taken", secret: "hunter2hunter", text: "a b c hunter2hunter d e f", want: "a b REDACTED e f"},
	{name: "start_of_text", secret: "hunter2hunter", text: "hunter2hunter then more", want: "REDACTED more"},
	{name: "end_of_text", secret: "hunter2hunter", text: "more then hunter2hunter", want: "more REDACTED"},
	{name: "bearer_prefix", secret: "hunter2hunter", text: "Bearer hunter2hunter", want: "REDACTED"},
	{
		// The rest of a word that contains the secret goes with it, so the
		// text does not show that the secret is a prefix of a longer word.
		name:   "containing_word",
		secret: "password",
		text:   "this passwordless login is fine",
		want:   "REDACTED is fine",
	},
	{name: "two_matches_merge", secret: "hunter2hunter", text: "x hunter2hunter y hunter2hunter z", want: "REDACTED"},
	{name: "two_matches_apart", secret: "hunter2hunter", text: "a b hunter2hunter c d e f g hunter2hunter h i", want: "a REDACTED d e f REDACTED i"},
	{name: "multibyte_words", secret: "hunter2hunter", text: "é ü hunter2hunter ö ñ", want: "é REDACTED ñ"},
	{name: "punctuation_kept", secret: "hunter2hunter", text: "a, (hunter2hunter); b", want: "REDACTED"},
	{name: "url", secret: "hunter2hunter", text: "https://example.com/hunter2hunter/path?limit=5", want: "https://example.REDACTED?limit=5"},
}

func TestSecretSetMask(t *testing.T) {
	for _, test := range secretSetMaskTests {
		t.Run(test.name, func(t *testing.T) {
			got := newSecretSet([]string{test.secret}).mask(test.text)
			if got != test.want {
				t.Errorf("mask(%q) = %q; want %q", test.text, got, test.want)
			}
		})
	}
}

func TestMaskerSecretsInQueryNamesAndLinks(t *testing.T) {
	m := secretMasker(plainSecret)

	// A secret that is a query parameter name is masked in the query as well
	// as in the URL.
	u, err := url.Parse("https://example.com/api?" + plainSecret + "=1&limit=5")
	if err != nil {
		t.Fatalf("failed to parse test URL: %v", err)
	}
	original, query := m.url(u)
	if strings.Contains(original, plainSecret) || strings.Contains(query, plainSecret) {
		t.Errorf("url(%v) = %q, %q; want neither to contain the secret", u, original, query)
	}

	// A secret in one link of a Link header is masked when another link has a
	// credential masked by name.
	h := m.header(http.Header{"Link": {`<https://a.example/x?access_token=abc>; rel="first", <https://a.example/` + plainSecret + `/y>; rel="next"`}})
	if got := h.Get("Link"); strings.Contains(got, plainSecret) || strings.Contains(got, "access_token=abc") {
		t.Errorf("Link header = %q; want the secret and the named token masked", got)
	}
}

func secretMasker(secrets ...string) masker {
	m := newMasker(nil)
	m.secrets = newSecretSet(secrets)
	return m
}
