package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The runtime scopes its prompt cache by conversation, so a client that names
// its conversation must land on one account and one Kiro conversation, on
// whichever endpoint it arrives, and must give the conversation back when the
// request ends.

func TestRequestSessionIDPrefersTheMostSpecificHeader(t *testing.T) {
	value := func(i int) string { return "session-" + strconv.Itoa(i) }
	newRequest := func(headers map[string]string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		for name, v := range headers {
			req.Header.Set(name, v)
		}
		return req
	}

	t.Run("the first header present wins", func(t *testing.T) {
		for i := range sessionHeaders {
			headers := map[string]string{}
			for j, name := range sessionHeaders[i:] {
				headers[name] = value(i + j)
			}
			assert.Equal(t, value(i), requestSessionID(newRequest(headers)),
				"%s wins over every header after it", sessionHeaders[i])
		}
	})

	t.Run("blank and oversized values are skipped", func(t *testing.T) {
		headers := map[string]string{
			sessionHeaders[0]: "   ",
			sessionHeaders[1]: strings.Repeat("s", maxSessionIDBytes+1),
			sessionHeaders[2]: "third",
		}
		assert.Equal(t, "third", requestSessionID(newRequest(headers)))
	})

	t.Run("trimmed to the value the client meant", func(t *testing.T) {
		assert.Equal(t, "ses_1", requestSessionID(newRequest(map[string]string{"X-Session-Id": "  ses_1  "})))
	})

	t.Run("none", func(t *testing.T) {
		assert.Empty(t, requestSessionID(newRequest(nil)))
	})
}

// sessionPool is a three-account pool where every account serves the model:
// without a session, three requests land on three accounts.
func sessionPool(t *testing.T) (*Server, *fakeRuntime) {
	t.Helper()
	rt := newFakeRuntime(t)
	for _, id := range []string{"a", "b", "c"} {
		rt.modelsFor["Bearer "+id] = []kiroModelInfo{{ModelID: "gpt-5.6-sol"}}
	}
	return serverWithPool(t, rt, "a", "b", "c"), rt
}

// assertOneConversation checks that the requests of one session all reached
// the runtime, stayed on one account and kept one conversation.
func assertOneConversation(t *testing.T, rt *fakeRuntime) {
	t.Helper()
	require.GreaterOrEqual(t, len(rt.sendTokens), 2, "the requests reached the runtime")
	require.Len(t, rt.sentConversationIDs, len(rt.sendTokens))
	for _, token := range rt.sendTokens[1:] {
		assert.Equal(t, rt.sendTokens[0], token, "the session stays on one account")
	}
	requireSingleConversationID(t, rt.sentConversationIDs)
}

// assertConversationsReleased sweeps the registry past its TTL: nothing may
// be left, since an entry still pinned by a finished request is not removed.
func assertConversationsReleased(t *testing.T, s *Server) {
	t.Helper()
	s.conversations.Sweep(time.Now().Add(2 * defaultConversationTTL))
	s.conversations.mu.Lock()
	defer s.conversations.mu.Unlock()
	assert.Empty(t, s.conversations.entries, "a finished request must release its conversation")
}

