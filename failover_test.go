package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeRuntime stands in for both runtime.<region>.kiro.dev and
// management.<region>.kiro.dev (rewriteTransport sends both to it). It returns
// 500 for accounts whose bearer token is in badTokens, and a 200 stream with
// one content frame otherwise, recording which tokens were seen.
type fakeRuntime struct {
	srv                *httptest.Server
	badTokens          map[string]bool
	unauthorizedTokens map[string]bool
	refreshAccessToken string
	refreshHook        func()
	seen               []string
	// bodies maps a bearer token to a raw 200 response body (event-stream
	// frames). When set for a token, it is served instead of the default content
	// frame, letting tests exercise post-200 in-stream outcomes.
	bodies map[string][]byte
	// modelsFor returns a per-token model list for ListAvailableModels.
	modelsFor map[string][]kiroModelInfo
	// modelsError marks tokens whose ListAvailableModels should fail, forcing the
	// mapModel fallback path.
	modelsError map[string]bool
	// invalidModel marks tokens whose model request is answered with the 404
	// the runtime gives an unknown model (simulating a stale cached model list).
	invalidModel map[string]bool
	// truncated marks tokens whose stream is cut off mid-body: the response
	// promises more bytes than it delivers, so the read fails after the content.
	truncated map[string]bool
	// modelsHook runs inside a model-list request before its response is written.
	// Tests use it to mutate an account while model resolution is in flight.
	modelsHook func(string)
	// Recorded on each Send: the operation it took, and the bearer token,
	// modelId, and conversationId it carried.
	modelTargets        []string
	sendTokens          []string
	sentModels          []string
	sentConversationIDs []string
}

func newFakeRuntime(t *testing.T, bad ...string) *fakeRuntime {
	t.Helper()
	f := &fakeRuntime{
		badTokens:          map[string]bool{},
		unauthorizedTokens: map[string]bool{},
		bodies:             map[string][]byte{},
		modelsFor:          map[string][]kiroModelInfo{},
		modelsError:        map[string]bool{},
		invalidModel:       map[string]bool{},
		truncated:          map[string]bool{},
	}
	for _, b := range bad {
		f.badTokens[b] = true
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" && f.refreshAccessToken != "" {
			if f.refreshHook != nil {
				f.refreshHook()
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accessToken": f.refreshAccessToken,
				"expiresIn":   3600,
			})
			return
		}

		tok := r.Header.Get("Authorization")
		f.seen = append(f.seen, tok)

		// management endpoint: ListAvailableModels.
		if requestTarget(r) == "KiroControlPlaneBearerService.ListAvailableModels" {
			if f.modelsError[tok] {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"models down"}`))
				return
			}
			if f.modelsHook != nil {
				f.modelsHook(tok)
			}
			w.Header().Set("Content-Type", "application/json")
			out, _ := json.Marshal(map[string]any{"models": f.modelsFor[tok]})
			_, _ = w.Write(out)
			return
		}

		// Model request: record the operation and what it carried.
		if strings.HasSuffix(r.URL.Path, "/v1/responses") || requestTarget(r) == "KiroRuntimeService.GenerateAssistantResponse" {
			if sent, err := decodeModelRequest(r); err == nil {
				f.modelTargets = append(f.modelTargets, requestTarget(r))
				f.sentConversationIDs = append(f.sentConversationIDs, sent.ConversationState.ConversationID)
				if um := sent.ConversationState.CurrentMessage.UserInputMessage; um != nil && um.ModelID != "" {
					f.sendTokens = append(f.sendTokens, tok)
					f.sentModels = append(f.sentModels, um.ModelID)
				}
			}
		}

		if f.unauthorizedTokens[tok] {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"expired"}`))
			return
		}
		if f.invalidModel[tok] {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"Invalid model ID: stale. Please select a different model to continue.","type":"not_found","param":"model","code":"model_not_found"}}`))
			return
		}
		if f.badTokens[tok] {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"boom"}`))
			return
		}
		body, ok := f.bodies[tok]
		if !ok {
			body = contentFrame("ok")
		}
		if f.truncated[tok] {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)+16))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// serverWithPool builds a Server whose KiroClient is routed to the fake runtime,
// with the given accounts in the store. Accounts get a valid access token and a
// far-future expiry so accessToken() does not attempt a refresh.
func serverWithPool(t *testing.T, rt *fakeRuntime, accessTokens ...string) *Server {
	t.Helper()
	return serverWithPoolOnArm(t, rt, false, accessTokens...)
}

// serverWithPoolOnArm is serverWithPool for accounts outside the
// create_response_api experiment when legacy is set: their model requests
// take the GenerateAssistantResponse fallback.
func serverWithPoolOnArm(t *testing.T, rt *fakeRuntime, legacy bool, accessTokens ...string) *Server {
	t.Helper()
	target, err := url.Parse(rt.srv.URL)
	require.NoError(t, err)
	client := &http.Client{Transport: &rewriteTransport{host: target.Host, scheme: target.Scheme, legacyArm: legacy}}

	store, err := NewAccountStore(filepath.Join(t.TempDir(), "accounts.json"))
	require.NoError(t, err)
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	for i, at := range accessTokens {
		require.NoError(t, store.Add(&StoredAccount{
			ID: at, ClientID: "c", ClientSecret: "s", RefreshToken: "r",
			Region: "us-east-1", AccessToken: at, ExpiresAt: future,
			ProfileArn: "arn:x", OverageEnabled: true, CreatedAt: string(rune('0' + i)),
		}))
	}

	cfg := &Config{}
	s := &Server{cfg: cfg, kiro: NewKiroClient(client), modelsCache: map[string]modelsCacheEntry{}}
	s.setAccounts(store, client)
	return s
}

func TestMessagesMapsLockedUpstreamError(t *testing.T) {
	runtimeCalls := make(chan struct{}, maxAccountAttempts)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := requestTarget(r)
		switch {
		case target == "KiroControlPlaneBearerService.ListAvailableModels":
			writeJSON(w, http.StatusOK, map[string]any{
				"models": []kiroModelInfo{{ModelID: "claude-sonnet-5"}},
			})
		case strings.HasSuffix(r.URL.Path, "/v1/responses"):
			runtimeCalls <- struct{}{}
			writeJSON(w, http.StatusLocked, map[string]any{"message": "account locked"})
		default:
			t.Errorf("unexpected upstream target %q", target)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "unexpected target"})
		}
	}))
	defer upstream.Close()

	s := serverWithPool(t, &fakeRuntime{srv: upstream}, "acc")
	body := `{"model":"claude-sonnet-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	require.Equal(t, http.StatusLocked, rec.Code, rec.Body.String())
	var got struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "error", got.Type)
	assert.Equal(t, "api_error", got.Error.Type)
	assert.Contains(t, got.Error.Message, "account locked")
	assert.Equal(t, 1, len(runtimeCalls), "locked account should be sent once")
}

func TestHandleModelsFallback(t *testing.T) {
	const apiKey = "test-api-key"
	s := NewServer(&Config{APIKey: apiKey}, http.DefaultClient)
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("x-api-key", apiKey)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got struct {
		Data []struct {
			Type        string `json:"type"`
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
			CreatedAt   string `json:"created_at"`
		} `json:"data"`
		HasMore *bool  `json:"has_more"`
		FirstID string `json:"first_id"`
		LastID  string `json:"last_id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Len(t, got.Data, len(fallbackModels))
	require.NotNil(t, got.HasMore, "has_more must be present")
	assert.False(t, *got.HasMore)
	assert.Equal(t, fallbackModels[0], got.FirstID)
	assert.Equal(t, fallbackModels[len(fallbackModels)-1], got.LastID)
	for i, wantID := range fallbackModels {
		item := got.Data[i]
		assert.Equal(t, "model", item.Type)
		assert.Equal(t, wantID, item.ID)
		assert.Equal(t, wantID, item.DisplayName)
		_, err := time.Parse(time.RFC3339, item.CreatedAt)
		assert.NoErrorf(t, err, "created_at for %s", wantID)
	}
}

