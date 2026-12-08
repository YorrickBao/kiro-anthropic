package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// The GenerateAssistantResponse fallback, end to end through the Server. The
// accounts here are on the control arm of create_response_api, so their model
// requests take the operation kiro-cli leaves for such accounts.
// ---------------------------------------------------------------------------

// legacyEvent is one event frame of the fallback's AWS event stream.
func legacyEvent(eventType string, payload any) []byte {
	encoded, _ := json.Marshal(payload)
	headers := append(
		esStringHeader(":message-type", "event"),
		esStringHeader(":event-type", eventType)...,
	)
	return esFrame(headers, encoded)
}

// legacyException is the exception frame the runtime sends for an in-stream
// failure after a 200.
func legacyException(exceptionType, reason, message string) []byte {
	payload, _ := json.Marshal(map[string]string{"reason": reason, "message": message})
	headers := append(
		esStringHeader(":message-type", "exception"),
		esStringHeader(":exception-type", exceptionType)...,
	)
	return esFrame(headers, payload)
}

func legacyTextStream(text string) []byte {
	return concatFrames(
		legacyEvent("assistantResponseEvent", map[string]string{"content": text}),
		legacyEvent("metadataEvent", map[string]string{"stopReason": "END_TURN"}),
	)
}

func legacyPromptTooLongReply() scriptedRuntimeReply {
	return scriptedRuntimeReply{
		status: http.StatusBadRequest,
		body:   []byte(`{"__type":"com.amazon.kiro.runtimeservice#ValidationException","message":"Input is too long for requested model","reason":"PROMPT_TOO_LONG"}`),
	}
}

func legacySuccessReply() scriptedRuntimeReply {
	return scriptedRuntimeReply{status: http.StatusOK, body: legacyTextStream("ok")}
}