func TestMessagesSessionAffinityFromOtherClients(t *testing.T) {
	const body = `{"model":"gpt-5.6-sol","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	for _, name := range sessionHeaders {
		t.Run(name, func(t *testing.T) {
			s, rt := sessionPool(t)
			for range 3 {
				req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
				req.Header.Set(name, "ses_family")
				rec := httptest.NewRecorder()
				s.Handler().ServeHTTP(rec, req)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			}
			assertOneConversation(t, rt)
			assertConversationsReleased(t, s)
		})
	}
}

// responsesSend posts one request and returns the recorder. header is an
// optional "name=value" session header, cacheKey an optional prompt_cache_key,
// and extra any further body fields.
func responsesSend(t *testing.T, s *Server, header, cacheKey string, extra map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]any{"model": "gpt-5.6-sol", "input": "hi"}
	for k, v := range extra {
		body[k] = v
	}
	if cacheKey != "" {
		body["prompt_cache_key"] = cacheKey
	}
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(raw)))
	if header != "" {
		name, value, _ := strings.Cut(header, "=")
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func responsesOK(t *testing.T, s *Server, header, cacheKey string, extra map[string]any) {
	t.Helper()
	rec := responsesSend(t, s, header, cacheKey, extra)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestResponsesSessionAffinity(t *testing.T) {
	t.Run("prompt_cache_key names the conversation", func(t *testing.T) {
		s, rt := sessionPool(t)
		for range 3 {
			responsesOK(t, s, "", "7f3a9c1e-thread", nil)
		}
		assertOneConversation(t, rt)
		assertConversationsReleased(t, s)
	})

	for _, header := range []string{"x-session-id=omp", "session-id=codex"} {
		t.Run(header, func(t *testing.T) {
			s, rt := sessionPool(t)
			for range 3 {
				responsesOK(t, s, header, "", nil)
			}
			assertOneConversation(t, rt)
			assertConversationsReleased(t, s)
		})
	}

	t.Run("a stream keeps the conversation too", func(t *testing.T) {
		s, rt := sessionPool(t)
		for range 2 {
			responsesOK(t, s, "", "streamed", map[string]any{"stream": true})
		}
		assertOneConversation(t, rt)
		assertConversationsReleased(t, s)
	})

	t.Run("a blank session header falls back to the body", func(t *testing.T) {
		s, rt := sessionPool(t)
		for range 2 {
			responsesOK(t, s, "x-session-id=   ", "from-body", nil)
		}
		assertOneConversation(t, rt)
		assertConversationsReleased(t, s)
	})

	t.Run("the header wins over the body", func(t *testing.T) {
		s, rt := sessionPool(t)
		responsesOK(t, s, "session-id=root", "thread-in-body", nil)
		responsesOK(t, s, "session-id=root", "", nil)
		// A request that only names the body's conversation is another one.
		responsesOK(t, s, "", "thread-in-body", nil)
		require.Len(t, rt.sentConversationIDs, 3)
		assert.Equal(t, rt.sentConversationIDs[0], rt.sentConversationIDs[1])
		assert.NotEqual(t, rt.sentConversationIDs[0], rt.sentConversationIDs[2])
		assertConversationsReleased(t, s)
	})

	t.Run("a failing upstream gives the conversation back", func(t *testing.T) {
		s, rt := sessionPool(t)
		for _, id := range []string{"a", "b", "c"} {
			rt.bodies["Bearer "+id] = serverErrorFrame("down")
		}
		for range 2 {
			rec := responsesSend(t, s, "", "unlucky", nil)
			require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
		}
		assertConversationsReleased(t, s)
	})

	t.Run("an invalid request gives the conversation back", func(t *testing.T) {
		s, _ := sessionPool(t)
		responsesOK(t, s, "", "known", nil)
		rec := responsesSend(t, s, "", "known", map[string]any{
			"input": []map[string]any{{"type": "item_reference", "id": "x"}},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "unsupported type")
		assertConversationsReleased(t, s)
	})

	t.Run("without a session each request is its own conversation", func(t *testing.T) {
		s, rt := sessionPool(t)
		for range 3 {
			responsesOK(t, s, "", "  ", nil)
		}
		assert.Equal(t, []string{"Bearer a", "Bearer b", "Bearer c"}, rt.sendTokens)
		assert.Equal(t, 3, distinct(rt.sentConversationIDs))
		assertConversationsReleased(t, s)
	})

	t.Run("an oversized prompt_cache_key is no session", func(t *testing.T) {
		s, rt := sessionPool(t)
		for range 2 {
			responsesOK(t, s, "", strings.Repeat("k", maxSessionIDBytes+1), nil)
		}
		assert.Equal(t, []string{"Bearer a", "Bearer b"}, rt.sendTokens)
		assert.Equal(t, 2, distinct(rt.sentConversationIDs))
	})

	t.Run("a full registry answers 503", func(t *testing.T) {
		s, rt := sessionPool(t)
		s.conversations.maxEntries = 1
		_, release, err := s.conversations.Acquire("occupant")
		require.NoError(t, err)
		release()

		rec := responsesSend(t, s, "", "newcomer", nil)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"type":"api_error"`)
		assert.Contains(t, rec.Body.String(), "registry is full")
		assert.Empty(t, rt.seen, "nothing is sent upstream")
	})
}

// distinct counts the different values of a slice.
func distinct(values []string) int {
	seen := map[string]bool{}
	for _, v := range values {
		seen[v] = true
	}
	return len(seen)
}