func requireSingleConversationID(t *testing.T, ids []string) string {
	t.Helper()
	require.NotEmpty(t, ids)
	want := ids[0]
	require.NoError(t, uuid.Validate(want))
	for i, id := range ids[1:] {
		assert.Equal(t, want, id, "send %d changed conversationId", i+1)
	}
	return want
}

func TestOpenStreamFailsOverToHealthyAccount(t *testing.T) {
	// "good1" is bad upstream; "good2" succeeds.
	rt := newFakeRuntime(t, "Bearer good1")
	s := serverWithPool(t, rt, "good1", "good2")

	kreq := &kiroRequest{}
	stream, err := s.openStream(context.Background(), kreq, nil)
	require.NoError(t, err, "should fail over to the healthy account")
	require.NotNil(t, stream)
	stream.Close()

	assert.Contains(t, rt.seen, "Bearer good1", "tried the failing account")
	assert.Contains(t, rt.seen, "Bearer good2", "then the healthy one")
	assert.Equal(t, "arn:x", kreq.ProfileArn)
	requireSingleConversationID(t, rt.sentConversationIDs)
}

func TestOpenStreamPrefersBaseBeforeOverage(t *testing.T) {
	rt := newFakeRuntime(t)
	s := serverWithPool(t, rt, "overage", "base")
	require.True(t, applyFreshUsage(t, s.selector, "overage", testOverageUsage(), usageObservationAuthoritative))
	require.True(t, applyFreshUsage(t, s.selector, "base", testBaseUsage(), usageObservationAuthoritative))

	stream, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.NoError(t, err)
	require.NotNil(t, stream)
	stream.Close()
	assert.Equal(t, []string{"Bearer base"}, rt.seen)
}

func TestOpenStreamFallsBackToOverageAfterBaseFailure(t *testing.T) {
	rt := newFakeRuntime(t, "Bearer base")
	s := serverWithPool(t, rt, "overage", "base")
	require.True(t, applyFreshUsage(t, s.selector, "overage", testOverageUsage(), usageObservationAuthoritative))
	require.True(t, applyFreshUsage(t, s.selector, "base", testBaseUsage(), usageObservationAuthoritative))

	stream, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.NoError(t, err)
	require.NotNil(t, stream)
	stream.Close()
	assert.Equal(t, []string{"Bearer base", "Bearer overage"}, rt.seen)
}

func TestMessagesUsesClaudeCodeSessionAffinity(t *testing.T) {
	const body = `{"model":"gpt-4o","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	send := func(t *testing.T, handler http.Handler, sessionID string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		if sessionID != "" {
			req.Header.Set(claudeCodeSessionIDHeader, sessionID)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}

	t.Run("same session", func(t *testing.T) {
		rt := newFakeRuntime(t)
		for _, id := range []string{"a", "b", "c"} {
			rt.modelsFor["Bearer "+id] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
		}
		s := serverWithPool(t, rt, "a", "b", "c")
		handler := s.Handler()
		const sessionID = "550e8400-e29b-41d4-a716-446655440000"
		expected := requireLease(t, s.selector.pickFor(map[string]bool{}, sessionID)).creds.id

		send(t, handler, "  "+sessionID+"  ")
		for i := 0; i < 2; i++ {
			send(t, handler, sessionID)
		}
		assert.Equal(t, []string{"Bearer " + expected, "Bearer " + expected, "Bearer " + expected}, rt.sendTokens)
		requireSingleConversationID(t, rt.sentConversationIDs)
	})

	t.Run("maximum length session", func(t *testing.T) {
		rt := newFakeRuntime(t)
		for _, id := range []string{"a", "b"} {
			rt.modelsFor["Bearer "+id] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
		}
		s := serverWithPool(t, rt, "a", "b")
		handler := s.Handler()
		sessionID := strings.Repeat("s", maxSessionIDBytes)
		expected := requireLease(t, s.selector.pickFor(map[string]bool{}, sessionID)).creds.id

		send(t, handler, sessionID)
		send(t, handler, sessionID)

		assert.Equal(t, []string{"Bearer " + expected, "Bearer " + expected}, rt.sendTokens)
		requireSingleConversationID(t, rt.sentConversationIDs)
	})

	t.Run("different sessions", func(t *testing.T) {
		rt := newFakeRuntime(t)
		rt.modelsFor["Bearer a"] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
		s := serverWithPool(t, rt, "a")
		handler := s.Handler()

		send(t, handler, "session-a")
		send(t, handler, "session-b")

		require.Len(t, rt.sentConversationIDs, 2)
		require.NoError(t, uuid.Validate(rt.sentConversationIDs[0]))
		require.NoError(t, uuid.Validate(rt.sentConversationIDs[1]))
		assert.NotEqual(t, rt.sentConversationIDs[0], rt.sentConversationIDs[1])
	})

	t.Run("oversized session falls back to round robin", func(t *testing.T) {
		rt := newFakeRuntime(t)
		for _, id := range []string{"a", "b"} {
			rt.modelsFor["Bearer "+id] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
		}
		s := serverWithPool(t, rt, "a", "b")
		handler := s.Handler()
		sessionID := strings.Repeat("s", maxSessionIDBytes+1)

		send(t, handler, sessionID)
		send(t, handler, sessionID)

		assert.Equal(t, []string{"Bearer a", "Bearer b"}, rt.sendTokens)
		require.Len(t, rt.sentConversationIDs, 2)
		require.NoError(t, uuid.Validate(rt.sentConversationIDs[0]))
		require.NoError(t, uuid.Validate(rt.sentConversationIDs[1]))
		assert.NotEqual(t, rt.sentConversationIDs[0], rt.sentConversationIDs[1])
	})

	t.Run("missing or blank session", func(t *testing.T) {
		rt := newFakeRuntime(t)
		for _, id := range []string{"a", "b"} {
			rt.modelsFor["Bearer "+id] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
		}
		s := serverWithPool(t, rt, "a", "b")
		handler := s.Handler()

		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set(claudeCodeSessionIDHeader, "   ")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		send(t, handler, "")

		assert.Equal(t, []string{"Bearer a", "Bearer b"}, rt.sendTokens)
		require.Len(t, rt.sentConversationIDs, 2)
		require.NoError(t, uuid.Validate(rt.sentConversationIDs[0]))
		require.NoError(t, uuid.Validate(rt.sentConversationIDs[1]))
		assert.NotEqual(t, rt.sentConversationIDs[0], rt.sentConversationIDs[1])
	})
}

func TestMessagesPinsExistingConversationBeforeReadingBody(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.modelsFor["Bearer a"] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
	s := serverWithPool(t, rt, "a")
	clock := &conversationTestClock{now: time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC)}
	s.conversations.ttl = defaultConversationTTL
	s.conversations.maxEntries = 8
	s.conversations.now = clock.Now

	const sessionID = "session-active-during-request-preparation"
	first, release, err := s.conversations.Acquire(sessionID)
	require.NoError(t, err)
	release()
	clock.Advance(defaultConversationTTL - time.Second)

	bodyReader, bodyWriter := io.Pipe()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Body = bodyReader
	req.Header.Set(claudeCodeSessionIDHeader, sessionID)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		s.Handler().ServeHTTP(rec, req)
		close(done)
	}()

	pinned := assert.Eventually(t, func() bool {
		s.conversations.mu.Lock()
		defer s.conversations.mu.Unlock()
		for _, entry := range s.conversations.entries {
			if entry.inFlight > 0 {
				return true
			}
		}
		return false
	}, time.Second, time.Millisecond, "existing session should be pinned before body reading")
	if !pinned {
		_ = bodyWriter.Close()
		<-done
		return
	}

	clock.Advance(defaultConversationTTL + time.Second)
	s.conversations.Sweep(clock.Now())
	assert.Equal(t, 1, conversationRegistrySize(&s.conversations), "active request must survive a TTL sweep")

	const body = `{"model":"gpt-4o","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	_, err = io.WriteString(bodyWriter, body)
	require.NoError(t, err)
	require.NoError(t, bodyWriter.Close())
	<-done

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, first, requireSingleConversationID(t, rt.sentConversationIDs))
}

