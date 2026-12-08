package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The shared client speaks HTTP/1.1 like kiro-cli; only the
// GenerateAssistantResponse fallback negotiates HTTP/2, which lets it PING
// through the silent stretches of a stream.
func TestOnlyTheLegacyClientSpeaksHTTP2(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	shared := newHTTPClient("").Transport.(*http.Transport)
	shared.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig // trust the test certificate
	legacy := newLegacyHTTPClient(&http.Client{Transport: shared})

	for _, c := range []struct {
		name   string
		client *http.Client
		proto  string
	}{
		{"shared", &http.Client{Transport: shared}, "HTTP/1.1"},
		{"legacy", legacy, "HTTP/2.0"},
	} {
		resp, err := c.client.Get(srv.URL)
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, c.proto, resp.Proto, c.name)
	}

	transport := legacy.Transport.(*http.Transport)
	assert.Equal(t, 15*time.Second, transport.HTTP2.PingTimeout)
	assert.Equal(t, shared.TLSClientConfig.RootCAs, transport.TLSClientConfig.RootCAs, "the shared settings are carried over")
	assert.NotNil(t, newLegacyHTTPClient(newHTTPClient("http://127.0.0.1:9")).Transport.(*http.Transport).Proxy)

	// A caller's own RoundTripper cannot be adjusted and is used as is.
	custom := &rewriteTransport{}
	assert.Same(t, custom, newLegacyHTTPClient(&http.Client{Transport: custom}).Transport)
}
