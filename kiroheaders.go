package main

import (
	"net/http"
	"runtime"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// ---------------------------------------------------------------------------
// Client identity.
//
// The official kiro-cli (3.9.0, engine KAS 0.66.153) is the reference client
// for the Kiro backend. The values below reproduce what it puts on the wire,
// captured with mitmproxy on 2026-12-07 (3.8.2) and again on 2026-12-09
// (3.9.0). kiro-cli talks to the backend through
// three HTTP stacks, each with its own identification, and every request this
// service sends belongs to exactly one of them:
//
//  1. Model requests (POST /v1/responses), sent by the engine with fetch: a
//     bare User-Agent and none of the AWS SDK headers.
//  2. AWS SDK for JavaScript calls (control plane and runtime service): a
//     versioned SDK User-Agent plus the amz-sdk-* tracing headers.
//  3. SSO-OIDC calls (RegisterClient / CreateToken), sent by kiro-cli's Rust
//     half through the AWS SDK for Rust.
//
// Header names keep the casing the capturing stack used. Header order and the
// transport-managed names (Host, Content-Length) are net/http's. Alignment
// history and the re-alignment checklist live in README "与 kiro-cli 版本对齐".
// ---------------------------------------------------------------------------

const (
	// kiroCLIVersion tracks the kiro-cli release train; bump it together with
	// kasVersion and the versions in kiroOIDCUserAgent when the real CLI moves
	// far enough ahead that an old version stands out.
	kiroCLIVersion = "3.9.0"
	// kasVersion is the version of the agent engine (KAS) that sends the model
	// requests: the version half of the "KAS/" User-Agent segment.
	kasVersion = "0.66.153"
	// kiroNodeVersion is the Node.js runtime kiro-cli ships with: the
	// "md/nodejs#" segment of the SDK user agents.
	kiroNodeVersion = "22.23.4"
	// kiroOrigin is the client origin kiro-cli stamps on its requests.
	kiroOrigin = "KIRO_CLI"
)

// kiroUAPlatform names the host platform the way kiro-cli's user agents do.
// macos is the captured macOS value; the other names follow the same spelling
// (linux, windows).
func kiroUAPlatform() string {
	if runtime.GOOS == "darwin" {
		return "macos"
	}
	return runtime.GOOS
}

// kiroAppSegments is the kiro-cli part shared by every User-Agent, in wire
// order.
func kiroAppSegments() []string {
	return []string{
		"KiroCLI/" + kiroCLIVersion,
		"KAS/" + kasVersion,
		"os/" + kiroUAPlatform(),
		"md/appVersion-" + kiroCLIVersion,
		"app/AmazonQ-For-CLI",
		"acp-client/kiro-cli-non-interactive",
	}
}

// kiroUserAgent returns the User-Agent of kiro-cli's model requests. The
// variant is the non-interactive launch, which is what a headless service
// corresponds to; the interactive TUI differs only in the platform spelling
// (os/darwin) and the acp-client/kiro-cli segment.
func kiroUserAgent() string {
	return strings.Join(kiroAppSegments(), " ")
}

// kiroSDKClient names one of kiro-cli's AWS SDK for JavaScript clients. The
// two clients spell the application part of their User-Agent differently and
// report different SDK service ids.
type kiroSDKClient int

const (
	// kiroSDKControlPlane is the client behind ListAvailableModels,
	// GetUsageLimits and the other control-plane operations.
	kiroSDKControlPlane kiroSDKClient = iota
	// kiroSDKRuntime is the client behind KiroRuntimeService operations
	// (GetFeatureConfiguration, GenerateAssistantResponse).
	kiroSDKRuntime
)

// appUA returns the kiro-cli application part of the client's User-Agent.
func (c kiroSDKClient) appUA() string {
	segments := kiroAppSegments()
	if c == kiroSDKRuntime {
		// The runtime client joins everything up to the acp-client token
		// with hyphens.
		return strings.Join(segments[:5], "-") + " " + segments[5]
	}
	return strings.Join(segments, " ")
}

// userAgent returns the client's User-Agent.
func (c kiroSDKClient) userAgent() string {
	service := "kirocontrolplanebearer"
	if c == kiroSDKRuntime {
		service = "kiroruntime"
	}
	return "aws-sdk-js/1.0.0 ua/2.1 os/" + kiroSDKOS() +
		" lang/js md/nodejs#" + kiroNodeVersion +
		" api/" + service + "#1.0.0 m/N,E " + c.appUA()
}

// kiroSDKOS returns the os/<platform>#<release> segment of the SDK user
// agents, as Node's os.platform() and os.release() report it.
func kiroSDKOS() string {
	platform := runtime.GOOS
	if platform == "windows" {
		platform = "win32"
	}
	if release := kiroOSRelease(); release != "" {
		return platform + "#" + release
	}
	return platform
}

// applyKiroSDKHeaders stamps a request as coming from one of kiro-cli's
// AWS SDK for JavaScript clients and, when token is non-empty, authenticates
// it. Content-Type, X-Amz-Target and the body are left to the caller since
// they vary per operation.
//
// net/http looks User-Agent up by its canonical name and adds its own default
// when it does not find one, so that header is spelled canonically even
// though the Node client sends it lowercase.
func applyKiroSDKHeaders(req *http.Request, client kiroSDKClient, token string, maxAttempts int) {
	h := req.Header
	h["User-Agent"] = []string{client.userAgent()}
	h["x-amz-user-agent"] = []string{"aws-sdk-js/1.0.0 " + client.appUA()}
	h["amz-sdk-invocation-id"] = []string{uuid.NewString()}
	h["amz-sdk-request"] = []string{"attempt=1; max=" + strconv.Itoa(maxAttempts)}
	if token != "" {
		h["Authorization"] = []string{"Bearer " + token}
	}
	// The Node client opens a fresh connection per request.
	req.Close = true
}

// applyKiroModelHeaders stamps a model request (POST /v1/responses) the way
// the engine's fetch does, and authenticates it when token is non-empty.
// profileArn goes into the x-amzn-kiro-profile header when non-empty.
// Content-Type and the body are left to the caller.
func applyKiroModelHeaders(req *http.Request, token, profileArn string) {
	h := req.Header
	h["Content-Type"] = []string{"application/json"}
	h["x-amzn-kiro-origin"] = []string{kiroOrigin}
	h["x-amzn-codewhisperer-optout"] = []string{"true"}
	if profileArn != "" {
		h["x-amzn-kiro-profile"] = []string{profileArn}
	}
	if token != "" {
		h["Authorization"] = []string{"Bearer " + token}
	}
	h["User-Agent"] = []string{kiroUserAgent()}
	h["x-amzn-kiro-attempt"] = []string{"1;max=3"}
	h["x-amzn-kiro-fallback"] = []string{"0;max=0"}
	req.Close = true
}

// kiroOIDCUserAgent returns the User-Agent kiro-cli's Rust half sends with its
// SSO-OIDC calls.
func kiroOIDCUserAgent() string {
	return "aws-sdk-rust/1.6.0 ua/2.1 api/ssooidc/1.100.0 os/" + kiroUAPlatform() +
		" lang/rust/1.94.1 m/E,N app/AmazonQ-For-CLI"
}

// applyKiroOIDCHeaders stamps an SSO-OIDC request the way the AWS SDK for Rust
// does. The body is JSON for every OIDC operation this service sends, and the
// request asks for gzip, which leaves any decompression to the caller (see
// postOIDCOnce).
func applyKiroOIDCHeaders(req *http.Request) {
	ua := kiroOIDCUserAgent()
	h := req.Header
	// User-Agent and Accept-Encoding are looked up by their canonical names
	// by net/http, which would otherwise add defaults of its own beside them.
	h["User-Agent"] = []string{ua}
	h["x-amz-user-agent"] = []string{ua}
	h["amz-sdk-request"] = []string{"attempt=1; max=3"}
	h["amz-sdk-invocation-id"] = []string{uuid.NewString()}
	h["accept"] = []string{"*/*"}
	h["Accept-Encoding"] = []string{"gzip"}
	h["content-type"] = []string{"application/json"}
}