func TestMessagesCanceledRequestDoesNotCreateConversation(t *testing.T) {
	rt := newFakeRuntime(t)
	s := serverWithPool(t, rt, "a")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	const body = `{"model":"gpt-4o","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)).WithContext(ctx)
	req.Header.Set(claudeCodeSessionIDHeader, "canceled-new-session")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	assert.Zero(t, conversationRegistrySize(&s.conversations))
	assert.Empty(t, rt.sentConversationIDs, "canceled request must not reach the runtime")
}

func TestMessagesConversationRegistryFullReturns503(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.modelsFor["Bearer a"] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
	s := serverWithPool(t, rt, "a")
	s.conversations.maxEntries = 1
	_, release, err := s.conversations.Acquire("occupied-session")
	require.NoError(t, err)
	release()

	body := `{"model":"gpt-4o","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set(claudeCodeSessionIDHeader, "new-session")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Contains(t, rec.Body.String(), errConversationRegistryFull.Error())
	assert.Empty(t, rt.sentConversationIDs, "a rejected new session must not reach the runtime")
}

func TestOpenStreamSessionAffinityFailsOverDeterministically(t *testing.T) {
	rt := newFakeRuntime(t)
	s := serverWithPool(t, rt, "a", "b", "c")
	const sessionID = "runtime-failover-session"
	primary := requireLease(t, s.selector.pickFor(map[string]bool{}, sessionID)).creds.id
	secondary := requireLease(t, s.selector.pickFor(map[string]bool{primary: true}, sessionID)).creds.id
	rt.badTokens["Bearer "+primary] = true
	ctx := context.WithValue(context.Background(), ctxKeyAccountAffinity{}, sessionID)

	stream, err := s.openStream(ctx, &kiroRequest{}, nil)
	require.NoError(t, err)
	require.NotNil(t, stream)
	stream.Close()
	assert.Equal(t, []string{"Bearer " + primary, "Bearer " + secondary}, rt.seen)
	requireSingleConversationID(t, rt.sentConversationIDs)
}

func TestOpenStreamSessionAffinityModelSkipsDoNotConsumeSendBudget(t *testing.T) {
	accounts := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"}
	const sessionID = "model-skip-session"
	serve := accounts[0]
	for _, id := range accounts[1:] {
		score := accountAffinityScore(sessionID, id)
		serveScore := accountAffinityScore(sessionID, serve)
		if score < serveScore || (score == serveScore && id > serve) {
			serve = id
		}
	}

	rt := newFakeRuntime(t)
	for _, id := range accounts {
		modelID := "claude-opus-4.8"
		if id == serve {
			modelID = "gpt-5.6-sol"
		}
		rt.modelsFor["Bearer "+id] = []kiroModelInfo{{ModelID: modelID}}
	}
	s := serverWithPool(t, rt, accounts...)
	ctx := context.WithValue(context.Background(), ctxKeyAccountAffinity{}, sessionID)

	stream, err := s.openStream(ctx, &kiroRequest{}, msgAreq("gpt-4o"))
	require.NoError(t, err)
	require.NotNil(t, stream)
	stream.Close()
	assert.Equal(t, []string{"Bearer " + serve}, rt.sendTokens)
}

func TestOpenStreamAllAccountsFail(t *testing.T) {
	rt := newFakeRuntime(t, "Bearer a", "Bearer b")
	s := serverWithPool(t, rt, "a", "b")

	_, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.Error(t, err, "no healthy account -> error surfaces")
	he, ok := err.(*kiroHTTPError)
	require.True(t, ok)
	assert.Equal(t, http.StatusInternalServerError, he.Status)
}

// TestOpenStreamFailsOverOnFirstFrameException verifies that an upstream error
// arriving as the very first stream frame (a 200 followed by an exception, with
// no content produced) triggers pre-stream failover to a healthy account rather
// than surfacing mid-stream.
func TestOpenStreamFailsOverOnFirstFrameException(t *testing.T) {
	rt := newFakeRuntime(t)
	// "bad" returns 200 then immediately errors; "good" returns 200 + content.
	rt.bodies["Bearer bad"] = serverErrorFrame(
		"Encountered an unexpected error when processing the request, please try again.")
	rt.bodies["Bearer good"] = contentFrame("hi")
	s := serverWithPool(t, rt, "bad", "good")

	stream, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.NoError(t, err, "first-frame exception should fail over to healthy account")
	require.NotNil(t, stream)
	defer stream.Close()

	// The healthy stream's first event must be replayed intact by Recv.
	ev, err := stream.Recv()
	require.NoError(t, err)
	assert.Equal(t, evText, ev.Kind)
	assert.Equal(t, "hi", ev.Text)

	assert.Contains(t, rt.seen, "Bearer bad", "tried the failing account")
	assert.Contains(t, rt.seen, "Bearer good", "then the healthy one")
}

// TestOpenStreamAllFirstFrameExceptions verifies that when every account errors
// on the first frame, the upstream error surfaces instead of a healthy stream.
func TestOpenStreamAllFirstFrameExceptions(t *testing.T) {
	rt := newFakeRuntime(t)
	body := serverErrorFrame("please try again")
	rt.bodies["Bearer a"] = body
	rt.bodies["Bearer b"] = body
	s := serverWithPool(t, rt, "a", "b")

	_, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.Error(t, err)
	he, ok := err.(*kiroHTTPError)
	require.True(t, ok, "want kiroHTTPError, got %T", err)
	assert.Equal(t, http.StatusInternalServerError, he.Status, "the in-stream server error carries its own status")
}

func TestOpenStreamAllFirstFrameThrottledReturns429(t *testing.T) {
	rt := newFakeRuntime(t)
	body := throttleFrame("slow down")
	rt.bodies["Bearer a"] = body
	rt.bodies["Bearer b"] = body
	s := serverWithPool(t, rt, "a", "b")

	_, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.Error(t, err)
	he, ok := err.(*kiroHTTPError)
	require.True(t, ok, "want kiroHTTPError, got %T", err)
	assert.Equal(t, http.StatusTooManyRequests, he.Status)
	assert.Equal(t, []string{"Bearer a", "Bearer b"}, rt.seen)
}

// TestDispatchFairnessTwoAccounts verifies that with 2 healthy accounts,
// consecutive dispatches alternate evenly (round-robin actually rotates).
func TestDispatchFairnessTwoAccounts(t *testing.T) {
	rt := newFakeRuntime(t) // both accounts healthy
	s := serverWithPool(t, rt, "a", "b")

	for i := 0; i < 6; i++ {
		stream, err := s.openStream(context.Background(), &kiroRequest{}, nil)
		require.NoError(t, err)
		stream.Close()
	}
	served := map[string]int{}
	for _, tok := range rt.seen {
		served[tok]++
	}
	assert.Equal(t, 3, served["Bearer a"], "got %v", served)
	assert.Equal(t, 3, served["Bearer b"], "got %v", served)
}

func TestOpenStreamEmptyPool(t *testing.T) {
	rt := newFakeRuntime(t)
	s := serverWithPool(t, rt) // no accounts
	_, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.ErrorIs(t, err, errNoAccount)
}

func TestOpenStreamRequestErrorDoesNotBurnAccounts(t *testing.T) {
	// 400 (not a thinking-signature error) is a request problem: stop immediately.
	rt := &fakeRuntime{badTokens: map[string]bool{}}
	rt.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rt.seen = append(rt.seen, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"bad input"}`))
	}))
	t.Cleanup(rt.srv.Close)
	s := serverWithPool(t, rt, "a", "b", "c")

	_, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.Error(t, err)
	assert.Len(t, rt.seen, 1, "a 400 should not try further accounts")
}

// TestOpenStreamQuotaErrorParksDepleted verifies that a serviceQuotaExceededError
// arriving as the first frame fails over to a healthy account AND parks the
// exhausted one as depleted (not the short cooldown), so it is not retried
// every 60s.
func TestOpenStreamQuotaErrorParksDepleted(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.bodies["Bearer bad"] = quotaErrorFrame("You have exceeded your service quota")
	rt.bodies["Bearer good"] = contentFrame("hi")
	s := serverWithPool(t, rt, "bad", "good")

	stream, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.NoError(t, err, "quota error should fail over to the healthy account")
	require.NotNil(t, stream)
	defer stream.Close()

	// The exhausted account is parked as depleted, distinct from the cooldown.
	s.selector.mu.Lock()
	state := s.selector.states["bad"]
	depleted := state != nil && state.quota == quotaDepleted && state.reactive
	cooling := state != nil && time.Now().Before(state.cooldownUntil)
	s.selector.mu.Unlock()
	assert.True(t, depleted, "quota-exhausted account is parked as depleted")
	assert.False(t, cooling, "depleted is distinct from the short cooldown")
}

func TestOpenStreamLateQuotaErrorParksDepleted(t *testing.T) {
	rt := newFakeRuntime(t)
	body := append(contentFrame("hi"), quotaErrorFrame("late quota")...)
	rt.bodies["Bearer acc"] = body
	s := serverWithPool(t, rt, "acc")

	stream, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.NoError(t, err)
	defer stream.Close()

	// firstFrameFailure primed this content event; Recv must replay and observe
	// it once without changing quota state.
	ev, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, evText, ev.Kind)
	assert.False(t, s.selector.isReactivelyDepleted("acc", runtimeRevision(t, s.accounts, "acc")))

	ev, err = stream.Recv()
	require.NoError(t, err)
	require.Equal(t, evError, ev.Kind)
	assert.Equal(t, "ServiceQuotaExceededException", ev.ErrKind)
	assert.True(t, s.selector.isReactivelyDepleted("acc", runtimeRevision(t, s.accounts, "acc")))
}

func TestMessagesLateEventPreservesErrorMapping(t *testing.T) {
	requestBody := `{"model":"claude-sonnet-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	cases := []struct {
		name    string
		frame   []byte
		status  int
		errType string
	}{
		{"quota", quotaErrorFrame("credit exhausted"), http.StatusPaymentRequired, "api_error"},
		{"validation", validationFrame("bad request"), http.StatusBadRequest, "invalid_request_error"},
		{"throttle", throttleFrame("slow down"), http.StatusTooManyRequests, "rate_limit_error"},
		{"upstream", serverErrorFrame("failed"), http.StatusBadGateway, "api_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := newFakeRuntime(t)
			rt.bodies["Bearer acc"] = append(contentFrame("partial"), tc.frame...)
			s := serverWithPool(t, rt, "acc")
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(requestBody))
			rec := httptest.NewRecorder()

			s.Handler().ServeHTTP(rec, req)

			assert.Equal(t, tc.status, rec.Code)
			var body struct {
				Error struct {
					Type string `json:"type"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(t, tc.errType, body.Error.Type)
		})
	}
}

func TestStreamingLateEventPreservesErrorType(t *testing.T) {
	requestBody := `{"model":"claude-sonnet-5","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	cases := []struct {
		name    string
		frame   []byte
		errType string
	}{
		{"validation", validationFrame("bad request"), "invalid_request_error"},
		{"throttle", throttleFrame("slow down"), "rate_limit_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := newFakeRuntime(t)
			rt.bodies["Bearer acc"] = append(contentFrame("partial"), tc.frame...)
			s := serverWithPool(t, rt, "acc")
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(requestBody))
			rec := httptest.NewRecorder()

			s.Handler().ServeHTTP(rec, req)

			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Contains(t, rec.Body.String(), `"type":"`+tc.errType+`"`)
		})
	}
}

func TestOpenStreamLateQuotaObservedExactlyOnce(t *testing.T) {
	rt := newFakeRuntime(t)
	body := append(contentFrame("hi"), quotaErrorFrame("first")...)
	body = append(body, quotaErrorFrame("duplicate")...)
	rt.bodies["Bearer acc"] = body
	s := serverWithPool(t, rt, "acc")

	stream, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.NoError(t, err)
	defer stream.Close()
	_, err = stream.Recv() // replay primed content
	require.NoError(t, err)

	s.selector.mu.Lock()
	before := s.selector.states["acc"].generation
	s.selector.mu.Unlock()
	for range 2 {
		ev, recvErr := stream.Recv()
		require.NoError(t, recvErr)
		require.Equal(t, evError, ev.Kind)
	}
	s.selector.mu.Lock()
	state := s.selector.states["acc"]
	after := state.generation
	reactive := state.reactive
	s.selector.mu.Unlock()
	assert.True(t, reactive)
	assert.Equal(t, before+1, after, "duplicate late quota events must not mutate selector twice")
}

func TestOpenStreamLateAccountErrorStartsCooldown(t *testing.T) {
	rt := newFakeRuntime(t)
	body := append(contentFrame("hi"), serverErrorFrame("late failure")...)
	rt.bodies["Bearer acc"] = body
	s := serverWithPool(t, rt, "acc")

	stream, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.NoError(t, err)
	defer stream.Close()
	_, err = stream.Recv()
	require.NoError(t, err)
	ev, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, evError, ev.Kind)

	s.selector.mu.Lock()
	cooling := time.Now().Before(s.selector.states["acc"].cooldownUntil)
	s.selector.mu.Unlock()
	assert.True(t, cooling, "late account failure must cool the account for future routing")
}

func TestOpenStreamLateTransportErrorStartsCooldown(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.bodies["Bearer acc"] = contentFrame("hi")
	rt.truncated["Bearer acc"] = true
	s := serverWithPool(t, rt, "acc")

	stream, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.NoError(t, err)
	defer stream.Close()
	_, err = stream.Recv()
	require.NoError(t, err)
	_, err = stream.Recv()
	require.Error(t, err)

	s.selector.mu.Lock()
	cooling := time.Now().Before(s.selector.states["acc"].cooldownUntil)
	s.selector.mu.Unlock()
	assert.True(t, cooling, "late decoder/transport failure must cool the account")
}

func TestOpenStreamLateQuotaUpgradesPriorCooldown(t *testing.T) {
	rt := newFakeRuntime(t)
	body := append(contentFrame("hi"), serverErrorFrame("late failure")...)
	body = append(body, quotaErrorFrame("quota after failure")...)
	rt.bodies["Bearer acc"] = body
	s := serverWithPool(t, rt, "acc")

	stream, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.NoError(t, err)
	defer stream.Close()
	for range 3 {
		_, err = stream.Recv()
		require.NoError(t, err)
	}
	assert.True(t, s.selector.isReactivelyDepleted("acc", runtimeRevision(t, s.accounts, "acc")))
}

// TestDepletedAccountSkippedOnNextRequest verifies the preventive effect: once
// parked, an exhausted account is not retried on the next request (it would be
// re-tried every time under the old reactive-only cooldown behavior).
func TestDepletedAccountSkippedOnNextRequest(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.bodies["Bearer bad"] = quotaErrorFrame("exceeded")
	rt.bodies["Bearer good"] = contentFrame("hi")
	s := serverWithPool(t, rt, "bad", "good")

	// First request: tries "bad" (quota error -> depleted), then "good".
	st1, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.NoError(t, err)
	st1.Close()

	rt.seen = nil
	// Second request: "bad" is depleted -> skip straight to "good".
	st2, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.NoError(t, err)
	st2.Close()

	assert.NotContains(t, rt.seen, "Bearer bad", "depleted account is not retried on the next request")
	assert.Contains(t, rt.seen, "Bearer good")
}

func TestMessagesKnownDepletedPoolReturns402WithoutRuntimeProbe(t *testing.T) {
	var usageCalls int
	var runtimeCalls int
	s := newUsageBackedServer(t, true, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/getUsageLimits" {
			usageCalls++
			writeUsageResponse(w, 0)
			return
		}
		runtimeCalls++
		http.Error(w, "unexpected runtime request", http.StatusInternalServerError)
	})
	body := `{"model":"claude-sonnet-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`

	for range 2 {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusPaymentRequired, rec.Code)
		assert.Contains(t, rec.Body.String(), "account pool quota exhausted")
	}
	assert.Equal(t, 1, usageCalls, "sticky depletion should avoid repeated request-path usage checks")
	assert.Zero(t, runtimeCalls, "known depletion must never be verified with inference traffic")
}

