package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- shared model fixtures (reused by server_test.go) ---

// mirrors the real opus-4.8 additionalModelRequestFieldsSchema.
const testOpusSchema = `{"properties":{"output_config":{"properties":{"effort":{"enum":["low","medium","high","xhigh","max"]}}},"max_tokens":{"minimum":1024,"maximum":128000}}}`

const testReasoningSchema = `{"properties":{"reasoning":{"properties":{"effort":{"enum":["low","high"]}}}}}`

func testOpusModel() kiroModelInfo {
	m := kiroModelInfo{ModelID: "claude-opus-4.8", ModelName: "Claude Opus 4.8",
		AdditionalModelRequestFieldsSchema: json.RawMessage(testOpusSchema)}
	m.TokenLimits.MaxInputTokens = 1000000
	m.TokenLimits.MaxOutputTokens = 128000
	m.RateMultiplier = 1.5
	m.RateUnit = "credit"
	m.Description = "Most powerful model for complex tasks."
	m.Status = "ACTIVE"
	m.SupportedInputTypes = []string{"text", "image"}
	m.PromptCaching = &struct {
		SupportsPromptCaching             bool `json:"supportsPromptCaching"`
		MaximumCacheCheckpointsPerRequest int  `json:"maximumCacheCheckpointsPerRequest,omitempty"`
		MinimumTokensPerCacheCheckpoint   int  `json:"minimumTokensPerCacheCheckpoint,omitempty"`
	}{SupportsPromptCaching: true, MaximumCacheCheckpointsPerRequest: 2}
	return m
}

func testSonnet45Model() kiroModelInfo {
	m := kiroModelInfo{ModelID: "claude-sonnet-4.5", ModelName: "Claude Sonnet 4.5"}
	m.TokenLimits.MaxInputTokens = 200000
	m.TokenLimits.MaxOutputTokens = 64000
	return m
}

func TestModelEffort(t *testing.T) {
	ec, ok := testOpusModel().effort()
	require.True(t, ok)
	assert.Equal(t, "output_config", ec.SchemaPath)
	require.Len(t, ec.Levels, 5)
	assert.Equal(t, "low", ec.Levels[0])
	assert.Equal(t, "max", ec.max())

	_, ok = testSonnet45Model().effort()
	assert.False(t, ok, "sonnet-4.5 should not support effort")

	// "reasoning" schema path variant
	m := kiroModelInfo{AdditionalModelRequestFieldsSchema: json.RawMessage(testReasoningSchema)}
	ec, ok = m.effort()
	require.True(t, ok)
	assert.Equal(t, "reasoning", ec.SchemaPath)
	assert.Len(t, ec.Levels, 2)
}

func TestModelMaxTokensRange(t *testing.T) {
	lo, hi, ok := testOpusModel().maxTokensRange()
	require.True(t, ok)
	assert.Equal(t, 1024, lo)
	assert.Equal(t, 128000, hi)

	_, _, ok = testSonnet45Model().maxTokensRange()
	assert.False(t, ok, "sonnet-4.5 should have no max_tokens field")

	// max_tokens declared without an explicit maximum -> fall back to tokenLimits.
	m := kiroModelInfo{AdditionalModelRequestFieldsSchema: json.RawMessage(`{"properties":{"max_tokens":{}}}`)}
	m.TokenLimits.MaxOutputTokens = 8192
	lo, hi, ok = m.maxTokensRange()
	require.True(t, ok)
	assert.Equal(t, 1, lo)
	assert.Equal(t, 8192, hi)
}

func TestEffortConfigClamp(t *testing.T) {
	ec := effortConfig{Levels: []string{"low", "medium", "high", "max"}}
	assert.True(t, ec.has("max"))
	assert.False(t, ec.has("xhigh"))
	assert.Equal(t, "max", ec.max())
	assert.Equal(t, "low", ec.clamp("low"), "clamp(low) should stay low")
	assert.Equal(t, "max", ec.clamp("xhigh"), "clamp(xhigh) should top out at max")
	assert.Empty(t, (effortConfig{}).max(), "empty effortConfig.max() should be empty")
}