func messagesRequest(t *testing.T, s *Server, stream bool, body string) *httptest.ResponseRecorder {
	t.Helper()
	if stream {
		body = strings.TrimSuffix(body, "}") + `,"stream":true}`
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	return rec
}

func TestLegacyArmServesMessages(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.bodies["Bearer a"] = legacyTextStream("legacy ok")
	s := serverWithPoolOnArm(t, rt, true, "a")
	body := `{"model":"claude-sonnet-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`

	rec := messagesRequest(t, s, false, body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var msg struct {
		Role       string `json:"role"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &msg))
	assert.Equal(t, "assistant", msg.Role)
	assert.Equal(t, "end_turn", msg.StopReason)
	require.Len(t, msg.Content, 1)
	assert.Equal(t, "legacy ok", msg.Content[0].Text)

	rec = messagesRequest(t, s, true, body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"text":"legacy ok","type":"text_delta"`)
	assert.Contains(t, rec.Body.String(), `"stop_reason":"end_turn"`)
	assert.True(t, strings.HasSuffix(strings.TrimSpace(rec.Body.String()), "event: message_stop\ndata: {\"type\":\"message_stop\"}"), rec.Body.String())

	assert.Equal(t, []string{"KiroRuntimeService.GenerateAssistantResponse", "KiroRuntimeService.GenerateAssistantResponse"}, rt.modelTargets)
}

func TestLegacyArmToolUseRoundTrip(t *testing.T) {
	var mu sync.Mutex
	var requests []kiroRequest
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch requestTarget(r) {
		case "KiroControlPlaneBearerService.ListAvailableModels":
			writeJSON(w, http.StatusOK, map[string]any{"models": []kiroModelInfo{{ModelID: "claude-sonnet-5"}}})
		case "KiroRuntimeService.GenerateAssistantResponse":
			req, err := decodeModelRequest(r)
			if err != nil {
				t.Errorf("decode request: %v", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			mu.Lock()
			requests = append(requests, *req)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
			if um := req.ConversationState.CurrentMessage.UserInputMessage; um != nil && um.UserInputMessageContext != nil && len(um.UserInputMessageContext.ToolResults) > 0 {
				_, _ = w.Write(legacyTextStream("18C and rainy"))
				return
			}
			_, _ = w.Write(concatFrames(
				legacyEvent("toolUseEvent", map[string]any{"toolUseId": "toolu_1", "name": "get_weather", "input": map[string]string{"city": "Paris"}}),
				legacyEvent("toolUseEvent", map[string]any{"toolUseId": "toolu_1", "stop": true}),
				legacyEvent("metadataEvent", map[string]string{"stopReason": "TOOL_USE"}),
			))
		default:
			t.Errorf("unexpected upstream call %s", requestTarget(r))
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)
	s := serverWithPoolOnArm(t, &fakeRuntime{srv: upstream}, true, "a")
	const tools = `"tools":[{"name":"get_weather","description":"Weather by city","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}],`

	rec := messagesRequest(t, s, true, `{"model":"claude-sonnet-5","max_tokens":256,`+tools+`"messages":[{"role":"user","content":"Weather in Paris?"}]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"content_block":{"id":"toolu_1","input":{},"name":"get_weather","type":"tool_use"}`)
	assert.Contains(t, rec.Body.String(), `"partial_json":"{\"city\":\"Paris\"}"`)
	assert.Contains(t, rec.Body.String(), `"stop_reason":"tool_use"`)

	rec = messagesRequest(t, s, false, `{"model":"claude-sonnet-5","max_tokens":256,`+tools+`"messages":[
		{"role":"user","content":"Weather in Paris?"},
		{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"Paris"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"18C and rainy"}]}]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"text":"18C and rainy"`)
	assert.Contains(t, rec.Body.String(), `"stop_reason":"end_turn"`)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, requests, 2)
	results := requests[1].ConversationState.CurrentMessage.UserInputMessage.UserInputMessageContext.ToolResults
	require.Len(t, results, 1)
	assert.Equal(t, "toolu_1", results[0].ToolUseID)
}

// TestLegacyArmFailsOverOnFirstFrameException: an error arriving before any
// content was committed to the client moves the request to another account.
func TestLegacyArmFailsOverOnFirstFrameException(t *testing.T) {
	rt := newFakeRuntime(t)
	rt.bodies["Bearer bad"] = legacyException("InternalServerException", "", "late failure")
	rt.bodies["Bearer good"] = legacyTextStream("hi")
	s := serverWithPoolOnArm(t, rt, true, "bad", "good")

	rec := messagesRequest(t, s, false, `{"model":"claude-sonnet-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"text":"hi"`)
	assert.Contains(t, rt.seen, "Bearer bad", "tried the failing account")
	assert.Contains(t, rt.seen, "Bearer good", "then the healthy one")
	assert.Equal(t, []string{"KiroRuntimeService.GenerateAssistantResponse", "KiroRuntimeService.GenerateAssistantResponse"}, rt.modelTargets)
}

func TestLegacyArmLateEventPreservesErrorMapping(t *testing.T) {
	cases := []struct {
		name    string
		frame   []byte
		status  int
		errType string
	}{
		{"quota", legacyEvent("serviceQuotaExceededError", map[string]string{"message": "credit exhausted"}), http.StatusPaymentRequired, "api_error"},
		{"validation", legacyException("ValidationException", "INVALID_REQUEST", "bad request"), http.StatusBadRequest, "invalid_request_error"},
		{"throttle", legacyEvent("throttlingError", map[string]string{"message": "slow down"}), http.StatusTooManyRequests, "rate_limit_error"},
		{"upstream", legacyException("InternalServerException", "", "failed"), http.StatusBadGateway, "api_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := newFakeRuntime(t)
			rt.bodies["Bearer acc"] = concatFrames(legacyEvent("assistantResponseEvent", map[string]string{"content": "partial"}), tc.frame)
			s := serverWithPoolOnArm(t, rt, true, "acc")

			rec := messagesRequest(t, s, false, `{"model":"claude-sonnet-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)

			assert.Equal(t, tc.status, rec.Code, rec.Body.String())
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

// TestLegacyArmPromptTooLongRebuildKeepsModelAndMaxTokens guards the per-account
// rebuild on the fallback: after a PROMPT_TOO_LONG trim, the retry still carries
// the resolved modelId and the clamped max_tokens the schema allows.
func TestLegacyArmPromptTooLongRebuildKeepsModelAndMaxTokens(t *testing.T) {
	runtime := newScriptedPromptRuntime(t, func(call int, _ *kiroRequest, _ *http.Request) scriptedRuntimeReply {
		if call == 1 {
			return legacyPromptTooLongReply()
		}
		return legacySuccessReply()
	})
	s := serverWithPoolOnArm(t, runtime.fake, true, "a", "b")
	areq := &anthropicRequest{Model: "claude-opus-4.8", MaxTokens: 4096, Messages: []anthropicMessage{
		{Role: "user", Content: json.RawMessage(`"one"`)},
		{Role: "assistant", Content: json.RawMessage(`"two"`)},
		{Role: "user", Content: json.RawMessage(`"three"`)},
		{Role: "assistant", Content: json.RawMessage(`"four"`)},
		{Role: "user", Content: json.RawMessage(`"five"`)},
	}}

	stream, err := s.openStream(context.Background(), buildPromptRetryRequest(t, s, areq), areq)
	require.NoError(t, err)
	require.NoError(t, stream.Close())

	requests, tokens := runtime.snapshot()
	require.Len(t, requests, 2, "prompt-too-long then success")
	assertSingleRequestConversationID(t, requests)
	assertSingleAccount(t, tokens)
	assert.Equal(t, []int{4, 2}, historyLengths(requests), "the oldest turn was trimmed")
	for i, r := range requests {
		assert.Equal(t, "claude-opus-4.8", r.ConversationState.CurrentMessage.UserInputMessage.ModelID, "send %d", i)
		// JSON round-trip makes numbers float64.
		assert.Equal(t, float64(4096), r.AdditionalModelRequestFields["max_tokens"], "send %d keeps the clamped max_tokens", i)
	}
}

func TestLegacyArmRecoversFirstFrameErrors(t *testing.T) {
	cases := []struct {
		name     string
		areq     *anthropicRequest
		first    []byte
		lengths  []int
		reasoned []bool
	}{
		{"prompt too long", requestWithPlainTurns(1), legacyException("ValidationException", "PROMPT_TOO_LONG", "too long"), []int{2, 0}, []bool{false, false}},
		{"thinking signature", reasoningRequest(), legacyException("ValidationException", "THINKING_SIGNATURE_INVALID", "bad signature"), []int{4, 4}, []bool{true, false}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runtime := newScriptedPromptRuntime(t, func(call int, _ *kiroRequest, _ *http.Request) scriptedRuntimeReply {
				if call == 1 {
					return scriptedRuntimeReply{status: http.StatusOK, body: tc.first}
				}
				return legacySuccessReply()
			})
			s := serverWithPoolOnArm(t, runtime.fake, true, "a", "b")

			stream, err := s.openStream(context.Background(), buildPromptRetryRequest(t, s, tc.areq), tc.areq)
			require.NoError(t, err)
			require.NoError(t, stream.Close())

			requests, tokens := runtime.snapshot()
			require.Len(t, requests, 2)
			assertSingleRequestConversationID(t, requests)
			assertSingleAccount(t, tokens)
			assert.Equal(t, tc.lengths, historyLengths(requests))
			for i, r := range requests {
				assert.Equal(t, tc.reasoned[i], requestHasReasoning(r), "send %d", i)
			}
		})
	}
}