// msgAreq builds a minimal non-nil Anthropic request so openStream takes the
// per-account model-resolution path (areq != nil).
func msgAreq(model string) *anthropicRequest {
	return &anthropicRequest{
		Model:     model,
		MaxTokens: 16,
		Messages:  []anthropicMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
	}
}

// TestOpenStreamRoutesToAccountServingModel: a "gpt-4o" request must skip the
// Claude-only account and land on the GPT account, sending its concrete modelId.
func TestOpenStreamRoutesToAccountServingModel(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.modelsFor["Bearer claude"] = []kiroModelInfo{{ModelID: "claude-opus-4.8"}}
	rt.modelsFor["Bearer gpt"] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
	s := serverWithPool(t, rt, "claude", "gpt")

	stream, err := s.openStream(context.Background(), &kiroRequest{}, msgAreq("gpt-4o"))
	require.NoError(t, err)
	require.NotNil(t, stream)
	stream.Close()

	require.Len(t, rt.sentModels, 1, "exactly one Send should occur")
	assert.Equal(t, "gpt-5.6-sol", rt.sentModels[0], "resolved to the account's concrete model")
	assert.Equal(t, []string{"Bearer gpt"}, rt.sendTokens, "routed to the gpt account only")
}

// TestOpenStreamSkipsAllAccountsMissingModel: when no account serves the model,
// nothing is sent and errModelUnavailable surfaces (mapped to 400 by the handler).
func TestOpenStreamSkipsAllAccountsMissingModel(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.modelsFor["Bearer a"] = []kiroModelInfo{{ModelID: "claude-opus-4.8"}}
	rt.modelsFor["Bearer b"] = []kiroModelInfo{{ModelID: "claude-sonnet-4.5"}}
	s := serverWithPool(t, rt, "a", "b")

	_, err := s.openStream(context.Background(), &kiroRequest{}, msgAreq("gpt-4o"))
	require.ErrorIs(t, err, errModelUnavailable)
	assert.Empty(t, rt.sentModels, "no Send should occur when no account serves the model")
}