func TestParseKiroMessage(t *testing.T) {
	// assistant text
	ev := parseKiroMessage(&eventMessage{
		headers: map[string]string{":event-type": "assistantResponseEvent"},
		payload: []byte(`{"content":"hi"}`)})
	assert.Equal(t, evText, ev.Kind)
	assert.Equal(t, "hi", ev.Text)

	// tool use
	ev = parseKiroMessage(&eventMessage{
		headers: map[string]string{":event-type": "toolUseEvent"},
		payload: []byte(`{"toolUseId":"t1","name":"f","input":"{\"a\":1}","stop":true}`)})
	assert.Equal(t, evToolUse, ev.Kind)
	assert.Equal(t, "t1", ev.ToolUseID)
	assert.Equal(t, "f", ev.ToolName)
	assert.Equal(t, `{"a":1}`, ev.ToolInput)
	assert.True(t, ev.ToolStop)

	// metadata (terminal frame: authoritative stopReason)
	ev = parseKiroMessage(&eventMessage{
		headers: map[string]string{":event-type": "metadataEvent"},
		payload: []byte(`{"stopReason":"TOOL_USE","conversationId":"c1"}`)})
	assert.Equal(t, evMetadata, ev.Kind)
	assert.Equal(t, "TOOL_USE", ev.StopReason)

	// exception via message-type header
	ev = parseKiroMessage(&eventMessage{
		headers: map[string]string{":message-type": "exception", ":exception-type": "ThrottlingException"},
		payload: []byte(`{"message":"slow down"}`)})
	assert.Equal(t, evError, ev.Kind)
	assert.Equal(t, "ThrottlingException", ev.ErrKind)
	assert.Equal(t, "slow down", ev.ErrMsg)

	// unknown event -> other
	ev = parseKiroMessage(&eventMessage{
		headers: map[string]string{":event-type": "codeReferenceEvent"}, payload: []byte(`{}`)})
	assert.Equal(t, evOther, ev.Kind)
}

func TestRawToInputString(t *testing.T) {
	assert.Equal(t, "abc", rawToInputString(json.RawMessage(`"abc"`)))
	assert.Equal(t, `{"a":1}`, rawToInputString(json.RawMessage(`{"a":1}`)))
	assert.Equal(t, "", rawToInputString(nil))
}

func TestExtractMessageAndReason(t *testing.T) {
	msg, reason := extractMessageAndReason([]byte(`{"message":"x"}`))
	assert.Equal(t, "x", msg)
	assert.Empty(t, reason)

	msg, _ = extractMessageAndReason([]byte(`{"Message":"y"}`))
	assert.Equal(t, "y", msg)

	msg, _ = extractMessageAndReason([]byte(`plain`))
	assert.Equal(t, "plain", msg)

	msg, reason = extractMessageAndReason([]byte(`{"message":"bad sig","reason":"THINKING_SIGNATURE_INVALID"}`))
	assert.Equal(t, "bad sig", msg)
	assert.Equal(t, "THINKING_SIGNATURE_INVALID", reason)
}

func TestKiroHTTPErrorReason(t *testing.T) {
	e := &kiroHTTPError{Status: 400, Body: `{"message":"m","reason":"THINKING_SIGNATURE_INVALID"}`}
	assert.Equal(t, "THINKING_SIGNATURE_INVALID", e.reason())
	assert.Equal(t, "PROMPT_TOO_LONG", (&kiroHTTPError{
		Body:       `{"reason":"OTHER"}`,
		ReasonCode: "PROMPT_TOO_LONG",
	}).reason(), "explicit stream reason should take precedence")
	assert.Empty(t, (&kiroHTTPError{Body: "not json"}).reason(), "non-json reason should be empty")
}

func TestParseReasoningContentEvent(t *testing.T) {
	// text chunk
	ev := parseKiroMessage(&eventMessage{
		headers: map[string]string{":event-type": "reasoningContentEvent"},
		payload: []byte(`{"text":"let me think"}`)})
	assert.Equal(t, evReasoning, ev.Kind)
	assert.Equal(t, "let me think", ev.ReasoningText)
	assert.Empty(t, ev.ReasoningSignature)

	// signature-only frame
	ev = parseKiroMessage(&eventMessage{
		headers: map[string]string{":event-type": "reasoningContentEvent"},
		payload: []byte(`{"signature":"SIG=="}`)})
	assert.Equal(t, evReasoning, ev.Kind)
	assert.Empty(t, ev.ReasoningText)
	assert.Equal(t, "SIG==", ev.ReasoningSignature)
}

