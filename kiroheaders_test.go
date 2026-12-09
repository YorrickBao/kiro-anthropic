package main

import (
	"net/http"
	"runtime"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKiroUserAgent(t *testing.T) {
	// Exact template observed on the wire for kiro-cli 3.9.0's model requests.
	want := "KiroCLI/" + kiroCLIVersion + " KAS/" + kasVersion +
		" os/" + kiroUAPlatform() +
		" md/appVersion-" + kiroCLIVersion +
		" app/AmazonQ-For-CLI acp-client/kiro-cli-non-interactive"
	assert.Equal(t, want, kiroUserAgent())
}

func TestKiroSDKOS(t *testing.T) {
	got := kiroSDKOS()
	switch runtime.GOOS {
	case "darwin":
		assert.True(t, strings.HasPrefix(got, "darwin#"), got)
	case "linux":
		assert.True(t, strings.HasPrefix(got, "linux#"), got)
	case "windows":
		assert.True(t, strings.HasPrefix(got, "win32#"), got)
	}
	if kiroOSRelease() != "" {
		assert.True(t, strings.Contains(got, "#"), "a known release is appended: %q", got)
	}
}

func TestKiroSDKUserAgent(t *testing.T) {
	// Templates observed on the wire for kiro-cli 3.9.0's JavaScript SDK calls.
	sdk := "aws-sdk-js/1.0.0 ua/2.1 os/" + kiroSDKOS() +
		" lang/js md/nodejs#" + kiroNodeVersion + " api/"
	segments := kiroAppSegments()

	assert.Equal(t, sdk+"kirocontrolplanebearer#1.0.0 m/N,E "+strings.Join(segments, " "),
		kiroSDKControlPlane.userAgent())
	assert.Equal(t, sdk+"kiroruntime#1.0.0 m/N,E "+strings.Join(segments[:5], "-")+" "+segments[5],
		kiroSDKRuntime.userAgent())
}

func TestKiroOIDCUserAgent(t *testing.T) {
	// Exact header observed on the wire for kiro-cli 3.8.2's SSO-OIDC calls.
	want := "aws-sdk-rust/1.6.0 ua/2.1 api/ssooidc/1.100.0 os/" + kiroUAPlatform() +
		" lang/rust/1.94.1 m/E,N app/AmazonQ-For-CLI"
	assert.Equal(t, want, kiroOIDCUserAgent())
}

func TestApplyKiroModelHeaders(t *testing.T) {
	req, err := http.NewRequest(http.MethodPost, "https://runtime.us-east-1.kiro.dev/v1/responses", nil)
	require.NoError(t, err)
	applyKiroModelHeaders(req, "tok-123", "arn:x")

	// Exactly the headers the real request carries, down to the wire casing.
	assert.Equal(t, http.Header{
		"Content-Type":                {"application/json"},
		"x-amzn-kiro-origin":          {"KIRO_CLI"},
		"x-amzn-codewhisperer-optout": {"true"},
		"x-amzn-kiro-profile":         {"arn:x"},
		"Authorization":               {"Bearer tok-123"},
		"User-Agent":                  {kiroUserAgent()},
		"x-amzn-kiro-attempt":         {"1;max=3"},
		"x-amzn-kiro-fallback":        {"0;max=0"},
	}, req.Header)
	assert.True(t, req.Close, "the Node client does not reuse the connection")
}

func TestApplyKiroModelHeadersOmitsEmptyProfileAndToken(t *testing.T) {
	req, err := http.NewRequest(http.MethodPost, "https://runtime.us-east-1.kiro.dev/v1/responses", nil)
	require.NoError(t, err)
	applyKiroModelHeaders(req, "", "")

	assert.NotContains(t, req.Header, "x-amzn-kiro-profile")
	assert.NotContains(t, req.Header, "Authorization")
	assert.Contains(t, req.Header, "x-amzn-kiro-origin")
}

func TestApplyKiroSDKHeaders(t *testing.T) {
	req, err := http.NewRequest(http.MethodPost, "https://management.us-east-1.kiro.dev/", nil)
	require.NoError(t, err)
	applyKiroSDKHeaders(req, kiroSDKControlPlane, "tok-123", 3)

	// No content-collection optout here: only the model request carries it.
	assert.Equal(t, http.Header{
		"User-Agent":            {kiroSDKControlPlane.userAgent()},
		"x-amz-user-agent":      {"aws-sdk-js/1.0.0 " + strings.Join(kiroAppSegments(), " ")},
		"amz-sdk-invocation-id": {requestHeader(req, "amz-sdk-invocation-id")},
		"amz-sdk-request":       {"attempt=1; max=3"},
		"Authorization":         {"Bearer tok-123"},
	}, req.Header)
	assert.NoError(t, uuid.Validate(requestHeader(req, "amz-sdk-invocation-id")))
	assert.True(t, req.Close, "the Node client does not reuse the connection")
}

func TestApplyKiroSDKHeadersRuntimeSpelling(t *testing.T) {
	req, err := http.NewRequest(http.MethodPost, "https://runtime.us-east-1.kiro.dev/", nil)
	require.NoError(t, err)
	applyKiroSDKHeaders(req, kiroSDKRuntime, "", 1)

	segments := kiroAppSegments()
	assert.Equal(t, "aws-sdk-js/1.0.0 "+strings.Join(segments[:5], "-")+" "+segments[5], requestHeader(req, "x-amz-user-agent"))
	assert.Equal(t, "attempt=1; max=1", requestHeader(req, "amz-sdk-request"))
	assert.NotContains(t, req.Header, "Authorization")
}

func TestApplyKiroOIDCHeaders(t *testing.T) {
	req, err := http.NewRequest(http.MethodPost, "https://oidc.us-east-1.amazonaws.com/token", nil)
	require.NoError(t, err)
	applyKiroOIDCHeaders(req)

	// Exactly the headers the real request carries, down to the wire casing
	// where net/http does not manage the name.
	assert.Equal(t, http.Header{
		"User-Agent":            {kiroOIDCUserAgent()},
		"x-amz-user-agent":      {kiroOIDCUserAgent()},
		"amz-sdk-request":       {"attempt=1; max=3"},
		"amz-sdk-invocation-id": {requestHeader(req, "amz-sdk-invocation-id")},
		"accept":                {"*/*"},
		"Accept-Encoding":       {"gzip"},
		"content-type":          {"application/json"},
	}, req.Header)
	assert.NoError(t, uuid.Validate(requestHeader(req, "amz-sdk-invocation-id")))
	assert.False(t, req.Close, "the Rust client keeps its connections")
}