func TestOpenStreamModelSkipsDoNotConsumeRuntimeAttemptBudget(t *testing.T) {
	rt := newFakeRuntime(t)
	accounts := []string{"skip0", "skip1", "skip2", "skip3", "skip4", "skip5", "skip6", "skip7", "skip8", "skip9", "serve"}
	for _, id := range accounts[:10] {
		rt.modelsFor["Bearer "+id] = []kiroModelInfo{{ModelID: "claude-opus-4.8"}}
	}
	rt.modelsFor["Bearer serve"] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
	rt.bodies["Bearer serve"] = contentFrame("hi")
	s := serverWithPool(t, rt, accounts...)

	stream, err := s.openStream(context.Background(), &kiroRequest{}, msgAreq("gpt-4o"))
	require.NoError(t, err)
	require.NotNil(t, stream)
	stream.Close()
	assert.Equal(t, []string{"Bearer serve"}, rt.sendTokens)
}

func TestOpenStreamCapsActualRuntimeSends(t *testing.T) {
	accounts := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"}
	bad := make([]string, len(accounts))
	for i, id := range accounts {
		bad[i] = "Bearer " + id
	}
	rt := newFakeRuntime(t, bad...)
	s := serverWithPool(t, rt, accounts...)

	_, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.Error(t, err)
	assert.Len(t, rt.seen, maxAccountAttempts)
	assert.Equal(t, bad[:maxAccountAttempts], rt.seen)
}

func TestOpenStreamCapsPhysicalRuntimeSendsAcrossAuthRetries(t *testing.T) {
	accounts := []string{"a", "b", "c", "d", "e"}
	rt := newFakeRuntime(t)
	rt.refreshAccessToken = "refreshed"
	rt.badTokens["Bearer refreshed"] = true
	for _, id := range accounts {
		rt.unauthorizedTokens["Bearer "+id] = true
	}
	s := serverWithPool(t, rt, accounts...)

	_, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.Error(t, err)
	expected := []string{
		"Bearer a", "Bearer refreshed",
		"Bearer b", "Bearer refreshed",
		"Bearer c", "Bearer refreshed",
		"Bearer d", "Bearer refreshed",
	}
	assert.Equal(t, expected, rt.seen, "post-refresh sends must consume the same physical-send budget")
	requireSingleConversationID(t, rt.sentConversationIDs)
}

func TestOpenStreamRevalidatesLeaseBeforeAuthRetry(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.unauthorizedTokens["Bearer acc"] = true
	rt.refreshAccessToken = "refreshed"
	s := serverWithPool(t, rt, "acc")
	mutated := make(chan error, 1)
	rt.refreshHook = func() {
		mutated <- discardChanged(s.accounts.SetDisabledChanged("acc", true))
	}

	_, err := s.openStream(context.Background(), &kiroRequest{}, nil)
	require.Error(t, err)
	require.NoError(t, <-mutated)
	var he *kiroHTTPError
	require.ErrorAs(t, err, &he)
	assert.Equal(t, http.StatusUnauthorized, he.Status, "the last physical response should be preserved")
	assert.Equal(t, []string{"Bearer acc"}, rt.seen, "disabled lease must not issue the post-refresh request")
}