func TestMapStopReason(t *testing.T) {
	cases := map[string]string{
		"END_TURN":      "end_turn",
		"end_turn":      "end_turn", // case-insensitive
		"TOOL_USE":      "tool_use",
		"MAX_TOKENS":    "max_tokens",
		"STOP_SEQUENCE": "stop_sequence",
		"  tool_use  ":  "tool_use", // trimmed
		"":              "",
		"BOGUS":         "",
	}
	for in, want := range cases {
		assert.Equalf(t, want, mapStopReason(in), "mapStopReason(%q)", in)
	}
}

// --- ListAvailableModels: defaultModel flagging + defensive pagination ---

// fakeListCreds satisfies kiroCredentials for control-plane unit tests.
type fakeListCreds struct{ token, region, arn string }

func (f fakeListCreds) accessToken(context.Context) (string, error) { return f.token, nil }
func (f fakeListCreds) apiRegion() string                           { return f.region }
func (f fakeListCreds) profileArn(context.Context) (string, error)  { return f.arn, nil }
func (f fakeListCreds) machineID() string                           { return "" }
func (f fakeListCreds) refresh(context.Context) error               { return nil }

func TestListModelsFlagsBackendDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		require.NoError(t, json.Unmarshal(body, &req))
		if req["nextToken"] != nil {
			t.Errorf("single-page response must not be followed by a nextToken request: %v", req)
		}
		// defaultModel as the backend really sends it: an object (captured
		// wire shape, e.g. {"modelId":"auto"}).
		writeJSON(w, http.StatusOK, map[string]any{
			"models":       []map[string]any{{"modelId": "a-model"}, {"modelId": "b-model"}},
			"defaultModel": map[string]any{"modelId": "b-model"},
		})
	}))
	defer srv.Close()
	client := &http.Client{Transport: &rewriteTransport{host: srv.URL[7:], scheme: "http"}}

	models, err := (&KiroClient{client: client}).ListModels(context.Background(), fakeListCreds{token: "tok", region: "us-east-1"})
	require.NoError(t, err)
	require.Len(t, models, 2)
	assert.False(t, models[0].Default)
	assert.True(t, models[1].Default, "defaultModel must flag the matching entry")
}

func TestListModelsFollowsNextToken(t *testing.T) {
	var bodies []map[string]any
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		bodies = append(bodies, req)
		mu.Unlock()
		if req["nextToken"] == "page-2" {
			writeJSON(w, http.StatusOK, map[string]any{"models": []map[string]any{{"modelId": "c-model"}}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"models":       []map[string]any{{"modelId": "a-model"}, {"modelId": "b-model"}},
			"defaultModel": "c-model", // bare-string form must also resolve
			"nextToken":    "page-2",
		})
	}))
	defer srv.Close()
	client := &http.Client{Transport: &rewriteTransport{host: srv.URL[7:], scheme: "http"}}

	models, err := (&KiroClient{client: client}).ListModels(context.Background(), fakeListCreds{token: "tok", region: "us-east-1"})
	require.NoError(t, err)
	require.Len(t, models, 3)
	ids := []string{models[0].ModelID, models[1].ModelID, models[2].ModelID}
	assert.Equal(t, []string{"a-model", "b-model", "c-model"}, ids)
	assert.True(t, models[2].Default, "defaultModel on a later page must still be flagged")
	require.Len(t, bodies, 2)
	assert.Nil(t, bodies[0]["nextToken"])
	assert.Equal(t, "page-2", bodies[1]["nextToken"], "second page must carry the token")
	assert.Equal(t, "AI_EDITOR", bodies[1]["origin"])
}

// --- GetUsageLimits: bonus packs + add-on metadata (lenient decode) ---

