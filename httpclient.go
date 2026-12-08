package main

import (
	"net/http"
	"net/url"
	"time"
)

// newHTTPClient builds the *http.Client used for outbound calls to AWS
// (SSO-OIDC), Kiro (runtime/management) and GitHub releases. A non-empty
// proxyURL routes every request through it; an empty proxyURL means a direct
// connection (the proxy decision, including any env vars, is resolved earlier
// by configureProxy).
//
// The client intentionally has no overall Timeout because model responses are
// long-lived streaming calls; per-attempt deadlines are applied by callers
// via context instead.
//
// Only HTTP/1.1 is offered: kiro-cli speaks HTTP/1.1 on every path (its Node
// engine uses fetch, its Rust half hyper without HTTP/2), so negotiating h2
// would set this service apart from the reference client. The
// GenerateAssistantResponse fallback is the one exception, see
// newLegacyHTTPClient.
func newHTTPClient(proxyURL string) *http.Client {
	transport := &http.Transport{
		Proxy:                 proxyFunc(proxyURL),
		Protocols:             http1Only(),
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   20 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second,
	}
	return &http.Client{Transport: transport}
}

// newLegacyHTTPClient derives the client for GenerateAssistantResponse from
// the shared one. It is the only stream whose silent stretches nothing keeps
// alive (CreateResponse sends keep-alive events), and a model can sit silent
// for minutes; proxies and gateways with shorter idle timeouts then reset an
// idle HTTP/1.1 connection mid-response. So the fallback speaks HTTP/2 and
// sends a PING when no frame arrived for SendPingTimeout, closing the
// connection when no Ack follows within PingTimeout. kiro-cli's v3 engine
// does not use this operation, so the protocol choice is invisible to it.
func newLegacyHTTPClient(client *http.Client) *http.Client {
	shared, ok := client.Transport.(*http.Transport)
	if !ok {
		return client // a caller's custom RoundTripper is used as is
	}
	transport := shared.Clone()
	protocols := &http.Protocols{}
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	transport.Protocols = protocols
	transport.HTTP2 = &http.HTTP2Config{
		SendPingTimeout: 30 * time.Second,
		PingTimeout:     15 * time.Second,
	}
	return &http.Client{Transport: transport}
}

// http1Only returns a protocol set without HTTP/2.
func http1Only() *http.Protocols {
	protocols := &http.Protocols{}
	protocols.SetHTTP1(true)
	return protocols
}

// proxyFunc returns a proxy resolver for the transport. A non-empty URL is used
// for every request; an empty URL disables proxying (direct connection), and
// crucially does NOT fall back to environment variables, since the caller has
// already folded those into the resolved value.
func proxyFunc(proxyURL string) func(*http.Request) (*url.URL, error) {
	if proxyURL == "" {
		return nil // direct connection
	}
	u, err := url.Parse(proxyURL)
	if err != nil {
		return nil
	}
	return func(*http.Request) (*url.URL, error) {
		return u, nil
	}
}