func TestOpenStreamRepicksRevisionChangedBeforeFirstSend(t *testing.T) {
	for _, profileKnown := range []bool{true, false} {
		name := "send token refresh"
		if !profileKnown {
			name = "profile token refresh"
		}
		t.Run(name, func(t *testing.T) {
			rt := newFakeRuntime(t)
			rt.refreshAccessToken = "stale-refresh-result"
			rt.bodies["Bearer replacement"] = contentFrame("hi")
			s := serverWithPool(t, rt, "acc")

			stale, ok := s.accounts.Get("acc")
			require.True(t, ok)
			stale.AccessToken = ""
			stale.ExpiresAt = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
			if !profileKnown {
				stale.ProfileArn = ""
			}
			require.NoError(t, s.accounts.ReplaceCredentials("acc", &stale))

			replaced := make(chan error, 1)
			rt.refreshHook = func() {
				fresh, ok := s.accounts.Get("acc")
				if !ok {
					replaced <- errNoAccount
					return
				}
				fresh.AccessToken = "replacement"
				fresh.ExpiresAt = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
				fresh.ProfileArn = "arn:replacement"
				replaced <- s.accounts.ReplaceCredentials("acc", &fresh)
			}

			stream, err := s.openStream(context.Background(), &kiroRequest{}, nil)
			require.NoError(t, err)
			require.NotNil(t, stream)
			stream.Close()
			require.NoError(t, <-replaced)
			assert.Equal(t, []string{"Bearer replacement"}, rt.seen,
				"stale refresh must not consume the replacement account or issue runtime traffic")
		})
	}
}