func TestParseKiroUsageBonusPacksAndAddOn(t *testing.T) {
	raw := []byte(`{
	  "nextDateReset": 1758000000,
	  "usageBreakdownList": [{
	    "resourceType": "CREDIT", "displayName": "Credit", "unit": "CREDIT",
	    "currentUsage": 10, "usageLimit": 100,
	    "bonuses": [
	      {"name": "June promo", "currentUsage": 2, "usageLimit": 50, "expiresAt": 1790000000},
	      {"name": "Legacy pack", "currentUsageWithPrecision": 1.5, "usageLimitWithPrecision": 20.5, "expiresAt": "2026-12-31T00:00:00Z"}
	    ],
	    "addOnMetadata": {"addOns": [{"a": 1}, {"b": 2}], "addOnTotalUsage": 4, "addOnTotalLimit": 500}
	  }]
	}`)
	u, err := parseKiroUsage(raw)
	require.NoError(t, err)
	require.NotNil(t, u.Credit)
	require.Len(t, u.Credit.BonusPacks, 2)
	bp := u.Credit.BonusPacks[0]
	assert.Equal(t, "June promo", bp.Name)
	assert.Equal(t, float64(2), bp.Used)
	assert.Equal(t, float64(50), bp.Total)
	assert.Equal(t, "2026-09-21T14:13:20Z", bp.ExpiresAt, "numeric expiry is unix seconds -> RFC3339")
	assert.Equal(t, "2026-12-31T00:00:00Z", u.Credit.BonusPacks[1].ExpiresAt, "string expiry passes through")
	require.NotNil(t, u.Credit.AddOn)
	assert.Equal(t, 2, u.Credit.AddOn.Count, "list addOns render as a pack count")
	assert.Equal(t, float64(4), u.Credit.AddOn.Used)
	assert.Equal(t, float64(500), u.Credit.AddOn.Limit)
	// The strict balance path is untouched by the new members.
	assert.Equal(t, float64(10), u.Credit.Used)
	assert.Equal(t, float64(100), u.Credit.Limit)
}

func TestParseKiroUsageToleratesUnexpectedBonusShape(t *testing.T) {
	// A backend that reshapes bonuses/addOnMetadata must not fail the usage
	// decode that the routing path depends on.
	raw := []byte(`{
	  "usageBreakdownList": [{
	    "resourceType": "CREDIT", "displayName": "Credit",
	    "currentUsage": 1, "usageLimit": 9,
	    "bonuses": "unexpected",
	    "addOnMetadata": {"addOns": "countless", "addOnTotalLimit": 7}
	  }]
	}`)
	u, err := parseKiroUsage(raw)
	require.NoError(t, err)
	require.NotNil(t, u.Credit)
	assert.Nil(t, u.Credit.BonusPacks)
	require.NotNil(t, u.Credit.AddOn)
	assert.Equal(t, float64(7), u.Credit.AddOn.Limit)
	assert.Zero(t, u.Credit.AddOn.Count, "non-list/non-numeric addOns yields no count")
}

// TestListModelsRealCaptureShape replays a verbatim ListAvailableModels
// response captured from the real backend (kiro-cli recorded traffic, 2026-07):
// defaultModel is an OBJECT, and model entries carry promptCaching. Both were
// mis-modeled once — this fixture locks the wire shapes in.
func TestListModelsRealCaptureShape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
		  "defaultModel": {"modelId": "auto"},
		  "models": [
		    {"description":"Models chosen by task for optimal usage and consistent quality","modelId":"auto","modelName":"Auto","promptCaching":{"maximumCacheCheckpointsPerRequest":4,"minimumTokensPerCacheCheckpoint":1024,"supportsPromptCaching":true},"rateMultiplier":1.0,"rateUnit":"Credit","supportedInputTypes":["TEXT","IMAGE"],"tokenLimits":{"maxInputTokens":1000000,"maxOutputTokens":64000}},
		    {"modelId":"claude-opus-4.8","modelName":"Claude Opus 4.8","promptCaching":{"supportsPromptCaching":false},"tokenLimits":{"maxInputTokens":1000000,"maxOutputTokens":128000}}
		  ]
		}`))
	}))
	defer srv.Close()
	client := &http.Client{Transport: &rewriteTransport{host: srv.URL[7:], scheme: "http"}}

	models, err := (&KiroClient{client: client}).ListModels(context.Background(), fakeListCreds{token: "tok", region: "us-east-1"})
	require.NoError(t, err, "the captured defaultModel object shape must not fail the decode")
	require.Len(t, models, 2)
	assert.Equal(t, "auto", models[0].ModelID)
	require.NotNil(t, models[0].PromptCaching)
	assert.True(t, models[0].PromptCaching.SupportsPromptCaching)
	assert.Equal(t, 4, models[0].PromptCaching.MaximumCacheCheckpointsPerRequest)
	assert.Equal(t, 1024, models[0].PromptCaching.MinimumTokensPerCacheCheckpoint)
	assert.True(t, models[0].Default, "object defaultModel flags the auto entry")
	assert.False(t, models[1].Default)
}