func TestOpenStreamRevalidatesLeaseAfterModelLookup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, *Server)
	}{
		{name: "disable", mutate: func(t *testing.T, s *Server) {
			require.NoError(t, discardChanged(s.accounts.SetDisabledChanged("acc", true)))
		}},
		{name: "remove", mutate: func(t *testing.T, s *Server) {
			require.NoError(t, s.accounts.Remove("acc"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := newFakeRuntime(t)
			rt.modelsFor["Bearer acc"] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
			started := make(chan struct{})
			release := make(chan struct{})
			rt.modelsHook = func(string) {
				close(started)
				<-release
			}
			s := serverWithPool(t, rt, "acc")
			errCh := make(chan error, 1)
			go func() {
				_, err := s.openStream(context.Background(), &kiroRequest{}, msgAreq("gpt-4o"))
				errCh <- err
			}()
			<-started
			tc.mutate(t, s)
			close(release)
			require.Error(t, <-errCh)
			assert.Empty(t, rt.sendTokens, "stale lease must not reach runtime")
		})
	}
}

func TestOpenStreamRepicksWhenBaseEntersOverageBeforeSend(t *testing.T) {
	rt := newFakeRuntime(t)
	for _, id := range []string{"base", "overage"} {
		rt.modelsFor["Bearer "+id] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
	}
	s := serverWithPool(t, rt, "overage", "base")
	require.True(t, applyFreshUsage(t, s.selector, "overage", testOverageUsage(), usageObservationAuthoritative))
	require.True(t, applyFreshUsage(t, s.selector, "base", testBaseUsage(), usageObservationAuthoritative))

	mutated := make(chan bool, 1)
	var once sync.Once
	rt.modelsHook = func(token string) {
		if token != "Bearer base" {
			return
		}
		once.Do(func() {
			_, stamp, ok := s.selector.usageTarget("base")
			mutated <- ok && s.selector.applyUsage(stamp, testOverageUsage(), usageObservationAuthoritative)
		})
	}

	stream, err := s.openStream(context.Background(), &kiroRequest{}, msgAreq("gpt-5.6-sol"))
	require.NoError(t, err)
	require.NotNil(t, stream)
	stream.Close()
	assert.True(t, <-mutated)
	assert.Equal(t, []string{"Bearer overage"}, rt.sendTokens,
		"the stale base lease must be repicked before runtime traffic")
}

func TestOpenStreamRepicksWhenDifferentAccountBecomesBaseBeforeSend(t *testing.T) {
	rt := newFakeRuntime(t)
	for _, id := range []string{"selected", "recovered"} {
		rt.modelsFor["Bearer "+id] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
	}
	s := serverWithPool(t, rt, "selected", "recovered")
	for _, id := range []string{"selected", "recovered"} {
		require.True(t, applyFreshUsage(t, s.selector, id, testOverageUsage(), usageObservationAuthoritative))
	}

	mutated := make(chan bool, 1)
	var once sync.Once
	rt.modelsHook = func(token string) {
		if token != "Bearer selected" {
			return
		}
		once.Do(func() {
			_, stamp, ok := s.selector.usageTarget("recovered")
			mutated <- ok && s.selector.applyUsage(stamp, testBaseUsage(), usageObservationAuthoritative)
		})
	}

	stream, err := s.openStream(context.Background(), &kiroRequest{}, msgAreq("gpt-5.6-sol"))
	require.NoError(t, err)
	require.NotNil(t, stream)
	stream.Close()
	assert.True(t, <-mutated)
	assert.Equal(t, []string{"Bearer recovered"}, rt.sendTokens,
		"a ready Base account must supersede the previously selected Overage lease")
}

func TestOpenStreamRequeuedOverageRemainsFallbackAfterPreferredModelSkip(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.modelsFor["Bearer selected"] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
	rt.modelsFor["Bearer preferred"] = []kiroModelInfo{{ModelID: "claude-opus-4.8"}}
	s := serverWithPool(t, rt, "selected", "preferred")
	for _, id := range []string{"selected", "preferred"} {
		require.True(t, applyFreshUsage(t, s.selector, id, testOverageUsage(), usageObservationAuthoritative))
	}

	mutated := make(chan bool, 1)
	var once sync.Once
	rt.modelsHook = func(token string) {
		if token != "Bearer selected" {
			return
		}
		once.Do(func() {
			_, stamp, ok := s.selector.usageTarget("preferred")
			mutated <- ok && s.selector.applyUsage(stamp, testBaseUsage(), usageObservationAuthoritative)
		})
	}

	stream, err := s.openStream(context.Background(), &kiroRequest{}, msgAreq("gpt-5.6-sol"))
	require.NoError(t, err)
	require.NotNil(t, stream)
	stream.Close()
	assert.True(t, <-mutated)
	assert.Equal(t, []string{"Bearer selected"}, rt.sendTokens,
		"the unsent Overage lease must remain available after the preferred account is model-skipped")
}

func TestOpenStreamSoftSupersessionCapAvoidsLivelock(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.modelsFor["Bearer selected"] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
	s := serverWithPool(t, rt, "selected")
	require.True(t, applyFreshUsage(t, s.selector, "selected", testOverageUsage(), usageObservationAuthoritative))

	candidate := 0
	rt.modelsHook = func(token string) {
		if token == "Bearer selected" {
			id := fmt.Sprintf("preferred-%d", candidate)
			candidate++
			rt.modelsFor["Bearer "+id] = []kiroModelInfo{{ModelID: "claude-opus-4.8"}}
			_ = s.accounts.Add(&StoredAccount{
				ID: id, AccessToken: id, ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				ProfileArn: "arn:" + id, OverageEnabled: true, CreatedAt: fmt.Sprintf("%03d", candidate),
			})
			return
		}
		if strings.HasPrefix(token, "Bearer preferred-") {
			s.invalidateModels("selected")
		}
	}

	stream, err := s.openStream(context.Background(), &kiroRequest{}, msgAreq("gpt-5.6-sol"))
	require.NoError(t, err)
	require.NotNil(t, stream)
	stream.Close()
	assert.Equal(t, maxPreSendLeaseRefreshes+1, candidate)
	assert.Equal(t, []string{"Bearer selected"}, rt.sendTokens,
		"a hard-valid Overage lease may send once the soft-supersession churn cap is reached")
}

func TestOpenStreamRepicksFallbackLeaseAfterCooldownExpires(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.modelsFor["Bearer acc"] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
	s := serverWithPool(t, rt, "acc")

	// Put the sole account in cooldown so pick returns it as the availability
	// fallback, then expire that cooldown while model preparation is in flight.
	initial := requireLease(t, s.selector.pickFor(map[string]bool{}, ""))
	s.selector.recordFailure(initial)
	rt.modelsHook = func(string) {
		s.selector.mu.Lock()
		s.selector.states["acc"].cooldownUntil = time.Now().Add(-time.Second)
		s.selector.mu.Unlock()
	}

	stream, err := s.openStream(context.Background(), &kiroRequest{}, msgAreq("gpt-5.6-sol"))
	require.NoError(t, err)
	require.NotNil(t, stream)
	stream.Close()
	assert.Equal(t, []string{"Bearer acc"}, rt.sendTokens)
}

// TestOpenStreamInvalidModelFailsOver: a stale cached list that causes an
// INVALID_MODEL_ID is invalidated and the request fails over to a good account.
func TestOpenStreamInvalidModelFailsOver(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.modelsFor["Bearer stale"] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
	rt.modelsFor["Bearer good"] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
	rt.invalidModel["Bearer stale"] = true
	rt.bodies["Bearer good"] = contentFrame("hi")
	s := serverWithPool(t, rt, "stale", "good")

	stream, err := s.openStream(context.Background(), &kiroRequest{}, msgAreq("gpt-5.6-sol"))
	require.NoError(t, err, "INVALID_MODEL_ID should fail over to the good account")
	require.NotNil(t, stream)
	stream.Close()

	assert.Contains(t, rt.sendTokens, "Bearer stale")
	assert.Contains(t, rt.sendTokens, "Bearer good")
	requireSingleConversationID(t, rt.sentConversationIDs)
	s.modelsMu.Lock()
	_, present := s.modelsCache["stale"]
	s.modelsMu.Unlock()
	assert.False(t, present, "stale model cache should be invalidated after INVALID_MODEL_ID")
}

// TestOpenStreamColdCacheFallsBackToMapModel: when an account's model list can't
// be fetched, the static mapModel guess is sent so a transient failure can't
// regress behavior.
func TestOpenStreamColdCacheFallsBackToMapModel(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.modelsError["Bearer a"] = true
	s := serverWithPool(t, rt, "a")

	stream, err := s.openStream(context.Background(), &kiroRequest{}, msgAreq("claude-opus-4-8-20260101"))
	require.NoError(t, err)
	require.NotNil(t, stream)
	stream.Close()

	require.Len(t, rt.sentModels, 1)
	assert.Equal(t, "claude-opus-4.8", rt.sentModels[0], "dated name maps to claude-opus-4.8 via the static fallback")
}

// TestOpenStreamColdCacheSendsKiroIdAsNamed: with no list at all, a Kiro id
// the client named is sent as is. It used to collapse into "auto", which the
// runtime rejects on both channels.
func TestOpenStreamColdCacheSendsKiroIdAsNamed(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.modelsError["Bearer a"] = true
	s := serverWithPool(t, rt, "a")

	stream, err := s.openStream(context.Background(), &kiroRequest{}, msgAreq("gpt-6-luna"))
	require.NoError(t, err)
	require.NotNil(t, stream)
	stream.Close()

	require.Len(t, rt.sentModels, 1)
	assert.Equal(t, "gpt-6-luna", rt.sentModels[0])
}

// TestOpenStreamColdCacheRefusesAuto: "auto" names no model without a list,
// so nothing is sent.
func TestOpenStreamColdCacheRefusesAuto(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.modelsError["Bearer a"] = true
	s := serverWithPool(t, rt, "a")

	_, err := s.openStream(context.Background(), &kiroRequest{}, msgAreq("auto"))
	require.ErrorIs(t, err, errModelListUnavailable)
	assert.Empty(t, rt.sentModels, "auto must not be sent")
}

// TestOpenStreamAutoMovesOnToAnAccountWithAList: an account whose list is
// unavailable does not end the search for "auto".
func TestOpenStreamAutoMovesOnToAnAccountWithAList(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.modelsError["Bearer a"] = true
	rt.modelsFor["Bearer b"] = []kiroModelInfo{{ModelID: "gpt-6-luna", Default: true}}
	s := serverWithPool(t, rt, "a", "b")

	stream, err := s.openStream(context.Background(), &kiroRequest{}, msgAreq("auto"))
	require.NoError(t, err)
	require.NotNil(t, stream)
	stream.Close()

	assert.Equal(t, []string{"gpt-6-luna"}, rt.sentModels)
	assert.Equal(t, []string{"Bearer b"}, rt.sendTokens)
}

// TestOpenStreamStaleListOutlivesAFailedRefresh: when the refresh of an
// account's model list fails, its last good list, however old, still resolves
// the model. An INVALID_MODEL_ID rejection drops that list for good.
func TestOpenStreamStaleListOutlivesAFailedRefresh(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.modelsFor["Bearer a"] = []kiroModelInfo{{ModelID: "gpt-6-luna", Default: true}}
	s := serverWithPool(t, rt, "a")

	stream, err := s.openStream(context.Background(), &kiroRequest{}, msgAreq("auto"))
	require.NoError(t, err)
	require.NotNil(t, stream)
	stream.Close()

	// Let the cached list expire, then make the refresh fail.
	s.modelsMu.Lock()
	entry := s.modelsCache["a"]
	entry.fetched = time.Now().Add(-2 * modelsCacheTTL)
	s.modelsCache["a"] = entry
	s.modelsMu.Unlock()
	rt.modelsError["Bearer a"] = true

	stream, err = s.openStream(context.Background(), &kiroRequest{}, msgAreq("auto"))
	require.NoError(t, err, "the last good list resolves the model")
	require.NotNil(t, stream)
	stream.Close()
	assert.Equal(t, []string{"gpt-6-luna", "gpt-6-luna"}, rt.sentModels)

	// An INVALID_MODEL_ID rejection drops that stale list for good: the
	// rejection surfaces, and a later "auto" has nothing left to resolve to.
	rt.invalidModel["Bearer a"] = true
	_, err = s.openStream(context.Background(), &kiroRequest{}, msgAreq("auto"))
	require.Error(t, err)
	var rejected *kiroHTTPError
	require.ErrorAs(t, err, &rejected)
	assert.Equal(t, "INVALID_MODEL_ID", rejected.reason())

	_, err = s.openStream(context.Background(), &kiroRequest{}, msgAreq("auto"))
	require.ErrorIs(t, err, errModelListUnavailable)
	assert.Len(t, rt.sentModels, 3, "the rejected list is not reused")
}

// TestMessagesModelListUnavailableReturns503: with no model list anywhere and
// "auto" requested, the client gets a retryable 503 instead of a 400 for a
// model the service invented.
func TestMessagesModelListUnavailableReturns503(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.modelsError["Bearer a"] = true
	s := serverWithPool(t, rt, "a")

	body := `{"model":"auto","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Contains(t, rec.Body.String(), `"type":"api_error"`)
	assert.Empty(t, rt.sentModels, "nothing is sent without a resolvable model")
}

// ---------------------------------------------------------------------------
// Quota-classification regressions: a healthy account must not be starved by
// usage-shape or usage-fetch problems while another account is depleted.
// ---------------------------------------------------------------------------

// quotaUsageBody returns a GetUsageLimits body with the plan balance spent and
// bonus credits left, mirroring accounts whose runtime keeps serving on bonus.
func quotaUsageBody(bonusLeft, addOnLeft float64) string {
	body := map[string]any{
		"nextDateReset": 1785542400.0,
		"usageBreakdownList": []map[string]any{{
			"resourceType": "CREDIT", "displayName": "Credit", "unit": "CREDIT",
			"currentUsage": 100, "usageLimit": 100,
		}},
	}
	if bonusLeft > 0 {
		body["usageBreakdownList"].([]map[string]any)[0]["bonuses"] = []map[string]any{
			{"name": "promo", "currentUsage": 0, "usageLimit": bonusLeft},
		}
	}
	if addOnLeft > 0 {
		body["usageBreakdownList"].([]map[string]any)[0]["addOnMetadata"] = map[string]any{
			"addOns": 1, "addOnTotalUsage": 0, "addOnTotalLimit": addOnLeft,
		}
	}
	return string(jsonMustMarshal(body))
}

func jsonMustMarshal(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}

// quotaTestUpstream backs a two-account pool ["a","b"] with a scripted
// upstream: claude-sonnet-5 for everyone, runtime behavior and GetUsageLimits
// per token. sends records runtime Send Authorization headers in arrival order.
func quotaTestUpstream(t *testing.T,
	usage func(w http.ResponseWriter, tok string),
	runtime func(w http.ResponseWriter, tok string),
) (s *Server, rt *fakeRuntime, sends func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	rt = newFakeRuntime(t)
	rt.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("Authorization")
		if r.URL.Path == "/getUsageLimits" {
			if usage != nil {
				usage(w, tok)
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"usage down"}`))
			return
		}
		if requestTarget(r) == "KiroControlPlaneBearerService.ListAvailableModels" {
			writeJSON(w, http.StatusOK, map[string]any{"models": []kiroModelInfo{{ModelID: "claude-sonnet-5"}}})
			return
		}
		mu.Lock()
		seen = append(seen, tok)
		mu.Unlock()
		if runtime != nil {
			runtime(w, tok)
			return
		}
		_, _ = w.Write(contentFrame("ok"))
	}))
	t.Cleanup(rt.srv.Close)
	s = serverWithPool(t, rt, "a", "b")
	return s, rt, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func quotaSend(t *testing.T, h http.Handler, session string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
		`{"model":"claude-sonnet-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set(claudeCodeSessionIDHeader, session)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// writeRawUsage writes a raw GetUsageLimits JSON body.
func writeRawUsage(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

// TestMessagesBonusOnlyAccountTakesOverAfterDepletion: "a" truly exhausts
// (HTTP 402) while strict no-overage "b" is bonus-only — plan spent, runtime
// still serving. Before the fix, b's usage verified as remaining=0, the pool
// looked exhausted, and same-session retries kept returning 402 forever.
func TestMessagesBonusOnlyAccountTakesOverAfterDepletion(t *testing.T) {
	s, _, sends := quotaTestUpstream(t,
		func(w http.ResponseWriter, tok string) {
			if tok == "Bearer b" {
				writeRawUsage(w, quotaUsageBody(50, 0))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"unexpected usage probe"}`))
		},
		func(w http.ResponseWriter, tok string) {
			if tok == "Bearer a" {
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = w.Write([]byte(`{"message":"quota exceeded"}`))
				return
			}
			_, _ = w.Write(contentFrame("ok"))
		})
	require.NoError(t, discardChanged(s.accounts.SetOverageEnabledChanged("b", false)))
	require.True(t, applyFreshUsage(t, s.selector, "a", testBaseUsage(), usageObservationAuthoritative))

	h := s.Handler()
	code, body := quotaSend(t, h, "quota-regression")
	require.Equal(t, http.StatusOK, code, body)
	code, body = quotaSend(t, h, "quota-regression")
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, []string{"Bearer a", "Bearer b", "Bearer b"}, sends(),
		"first request fails over from a to bonus-only b; retries stay on b")
}

// TestMessagesBonusOnlySurvivesUsageReconcile: an overage-enabled account
// observed healthy at base keeps routing when a later authoritative reconcile
// sees the plan spent but bonus credits left.
func TestMessagesBonusOnlySurvivesUsageReconcile(t *testing.T) {
	s, _, _ := quotaTestUpstream(t,
		func(w http.ResponseWriter, tok string) {
			if tok == "Bearer b" {
				writeRawUsage(w, quotaUsageBody(50, 0))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"unexpected usage probe"}`))
		},
		func(w http.ResponseWriter, tok string) {
			if tok == "Bearer a" {
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = w.Write([]byte(`{"message":"quota exceeded"}`))
				return
			}
			_, _ = w.Write(contentFrame("ok"))
		})
	// b was observed healthy at base before its plan ran out.
	require.True(t, applyFreshUsage(t, s.selector, "b", testBaseUsage(), usageObservationAuthoritative))

	h := s.Handler()
	code, body := quotaSend(t, h, "quota-reconcile")
	require.Equal(t, http.StatusOK, code, body)

	// Periodic reconcile observes b's new usage shape.
	_, err := s.refreshUsage(context.Background(), "b", usageObservationAuthoritative)
	require.NoError(t, err)
	assert.False(t, s.selector.isDepleted("b"),
		"bonus-only usage must not classify a runtime-healthy account as depleted")

	code, body = quotaSend(t, h, "quota-reconcile")
	require.Equal(t, http.StatusOK, code, body)
}

// TestMessagesUsageFetchFailureSkipsAccountWithoutMaskingUpstreamError: a
// strict account whose GetUsage fails is skipped for the request; the first
// request still surfaces the real upstream 402, and a retry reports the usage
// failure instead of a misleading pool-exhausted signal.
func TestMessagesUsageFetchFailureSkipsAccountWithoutMaskingUpstreamError(t *testing.T) {
	s, _, _ := quotaTestUpstream(t, nil, // usage: always 500 "usage down"
		func(w http.ResponseWriter, tok string) {
			if tok == "Bearer a" {
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = w.Write([]byte(`{"message":"quota exceeded"}`))
				return
			}
			_, _ = w.Write(contentFrame("ok"))
		})
	require.NoError(t, discardChanged(s.accounts.SetOverageEnabledChanged("b", false)))
	require.True(t, applyFreshUsage(t, s.selector, "a", testBaseUsage(), usageObservationAuthoritative))

	h := s.Handler()
	code, body := quotaSend(t, h, "usage-fetch-regression")
	require.Equal(t, http.StatusPaymentRequired, code, body)
	assert.Contains(t, body, "quota exceeded", "the real upstream failure must not be masked")

	code, body = quotaSend(t, h, "usage-fetch-regression")
	require.Equal(t, http.StatusBadGateway, code, body)
	assert.Contains(t, body, "usage down")
	assert.NotContains(t, body, "account pool quota exhausted",
		"an unverifiable account is not proof of an exhausted pool")
}

// TestMessagesSessionRecoversAfterInStreamQuotaError: a serviceQuotaExceededError
// after visible content cannot fail over (SSE already started) and is passed
// through as 402, but the depleted account is parked and the same session's
// next request routes to the healthy account.
func TestMessagesSessionRecoversAfterInStreamQuotaError(t *testing.T) {
	s, _, sends := quotaTestUpstream(t, nil,
		func(w http.ResponseWriter, tok string) {
			if tok == "Bearer a" {
				_, _ = w.Write(append(contentFrame("partial"),
					quotaErrorFrame("quota")...))
				return
			}
			_, _ = w.Write(contentFrame("ok"))
		})
	require.True(t, applyFreshUsage(t, s.selector, "a", testBaseUsage(), usageObservationAuthoritative))
	// keep "b" in the overage tier so the session's first pick is "a"
	require.True(t, applyFreshUsage(t, s.selector, "b", testOverageUsage(), usageObservationAuthoritative))

	h := s.Handler()
	code, body := quotaSend(t, h, "in-stream-quota")
	require.Equal(t, http.StatusPaymentRequired, code, body)
	assert.Contains(t, body, "ServiceQuotaExceededException")

	code, body = quotaSend(t, h, "in-stream-quota")
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, []string{"Bearer a", "Bearer b"}, sends(),
		"the same session must move off the depleted account on retry")
}
