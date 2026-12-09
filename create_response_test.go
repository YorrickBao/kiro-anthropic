package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Request body
// ---------------------------------------------------------------------------

func TestCreateResponseRequestBodyMatchesCapturedShape(t *testing.T) {
	areq := &anthropicRequest{
		Model:     "claude-opus-4.8",
		MaxTokens: 4096,
		System:    json.RawMessage(`"You are terse."`),
		Tools: []anthropicTool{{Name: "get_weather", Description: "w",
			InputSchema: json.RawMessage(`  {"type":"object","properties":{"city":{"type":"string"}}}  `)}},
		Messages: []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"weather?"`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"thinking","thinking":"reason...","signature":"SIG=="},{"type":"text","text":"sure"},{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"NYC"}}]`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"toolu_1","content":"sunny"},{"type":"text","text":"thanks"}]`)},
		},
	}
	kreq, err := buildKiroRequestWithModelAndConversationID(&Config{AgentMode: "vibe"}, areq,
		"claude-opus-4.8", "11111111-2222-4333-8444-555555555555")
	require.NoError(t, err)
	kreq.ProfileArn = "arn:x"
	applyFieldsForModel(kreq, testOpusModel(), "", 4096)

	body := buildResponsesRequest(kreq, responsesOptions{
		agentMode:      agentMode(kreq.AgentMode, accountCapabilities{defaultV2: true}),
		continuationID: agentContinuationID(&kreq.ConversationState),
	})
	payload, err := encodeJSON(body)
	require.NoError(t, err)

	continuation := body.Metadata[4].Value
	parsed, err := uuid.Parse(continuation)
	require.NoError(t, err, "the continuation id has the shape of the engine's random ids")
	assert.Equal(t, uuid.Version(4), parsed.Version())
	assert.Equal(t, uuid.RFC4122, parsed.Variant())

	want := `{"model":"claude-opus-4.8","input":[` +
		`{"role":"user","content":"You are terse."},` +
		`{"role":"assistant","content":"I will follow these instructions."},` +
		`{"role":"user","content":"weather?"},` +
		`{"type":"reasoning","summary":[],"encrypted_content":"{\"reasoningText\":{\"text\":\"reason...\",\"signature\":\"SIG==\"}}"},` +
		`{"role":"assistant","content":"sure"},` +
		`{"type":"function_call","call_id":"toolu_1","name":"get_weather","arguments":"{\"city\":\"NYC\"}"},` +
		`{"type":"function_call_output","call_id":"toolu_1","output":"sunny"},` +
		`{"role":"user","content":"thanks"}],` +
		`"tools":[{"type":"function","name":"get_weather","description":"w","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}],` +
		`"stream":true,"origin":"KIRO_CLI","profileArn":"arn:x",` +
		`"metadata":{"kiro:agent_mode":"default-v2","kiro:mode_identifier":"default-v2",` +
		`"kiro:conversation_id":"sess_11111111-2222-4333-8444-555555555555",` +
		`"kiro:root_conversation_id":"sess_11111111-2222-4333-8444-555555555555",` +
		`"kiro:agent_continuation_id":"` + continuation + `"},"reasoning":{"effort":"max"}}`
	assert.Equal(t, want, string(payload))
}

func TestCreateResponseRequestBodyMediaAndDocumentParts(t *testing.T) {
	areq := &anthropicRequest{Model: "claude-sonnet-5", Messages: []anthropicMessage{
		{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"see"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aW1n"}},{"type":"document","title":"report","source":{"type":"base64","media_type":"application/pdf","data":"ZG9j"}}]`)},
	}}
	kreq, err := buildKiroRequest(&Config{}, areq)
	require.NoError(t, err)

	payload, err := encodeJSON(buildResponsesRequest(kreq, responsesOptions{}))
	require.NoError(t, err)
	var wire struct {
		Input []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"input"`
	}
	require.NoError(t, json.Unmarshal(payload, &wire))
	require.Len(t, wire.Input, 1)
	assert.Equal(t, "user", wire.Input[0].Role)
	assert.JSONEq(t, `[{"type":"input_text","text":"see"},`+
		`{"type":"input_image","image_url":"data:image/png;base64,aW1n"},`+
		`{"type":"input_file","filename":"report.pdf","file_data":"data:application/pdf;base64,ZG9j"}]`,
		string(wire.Input[0].Content))
}

// A picture a tool returned leaves its tool result, which is text only, and
// follows the tool outputs as the turn's own input. Dropped, the picture goes
// and the result says it was omitted.
func TestCreateResponseToolResultImage(t *testing.T) {
	areq := &anthropicRequest{Model: "gpt-6-luna", Messages: []anthropicMessage{
		{Role: "user", Content: json.RawMessage(`"look"`)},
		{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"toolu_1","name":"read","input":{"path":"shot.png"}}]`)},
		{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"1 2"},{"type":"image","data":"aW1n","media_type":"image/png"}]}]`)},
	}}
	kreq, err := buildKiroRequest(&Config{}, areq)
	require.NoError(t, err)

	wire := buildResponsesRequest(kreq, responsesOptions{})
	require.Len(t, wire.Input, 4)
	assert.Equal(t, createResponseFunctionCallOutput{Type: "function_call_output", CallID: "toolu_1",
		Output: "1 2\n" + toolImageAttached}, wire.Input[2])
	assert.Equal(t, createResponseMessage{Role: "user", Content: []any{
		createResponseImagePart{Type: "input_image", ImageURL: "data:image/png;base64,aW1n"},
	}}, wire.Input[3])

	dropToolImages(kreq)
	wire = buildResponsesRequest(kreq, responsesOptions{})
	require.Len(t, wire.Input, 3)
	assert.Equal(t, createResponseFunctionCallOutput{Type: "function_call_output", CallID: "toolu_1",
		Output: "1 2\n" + toolImageOmitted}, wire.Input[2])
}

func TestCreateResponseRequestBodyToolResultStatus(t *testing.T) {
	build := func(block string) string {
		areq := &anthropicRequest{Model: "claude-sonnet-5", Messages: []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"go"`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"t1","name":"shell","input":{}}]`)},
			{Role: "user", Content: json.RawMessage(`[` + block + `]`)},
		}}
		kreq, err := buildKiroRequest(&Config{}, areq)
		require.NoError(t, err)
		payload, err := encodeJSON(buildResponsesRequest(kreq, responsesOptions{}))
		require.NoError(t, err)
		var wire struct {
			Input []struct {
				Type   string `json:"type"`
				Output string `json:"output"`
			} `json:"input"`
		}
		require.NoError(t, json.Unmarshal(payload, &wire))
		require.Len(t, wire.Input, 3, "prompt, function_call, function_call_output")
		return wire.Input[2].Output
	}
	// The Responses input has no status member: a failed call keeps its
	// meaning through the text.
	assert.Equal(t, `Error: boom`, build(`{"type":"tool_result","tool_use_id":"t1","content":"boom","is_error":true}`))
	assert.Equal(t, `fine`, build(`{"type":"tool_result","tool_use_id":"t1","content":"fine"}`))
	assert.Equal(t, ``, build(`{"type":"tool_result","tool_use_id":"t1","content":""}`))
}

func TestCreateResponseRequestBodyOmitsWhatTheClientOmits(t *testing.T) {
	kreq, err := buildKiroRequest(&Config{}, &anthropicRequest{Model: "claude-sonnet-4.5", Messages: []anthropicMessage{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
	}})
	require.NoError(t, err)

	payload, err := encodeJSON(buildResponsesRequest(kreq, responsesOptions{}))
	require.NoError(t, err)
	// No tools, no per-model fields, no agent mode: none of their keys appear.
	assert.NotContains(t, string(payload), `"tools"`)
	assert.NotContains(t, string(payload), `"reasoning"`)
	assert.NotContains(t, string(payload), `"kiro:agent_mode"`)
	assert.Contains(t, string(payload), `"kiro:conversation_id":"sess_`+kreq.ConversationState.ConversationID+`"`)
	assert.Contains(t, string(payload), `"profileArn":""`)
}

func TestCreateResponseRequestBodyKeepsHTTPLiteralText(t *testing.T) {
	kreq, err := buildKiroRequest(&Config{}, &anthropicRequest{Model: "claude-sonnet-4.5", Messages: []anthropicMessage{
		{Role: "user", Content: json.RawMessage(`"is <b>bold</b> & <i>italic</i>?"`)},
	}})
	require.NoError(t, err)
	payload, err := encodeJSON(buildResponsesRequest(kreq, responsesOptions{}))
	require.NoError(t, err)
	// JSON.stringify leaves HTML-significant characters alone.
	assert.Contains(t, string(payload), `"content":"is <b>bold</b> & <i>italic</i>?"`)
}

func TestAgentContinuationIDFollowsTheRun(t *testing.T) {
	const conversation = "11111111-2222-4333-8444-555555555555"
	messages := func(blocks ...string) []anthropicMessage {
		var out []anthropicMessage
		for _, b := range blocks {
			out = append(out, anthropicMessage{Role: "user", Content: json.RawMessage(b)})
		}
		return out
	}
	continuation := func(history ...anthropicMessage) string {
		areq := &anthropicRequest{Model: "claude-sonnet-4.5", Messages: history}
		kreq, err := buildKiroRequestWithModelAndConversationID(&Config{}, areq, "claude-sonnet-4.5", conversation)
		require.NoError(t, err)
		return agentContinuationID(&kreq.ConversationState)
	}
	prompt := anthropicMessage{Role: "user", Content: json.RawMessage(`"run echo"`)}
	toolTurn := anthropicMessage{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"t1","name":"shell","input":{"command":"echo"}}]`)}
	toolResult := anthropicMessage{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"t1","content":"hi"}]`)}
	final := anthropicMessage{Role: "assistant", Content: json.RawMessage(`"done"`)}

	first := continuation(prompt)
	assert.NotEmpty(t, first)
	// Every request of one run shares the id: the prompt, and each follow-up
	// that only carries tool results.
	assert.Equal(t, first, continuation(prompt), "a retry reproduces the id")
	assert.Equal(t, first, continuation(prompt, toolTurn, toolResult), "a tool-result follow-up stays in the run")
	// A new prompt starts another run, and so does another conversation.
	assert.NotEqual(t, first, continuation(prompt, toolTurn, toolResult, final, messages(`"next"`)[0]))
	areq := &anthropicRequest{Model: "claude-sonnet-4.5", Messages: []anthropicMessage{prompt}}
	other, err := buildKiroRequestWithModelAndConversationID(&Config{}, areq, "claude-sonnet-4.5", "99999999-8888-4777-8666-555555555555")
	require.NoError(t, err)
	assert.NotEqual(t, first, agentContinuationID(&other.ConversationState))
}

func TestAgentModeFollowsTheRoutingExperiment(t *testing.T) {
	assert.Equal(t, "default-v2", agentMode("vibe", accountCapabilities{defaultV2: true}))
	assert.Equal(t, "vibe", agentMode("vibe", accountCapabilities{}))
	assert.Equal(t, "spec", agentMode("spec", accountCapabilities{defaultV2: true}))
}

// ---------------------------------------------------------------------------
// Stream decoding
// ---------------------------------------------------------------------------

// createResponseEvents feeds stream to the event source and returns every
// event up to EOF.
func createResponseEvents(t *testing.T, stream string) []kiroEvent {
	t.Helper()
	src := newCreateResponseEventSource(&http.Response{Body: io.NopCloser(strings.NewReader(stream))})
	t.Cleanup(func() { _ = src.Close() })
	var out []kiroEvent
	for {
		ev, err := src.Next()
		if err == io.EOF {
			return out
		}
		require.NoError(t, err)
		out = append(out, *ev)
	}
}

// sseStream joins "event" / "data" line pairs into a stream.
func sseStream(frames ...[2]string) string {
	var b strings.Builder
	for _, f := range frames {
		if f[0] != "" {
			b.WriteString("event: " + f[0] + "\n")
		}
		if f[1] != "" {
			b.WriteString("data: " + f[1] + "\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// TestCreateResponseToolCallStream replays the frames of a tool-calling turn
// as captured from kiro-cli 3.8.2: the call opens on an output_item.added
// event (id nested in item), arguments stream by item_id, and the turn ends
// with status requires_action.
func TestCreateResponseToolCallStream(t *testing.T) {
	stream := sseStream(
		[2]string{"response.created", `{"type":"response.created","sequence_number":0,"response":{"id":"resp_1","status":"in_progress"}}`},
		[2]string{"response.in_progress", `{"type":"response.in_progress","sequence_number":1,"response":{"id":"resp_1","status":"in_progress"}}`},
		[2]string{"response.output_item.added", `{"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"type":"function_call","id":"fc_0cec1f21f8b1","call_id":"call_b7ccf298cf99","name":"execute_bash","arguments":""}}`},
		[2]string{"response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","sequence_number":3,"item_id":"fc_0cec1f21f8b1","output_index":0,"delta":"{\"command\":"}`},
		[2]string{"response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","sequence_number":4,"item_id":"fc_0cec1f21f8b1","output_index":0,"delta":"\"echo mitm-ok\"}"}`},
		[2]string{"response.function_call_arguments.done", `{"type":"response.function_call_arguments.done","sequence_number":5,"item_id":"fc_0cec1f21f8b1","output_index":0,"arguments":"{\"command\":\"echo mitm-ok\"}"}`},
		[2]string{"response.output_item.done", `{"type":"response.output_item.done","sequence_number":6,"output_index":0,"item":{"type":"function_call","id":"fc_0cec1f21f8b1","call_id":"call_b7ccf298cf99","name":"execute_bash","arguments":"{\"command\":\"echo mitm-ok\"}","status":"completed"}}`},
		[2]string{"response.completed", `{"type":"response.completed","sequence_number":7,"response":{"id":"resp_1","status":"requires_action","incomplete_details":null,"output":[],"error":null,"usage":{"kiro:credits":{"value":0.03,"unit":"credit","unit_plural":"credits"},"kiro:context_usage_percentage":4.8}}}`},
		[2]string{"", `[DONE]`},
	)
	events := createResponseEvents(t, stream)
	require.Len(t, events, 5)
	assert.Equal(t, kiroEvent{Kind: evToolUse, ToolUseID: "call_b7ccf298cf99", ToolName: "execute_bash"}, events[0])
	assert.Equal(t, kiroEvent{Kind: evToolUse, ToolUseID: "call_b7ccf298cf99", ToolInput: `{"command":`}, events[1])
	assert.Equal(t, kiroEvent{Kind: evToolUse, ToolUseID: "call_b7ccf298cf99", ToolInput: `"echo mitm-ok"}`}, events[2])
	assert.Equal(t, kiroEvent{Kind: evToolUse, ToolUseID: "call_b7ccf298cf99", ToolStop: true}, events[3])
	assert.Equal(t, kiroEvent{Kind: evMetadata, StopReason: "TOOL_USE"}, events[4])
}

// TestCreateResponseToolCallWithoutArgumentEvents replays a call whose
// arguments only arrive with the finished item.
func TestCreateResponseToolCallWithoutArgumentEvents(t *testing.T) {
	stream := sseStream(
		[2]string{"response.output_item.done", `{"type":"response.output_item.done","sequence_number":6,"output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"shell","arguments":"{\"cmd\":\"ls\"}","status":"completed"}}`},
		[2]string{"response.completed", `{"type":"response.completed","sequence_number":7,"response":{"id":"resp_1","status":"requires_action"}}`},
	)
	events := createResponseEvents(t, stream)
	require.Len(t, events, 4)
	assert.Equal(t, kiroEvent{Kind: evToolUse, ToolUseID: "call_1", ToolName: "shell"}, events[0])
	assert.Equal(t, kiroEvent{Kind: evToolUse, ToolUseID: "call_1", ToolInput: `{"cmd":"ls"}`}, events[1])
	assert.Equal(t, kiroEvent{Kind: evToolUse, ToolUseID: "call_1", ToolStop: true}, events[2])
	assert.Equal(t, kiroEvent{Kind: evMetadata, StopReason: "TOOL_USE"}, events[3])
}

// TestCreateResponseReasoningStream replays a thinking turn as captured: text
// deltas first, the signature with the finished reasoning item.
func TestCreateResponseReasoningStream(t *testing.T) {
	envelope := `{"reasoningText":{"text":"The user asked.\n","signature":".KTR~~eyJhZ2VudA=="}}`
	// Inside the event the envelope is just another JSON string.
	encodedEnvelope, err := json.Marshal(envelope)
	require.NoError(t, err)
	stream := sseStream(
		[2]string{"response.output_item.added", `{"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"type":"reasoning","id":"rs_25b9a97245f4","status":"in_progress","summary":[],"content":[],"encrypted_content":null}}`},
		[2]string{"response.reasoning_part.added", `{"type":"response.reasoning_part.added","sequence_number":3,"item_id":"rs_25b9a97245f4","output_index":0,"content_index":0,"part":{"type":"reasoning_text","text":""}}`},
		[2]string{"response.reasoning_text.delta", `{"type":"response.reasoning_text.delta","sequence_number":4,"item_id":"rs_25b9a97245f4","output_index":0,"content_index":0,"delta":"The user "}`},
		[2]string{"response.reasoning_text.delta", `{"type":"response.reasoning_text.delta","sequence_number":5,"item_id":"rs_25b9a97245f4","output_index":0,"content_index":0,"delta":"asked.\n"}`},
		[2]string{"response.reasoning_text.done", `{"type":"response.reasoning_text.done","sequence_number":6,"item_id":"rs_25b9a97245f4","output_index":0,"content_index":0,"text":"The user asked.\n"}`},
		[2]string{"response.reasoning_part.done", `{"type":"response.reasoning_part.done","sequence_number":7,"item_id":"rs_25b9a97245f4","output_index":0,"content_index":0,"part":{"type":"reasoning_text","text":"The user asked.\n"}}`},
		[2]string{"response.output_item.done", `{"type":"response.output_item.done","sequence_number":8,"output_index":0,"item":{"type":"reasoning","id":"rs_25b9a97245f4","status":"completed","summary":[],"content":[{"type":"reasoning_text","text":"The user asked.\n"}],"encrypted_content":` + string(encodedEnvelope) + `}}`},
		[2]string{"response.output_item.added", `{"type":"response.output_item.added","sequence_number":9,"output_index":1,"item":{"type":"message","id":"msg_c58f","role":"assistant","status":"in_progress","content":[]}}`},
		[2]string{"response.output_text.delta", `{"type":"response.output_text.delta","sequence_number":11,"item_id":"msg_c58f","output_index":1,"content_index":0,"delta":"\n\nmitm-ok"}`},
		[2]string{"response.output_item.done", `{"type":"response.output_item.done","sequence_number":14,"output_index":1,"item":{"type":"message","id":"msg_c58f","role":"assistant","status":"completed","content":[{"type":"output_text","text":"\n\nmitm-ok","annotations":[]}]}}`},
		[2]string{"response.completed", `{"type":"response.completed","sequence_number":15,"response":{"id":"resp_1","status":"completed","incomplete_details":null,"output":[],"error":null,"usage":{"kiro:credits":{"value":0.03},"kiro:context_usage_percentage":4.8}}}`},
		[2]string{"", `[DONE]`},
	)
	events := createResponseEvents(t, stream)
	require.Len(t, events, 5)
	assert.Equal(t, kiroEvent{Kind: evReasoning, ReasoningText: "The user "}, events[0])
	assert.Equal(t, kiroEvent{Kind: evReasoning, ReasoningText: "asked.\n"}, events[1])
	assert.Equal(t, kiroEvent{Kind: evReasoning, ReasoningSignature: ".KTR~~eyJhZ2VudA=="}, events[2])
	assert.Equal(t, kiroEvent{Kind: evText, Text: "\n\nmitm-ok"}, events[3])
	assert.Equal(t, kiroEvent{Kind: evMetadata, StopReason: "END_TURN"}, events[4])
}

func TestCreateResponseRedactedReasoningStream(t *testing.T) {
	stream := sseStream(
		[2]string{"response.output_item.done", `{"type":"response.output_item.done","sequence_number":8,"output_index":0,"item":{"type":"reasoning","id":"rs_1","status":"completed","summary":[],"content":[],"encrypted_content":"{\"redactedContent\":\"QUJD\"}"}}`},
		[2]string{"response.completed", `{"type":"response.completed","sequence_number":9,"response":{"id":"resp_1","status":"completed"}}`},
	)
	events := createResponseEvents(t, stream)
	require.Len(t, events, 2)
	assert.Equal(t, kiroEvent{Kind: evReasoning, ReasoningRedacted: "QUJD"}, events[0])
	assert.Equal(t, kiroEvent{Kind: evMetadata, StopReason: "END_TURN"}, events[1])
}

func TestCreateResponseStreamReadsPastUninterestingFrames(t *testing.T) {
	stream := ": keep-alive comment\r\n" +
		"event: response.created\r\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"status\":\"in_progress\"}}\r\n\r\n" +
		"data: {\"type\":\"kiro:keep_alive\"}\n\n" +
		"data: {not json\n\n" +
		"event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"item_id\":\"msg_1\",\"part\":{\"type\":\"output_text\",\"text\":\"\"}}\n\n" +
		"event: response.reasoning_summary_text.delta\ndata: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"**Thinking**}\n\n" +
		"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n" +
		"data: [DONE]\n\n"
	events := createResponseEvents(t, stream)
	assert.Equal(t, []kiroEvent{{Kind: evText, Text: "hello"}}, events)
}

func TestCreateResponseStreamRefusalIsContent(t *testing.T) {
	stream := sseStream(
		[2]string{"response.refusal.delta", `{"type":"response.refusal.delta","delta":"I can't"}`},
		[2]string{"response.refusal.done", `{"type":"response.refusal.done","refusal":"I can't"}`},
		[2]string{"response.completed", `{"type":"response.completed","response":{"status":"completed"}}`},
	)
	assert.Equal(t, []kiroEvent{
		{Kind: evText, Text: "I can't"},
		{Kind: evMetadata, StopReason: "END_TURN"},
	}, createResponseEvents(t, stream))

	// Without deltas the complete refusal is delivered once.
	stream = sseStream(
		[2]string{"response.refusal.done", `{"type":"response.refusal.done","refusal":"No"}`},
		[2]string{"response.completed", `{"type":"response.completed","response":{"status":"completed"}}`},
	)
	assert.Equal(t, []kiroEvent{
		{Kind: evText, Text: "No"},
		{Kind: evMetadata, StopReason: "END_TURN"},
	}, createResponseEvents(t, stream))
}

func TestCreateResponseStreamIncomplete(t *testing.T) {
	stream := sseStream(
		[2]string{"response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"shell","arguments":""}}`},
		[2]string{"response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"cmd\":"}`},
		[2]string{"response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"shell","arguments":"{\"cmd\":","status":"incomplete"}}`},
		[2]string{"response.incomplete", `{"type":"response.incomplete","response":{"id":"resp_1","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`},
	)
	events := createResponseEvents(t, stream)
	require.Len(t, events, 4)
	// A cut-off call is still closed so the client gets a complete block.
	assert.Equal(t, kiroEvent{Kind: evToolUse, ToolUseID: "call_1", ToolName: "shell"}, events[0])
	assert.Equal(t, kiroEvent{Kind: evToolUse, ToolUseID: "call_1", ToolInput: `{"cmd":`}, events[1])
	assert.Equal(t, kiroEvent{Kind: evToolUse, ToolUseID: "call_1", ToolStop: true}, events[2])
	assert.Equal(t, kiroEvent{Kind: evMetadata, StopReason: "MAX_TOKENS"}, events[3])
}

func TestCreateResponseStreamArgumentsOnlyInDone(t *testing.T) {
	added := [2]string{"response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"shell","arguments":""}}`}
	done := [2]string{"response.function_call_arguments.done", `{"type":"response.function_call_arguments.done","item_id":"fc_1","arguments":"{\"cmd\":\"ls\"}"}`}
	itemDone := [2]string{"response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"shell","arguments":"{\"cmd\":\"ls\"}","status":"completed"}}`}
	completed := [2]string{"response.completed", `{"type":"response.completed","response":{"status":"completed"}}`}
	want := []kiroEvent{
		{Kind: evToolUse, ToolUseID: "call_1", ToolName: "shell"},
		{Kind: evToolUse, ToolUseID: "call_1", ToolInput: `{"cmd":"ls"}`},
		{Kind: evToolUse, ToolUseID: "call_1", ToolStop: true},
		{Kind: evMetadata, StopReason: "TOOL_USE"},
	}

	// Without deltas the call is not replayed with empty arguments.
	assert.Equal(t, want, createResponseEvents(t, sseStream(added, done, itemDone, completed)))

	// Streamed deltas win: the copy in arguments.done is not repeated.
	delta := [2]string{"response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"cmd\":\"ls\"}"}`}
	assert.Equal(t, want, createResponseEvents(t, sseStream(added, delta, done, itemDone, completed)))
}

func TestToolResultOutputKeepsAnEmptyFailure(t *testing.T) {
	assert.Equal(t, "Error: ", toolResultOutput(kiroToolResult{Status: "error"}))
	assert.Equal(t, "Error: boom", toolResultOutput(kiroToolResult{Status: "error", Content: []kiroToolResultContent{{Text: "boom"}}}))
	assert.Equal(t, "ok", toolResultOutput(kiroToolResult{Content: []kiroToolResultContent{{Text: "ok"}}}))
}

func TestCreateResponseStreamFailure(t *testing.T) {
	failed := sseStream([2]string{"response.failed", `{"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"type":"server_error","code":"server_is_overloaded","message":"overloaded"}}}`})
	events := createResponseEvents(t, failed)
	require.Len(t, events, 1)
	assert.Equal(t, kiroEvent{
		Kind: evError, ErrKind: "ServiceUnavailableException", ErrStatus: http.StatusServiceUnavailable,
		ErrMsg: "overloaded", ErrReason: "MODEL_TEMPORARILY_UNAVAILABLE",
	}, events[0])

	// An error event without an error object still fails the turn.
	unknown := createResponseEvents(t, sseStream([2]string{"error", `{"type":"error"}`}))
	require.Len(t, unknown, 1)
	assert.Equal(t, evError, unknown[0].Kind)
	assert.Equal(t, http.StatusInternalServerError, unknown[0].ErrStatus)
	assert.Equal(t, "CreateResponse stream failed (unknown)", unknown[0].ErrMsg)
}

func TestCreateResponseStreamErrorClassification(t *testing.T) {
	cases := []struct {
		name       string
		err        string
		status     int
		kind       string
		reason     string
		classifier func(error) bool
	}{
		{"throttle", `{"type":"error","error":{"type":"too_many_requests","code":"rate_limit_exceeded","message":"slow down"}}`,
			http.StatusTooManyRequests, "ThrottlingException", "USER_REQUEST_RATE_EXCEEDED", isAccountFailure},
		{"throttle by code only", `{"type":"error","error":{"code":"CREDIT_CONSUMPTION_RATE_EXCEEDED","message":"slow down"}}`,
			http.StatusTooManyRequests, "ThrottlingException", "CREDIT_CONSUMPTION_RATE_EXCEEDED", isAccountFailure},
		{"quota by code", `{"type":"error","error":{"code":"credit_balance_exhausted","message":"no credit"}}`,
			http.StatusPaymentRequired, "ServiceQuotaExceededException", "credit_balance_exhausted", isAccountDepleted},
		{"quota by type", `{"type":"error","error":{"type":"insufficient_quota","message":"no credit"}}`,
			http.StatusPaymentRequired, "ServiceQuotaExceededException", "", isAccountDepleted},
		{"context length", `{"type":"error","error":{"type":"invalid_request","code":"context_length_exceeded","message":"too long"}}`,
			http.StatusRequestEntityTooLarge, "ValidationException", "CONTENT_LENGTH_EXCEEDS_THRESHOLD", isPromptTooLongError},
		{"thinking signature", `{"type":"error","error":{"type":"invalid_request","code":"THINKING_SIGNATURE_INVALID","message":"stale"}}`,
			http.StatusBadRequest, "ValidationException", "THINKING_SIGNATURE_INVALID", isThinkingSignatureError},
		{"unknown model", `{"type":"error","error":{"type":"not_found","code":"model_not_found","message":"Invalid model ID: x"}}`,
			http.StatusNotFound, "ValidationException", "INVALID_MODEL_ID", isInvalidModelError},
		{"opt-in required", `{"type":"error","error":{"code":"kiro:model_requires_user_opt_in","message":"opt in"}}`,
			http.StatusForbidden, "ValidationException", "MODEL_REQUIRES_USER_OPT_IN", isAccountFailure},
		{"access denied", `{"type":"error","error":{"code":"access_denied","message":"denied"}}`,
			http.StatusForbidden, "AccessDeniedException", "access_denied", isAccountFailure},
		{"server", `{"type":"error","error":{"type":"server_error","message":"boom"}}`,
			http.StatusInternalServerError, "InternalServerException", "", isAccountFailure},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			events := createResponseEvents(t, sseStream([2]string{"error", tc.err}))
			require.Len(t, events, 1)
			ev := events[0]
			assert.Equal(t, evError, ev.Kind)
			assert.Equal(t, tc.status, ev.ErrStatus, "status")
			assert.Equal(t, tc.kind, ev.ErrKind, "kind")
			assert.Equal(t, tc.reason, ev.ErrReason, "reason")
			err := kiroEventFailure(&ev)
			assert.Equal(t, tc.status, err.(*kiroHTTPError).Status)
			assert.True(t, tc.classifier(err), "classifier %v", err)
		})
	}
}

// ---------------------------------------------------------------------------
// HTTP error classification
// ---------------------------------------------------------------------------

func TestResponsesHTTPErrorFromCapturedBodies(t *testing.T) {
	// The body of a request for a model the account does not serve.
	err := responsesHTTPError(http.StatusNotFound,
		`{"error":{"message":"Invalid model ID: simple-task","type":"not_found","param":"model","code":"model_not_found"}}`)
	assert.Equal(t, &kiroHTTPError{
		Status: http.StatusNotFound, Body: "Invalid model ID: simple-task",
		ReasonCode: "INVALID_MODEL_ID", Kind: "ValidationException",
	}, err)
	assert.True(t, isInvalidModelError(err))

	// A request error that only names a type.
	err = responsesHTTPError(http.StatusBadRequest, `{"error":{"message":"bad input","type":"invalid_request_error"}}`)
	assert.Equal(t, http.StatusBadRequest, err.Status)
	assert.Equal(t, "bad input", err.Body)
	assert.Equal(t, "ValidationException", err.Kind)
	assert.False(t, isPromptTooLongError(err))

	// Exhausted credit.
	err = responsesHTTPError(http.StatusPaymentRequired, `{"error":{"message":"limit","type":"insufficient_quota","code":"credit_balance_exhausted"}}`)
	assert.True(t, isAccountDepleted(err))
}

func TestResponsesHTTPErrorUnderstandsTheFlatErrorBody(t *testing.T) {
	err := responsesHTTPError(http.StatusBadRequest,
		`{"__type":"com.amazon.kiro.runtimeservice#ValidationException","message":"Invalid model ID. Please select a different model to continue.","reason":"INVALID_MODEL_ID"}`)
	assert.Equal(t, http.StatusBadRequest, err.Status)
	assert.Equal(t, "Invalid model ID. Please select a different model to continue.", err.Body)
	assert.Equal(t, "INVALID_MODEL_ID", err.reason())
	assert.Equal(t, "ValidationException", err.Kind)
	assert.True(t, isInvalidModelError(err))

	err = responsesHTTPError(http.StatusBadRequest, `{"message":"prompt exceeds context","reason":"PROMPT_TOO_LONG"}`)
	assert.True(t, isPromptTooLongError(err))

	// Bodies that are not JSON objects are kept verbatim.
	err = responsesHTTPError(http.StatusLocked, "account locked")
	assert.Equal(t, http.StatusLocked, err.Status)
	assert.Equal(t, "account locked", err.Body)
}

func TestResponsesErrorStatusMatchesTheEngineClassification(t *testing.T) {
	cases := []struct {
		errType, code string
		status        int
		kind          string
	}{
		{"", "context_length_exceeded", http.StatusRequestEntityTooLarge, "ValidationException"},
		{"", "model_not_found", http.StatusNotFound, "ValidationException"},
		{"not_found", "", http.StatusNotFound, "ValidationException"},
		{"", "rate_limit_exceeded", http.StatusTooManyRequests, "ThrottlingException"},
		{"too_many_requests", "", http.StatusTooManyRequests, "ThrottlingException"},
		{"insufficient_quota", "", http.StatusPaymentRequired, "ServiceQuotaExceededException"},
		{"", "credit_balance_exhausted", http.StatusPaymentRequired, "ServiceQuotaExceededException"},
		{"", "MONTHLY_REQUEST_COUNT", http.StatusPaymentRequired, "ServiceQuotaExceededException"},
		{"", "INVALID_MODEL_ID", http.StatusBadRequest, "ValidationException"},
		{"", "invalid_tool_definition", http.StatusBadRequest, "ValidationException"},
		{"", "server_is_overloaded", http.StatusServiceUnavailable, "ServiceUnavailableException"},
		{"model_error", "", http.StatusInternalServerError, "InternalServerException"},
		{"", "something_new", http.StatusInternalServerError, "InternalServerException"},
	}
	for _, tc := range cases {
		t.Run(tc.errType+"/"+tc.code, func(t *testing.T) {
			status := responsesErrorStatus(tc.errType, tc.code)
			assert.Equal(t, tc.status, status)
			assert.Equal(t, tc.kind, responsesExceptionName(status, tc.errType, responsesReason(tc.code)))
		})
	}
	assert.Equal(t, "USER_REQUEST_RATE_EXCEEDED", responsesReason("rate_limit_exceeded"))
	assert.Equal(t, "thinking_signature_bad", responsesReason("thinking_signature_bad"))
}

// ---------------------------------------------------------------------------
// Routing by account arm
// ---------------------------------------------------------------------------

// modelWireRequest records what one upstream model-related request looked like.
type modelWireRequest struct {
	proto  string
	close  bool
	header http.Header
	target string
	path   string
	body   []byte
}

func TestModelRequestOnTheWire(t *testing.T) {
	var mu sync.Mutex
	var seen []modelWireRequest
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, modelWireRequest{proto: r.Proto, close: r.Close, header: r.Header.Clone(), target: requestTarget(r), path: r.URL.Path, body: body})
		mu.Unlock()
		switch requestTarget(r) {
		case "KiroRuntimeService.GetFeatureConfiguration":
			w.Header().Set("Content-Type", "application/x-amz-json-1.0")
			_, _ = w.Write([]byte(featureConfigurationBody(true)))
		case "":
			_, _ = w.Write([]byte(string(contentFrame("pong")) + string(metadataFrame("END_TURN"))))
		default:
			t.Errorf("unexpected upstream call %s %s", requestTarget(r), r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	// The production transport, pointed at the test server: the request still
	// names runtime.<region>.kiro.dev, which is what the identity is about.
	tr := newHTTPClient("").Transport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	c := NewKiroClient(&http.Client{Transport: tr})

	areq := &anthropicRequest{Model: "claude-sonnet-5", MaxTokens: 16, Messages: []anthropicMessage{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
	}}
	kreq, err := buildKiroRequest(&Config{AgentMode: "vibe"}, areq)
	require.NoError(t, err)
	kreq.ProfileArn = "arn:x"
	stream, err := c.Send(context.Background(), fakeListCreds{token: "tok", region: "us-east-1", arn: "arn:x"}, kreq, nil)
	require.NoError(t, err)
	events := collectStream(t, stream)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, seen, 2, "one capability lookup, then the model request")
	config, model := seen[0], seen[1]

	assert.Equal(t, "/", config.path)
	headerNames := func(h http.Header) []string {
		var out []string
		for name := range h {
			out = append(out, strings.ToLower(name))
		}
		sortStrings(out)
		return out
	}
	assert.Equal(t, []string{"amz-sdk-invocation-id", "amz-sdk-request", "authorization", "connection", "content-length",
		"content-type", "user-agent", "x-amz-target", "x-amz-user-agent"}, headerNames(config.header))
	assert.Equal(t, "HTTP/1.1", config.proto)
	assert.Equal(t, kiroSDKRuntime.userAgent(), config.header.Get("User-Agent"))
	assert.Equal(t, "attempt=1; max=1", config.header.Get("amz-sdk-request"))

	assert.Equal(t, "/v1/responses", model.path)
	assert.Equal(t, "HTTP/1.1", model.proto)
	assert.True(t, model.close, "the engine does not keep the connection")
	// Exactly the headers the captured request carries, and no content encoding.
	assert.Equal(t, []string{"authorization", "connection", "content-length", "content-type", "user-agent",
		"x-amzn-codewhisperer-optout", "x-amzn-kiro-attempt", "x-amzn-kiro-fallback", "x-amzn-kiro-origin",
		"x-amzn-kiro-profile"}, headerNames(model.header))
	assert.Equal(t, map[string]string{
		"content-type":                "application/json",
		"x-amzn-kiro-origin":          "KIRO_CLI",
		"x-amzn-codewhisperer-optout": "true",
		"x-amzn-kiro-profile":         "arn:x",
		"authorization":               "Bearer tok",
		"user-agent":                  kiroUserAgent(),
		"x-amzn-kiro-attempt":         "1;max=3",
		"x-amzn-kiro-fallback":        "0;max=0",
		"connection":                  "close",
	}, lowercased(model.header))
	assert.Equal(t, []kiroEvent{{Kind: evText, Text: "pong"}, {Kind: evMetadata, StopReason: "END_TURN"}}, events)
}

func TestLegacyArmKeepsGenerateAssistantResponse(t *testing.T) {
	var mu sync.Mutex
	var model *modelWireRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch requestTarget(r) {
		case "KiroControlPlaneBearerService.ListAvailableModels":
			writeJSON(w, http.StatusOK, map[string]any{"models": []kiroModelInfo{{ModelID: "claude-sonnet-5"}}})
		case "KiroRuntimeService.GenerateAssistantResponse":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			model = &modelWireRequest{proto: r.Proto, close: r.Close, header: r.Header.Clone(), target: requestTarget(r), path: r.URL.Path, body: body}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
			_, _ = w.Write(concatFrames(
				esFrame(append(esStringHeader(":message-type", "event"), esStringHeader(":event-type", "assistantResponseEvent")...), []byte(`{"content":"legacy-ok"}`)),
				esFrame(append(esStringHeader(":message-type", "event"), esStringHeader(":event-type", "metadataEvent")...), []byte(`{"stopReason":"END_TURN"}`)),
			))
		default:
			t.Errorf("unexpected upstream call %s %s", requestTarget(r), r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	target, err := url.Parse(srv.URL)
	require.NoError(t, err)
	client := &http.Client{Transport: &rewriteTransport{host: target.Host, scheme: target.Scheme, legacyArm: true}}
	store, err := NewAccountStore(filepath.Join(t.TempDir(), "accounts.json"))
	require.NoError(t, err)
	require.NoError(t, store.Add(&StoredAccount{
		ID: "acc", ClientID: "c", ClientSecret: "s", RefreshToken: "r", Region: "us-east-1",
		AccessToken: "acc", ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		ProfileArn: "arn:acc", OverageEnabled: true, CreatedAt: "0",
	}))
	s := &Server{cfg: &Config{AgentMode: "vibe"}, kiro: NewKiroClient(client), modelsCache: map[string]modelsCacheEntry{}}
	s.setAccounts(store, client)

	areq := &anthropicRequest{Model: "claude-sonnet-5", MaxTokens: 16, Messages: []anthropicMessage{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
	}}
	stream, err := s.openStream(context.Background(), &kiroRequest{}, areq)
	require.NoError(t, err)
	events := collectStream(t, stream)
	assert.Equal(t, []kiroEvent{{Kind: evText, Text: "legacy-ok"}, {Kind: evMetadata, StopReason: "END_TURN"}}, events)

	mu.Lock()
	defer mu.Unlock()
	require.NotNil(t, model, "the model request went to GenerateAssistantResponse")
	assert.Equal(t, "HTTP/1.1", model.proto)
	assert.True(t, model.close)
	assert.Equal(t, kiroSDKRuntime.userAgent(), model.header.Get("User-Agent"))
	assert.Equal(t, "vibe", headerValue(model.header, "x-amzn-kiro-agent-mode"))
	assert.Equal(t, "attempt=1; max=3", headerValue(model.header, "amz-sdk-request"))
	var body struct {
		ProfileArn string `json:"profileArn"`
		AgentMode  string `json:"agentMode"`
	}
	require.NoError(t, json.Unmarshal(model.body, &body))
	assert.Equal(t, "vibe", body.AgentMode)
	assert.Equal(t, "arn:acc", body.ProfileArn)
}

func TestCapabilitiesShareOneFetchAndCacheTheAnswer(t *testing.T) {
	var fetches atomic.Int32
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if requestTarget(req) != "KiroRuntimeService.GetFeatureConfiguration" {
			return nil, fmt.Errorf("unexpected call %s", req.URL)
		}
		fetches.Add(1)
		time.Sleep(20 * time.Millisecond)
		return featureConfigResponse(true), nil
	})
	c := NewKiroClient(&http.Client{Transport: rt})
	key := capabilityKey("acc", "arn:x")

	var wg sync.WaitGroup
	got := make([]accountCapabilities, 24)
	for i := range got {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i] = c.capabilities(context.Background(), "tok", key, "us-east-1", "arn:x")
		}(i)
	}
	wg.Wait()
	assert.Equal(t, int32(1), fetches.Load(), "concurrent callers share one lookup")
	for _, caps := range got {
		assert.Equal(t, accountCapabilities{createResponse: true, defaultV2: true}, caps)
	}
	c.capabilities(context.Background(), "tok", key, "us-east-1", "arn:x")
	assert.Equal(t, int32(1), fetches.Load(), "the answer is cached")
}

func TestFailedCapabilityLookupKeepsModelRequestsOnTheLegacyPath(t *testing.T) {
	var lookups, legacy, create int
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch requestTarget(req) {
		case "KiroRuntimeService.GetFeatureConfiguration":
			lookups++
			return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader(`{"message":"down"}`)), Header: http.Header{}}, nil
		case "KiroRuntimeService.GenerateAssistantResponse":
			legacy++
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(
				esFrame(append(esStringHeader(":message-type", "event"), esStringHeader(":event-type", "assistantResponseEvent")...), []byte(`{"content":"legacy"}`)))), Header: http.Header{}}, nil
		case "":
			create++
			return nil, fmt.Errorf("a failed lookup must not send the account to CreateResponse")
		}
		return nil, fmt.Errorf("unexpected call %s", req.URL)
	})
	c := NewKiroClient(&http.Client{Transport: rt})
	creds := fakeListCreds{token: "tok", region: "us-east-1", arn: "arn:x"}
	kreq, err := buildKiroRequest(&Config{}, &anthropicRequest{Model: "claude-sonnet-5", Messages: []anthropicMessage{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
	}})
	require.NoError(t, err)

	// With nothing known the engine's own fallback applies.
	assert.Equal(t, []kiroEvent{{Kind: evText, Text: "legacy"}}, sendAndCollect(t, c, creds, kreq))
	assert.Equal(t, 1, lookups)
	assert.Equal(t, 0, create)

	// Like the engine before a session's first model call, the next request
	// asks once more instead of waiting out the backoff.
	_ = sendAndCollect(t, c, creds, kreq)
	assert.Equal(t, 2, lookups, "one forced lookup per backoff period")
	_ = sendAndCollect(t, c, creds, kreq)
	assert.Equal(t, 2, lookups, "the forced lookup is not repeated")
	assert.Equal(t, 0, create)

	// A credential refresh clears the backoff while nothing is known, and
	// the lookup it frees is a fresh one: the backoff it leaves carries a
	// retry again.
	c.forgetCapabilities(capabilityKey(creds.accountID(), "arn:x"))
	_ = sendAndCollect(t, c, creds, kreq)
	assert.Equal(t, 3, lookups)
	_ = sendAndCollect(t, c, creds, kreq)
	assert.Equal(t, 4, lookups)
	_ = sendAndCollect(t, c, creds, kreq)
	assert.Equal(t, 4, lookups)
	_ = sendAndCollect(t, c, creds, kreq)
	assert.Equal(t, 4, lookups)

	// The same holds once the backoff lapses on its own: the lookup that
	// follows is a fresh one too.
	c.capsMu.Lock()
	c.caps[capabilityKey(creds.accountID(), "arn:x")].nextAsk = time.Time{}
	c.capsMu.Unlock()
	_ = sendAndCollect(t, c, creds, kreq)
	assert.Equal(t, 5, lookups)
	_ = sendAndCollect(t, c, creds, kreq)
	assert.Equal(t, 6, lookups)
	_ = sendAndCollect(t, c, creds, kreq)
	assert.Equal(t, 6, lookups)
}

func TestCredentialRefreshFreesTheRetryOfAnInFlightLookup(t *testing.T) {
	// A forced lookup that is still running when a credential refresh clears
	// the backoff must not spend the retry when it then fails.
	var lookups atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if requestTarget(req) != "KiroRuntimeService.GetFeatureConfiguration" {
			return nil, fmt.Errorf("unexpected call %s", req.URL)
		}
		if lookups.Add(1) == 2 {
			close(entered)
			<-release
		}
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}}, nil
	})
	c := NewKiroClient(&http.Client{Transport: rt})
	ctx := context.Background()
	key := capabilityKey("acc", "arn:x")

	c.capabilities(ctx, "tok", key, "us-east-1", "arn:x")
	inFlight := make(chan struct{})
	go func() {
		defer close(inFlight)
		c.capabilities(ctx, "tok", key, "us-east-1", "arn:x")
	}()
	<-entered

	// The refresh lands while the forced lookup is still running.
	c.forgetCapabilities(key)
	close(release)
	<-inFlight

	c.capabilities(ctx, "tok", key, "us-east-1", "arn:x")
	assert.Equal(t, int32(3), lookups.Load(), "the lookup after the refresh is not held back")
}

func TestForcedCapabilityLookupMovesTheNextModelRequestToCreateResponse(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch requestTarget(req) {
		case "KiroRuntimeService.GetFeatureConfiguration":
			if fail.Load() {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}}, nil
			}
			return featureConfigResponse(true), nil
		case "KiroRuntimeService.GenerateAssistantResponse":
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(
				esFrame(append(esStringHeader(":message-type", "event"), esStringHeader(":event-type", "assistantResponseEvent")...), []byte(`{"content":"legacy"}`)))), Header: http.Header{}}, nil
		case "":
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(bytes.NewReader(
				concatFrames(contentFrame("create"), metadataFrame("END_TURN"))))}, nil
		}
		return nil, fmt.Errorf("unexpected call %s", req.URL)
	})
	c := NewKiroClient(&http.Client{Transport: rt})
	creds := fakeListCreds{token: "tok", region: "us-east-1", arn: "arn:x"}
	kreq, err := buildKiroRequest(&Config{}, &anthropicRequest{Model: "claude-sonnet-5", Messages: []anthropicMessage{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
	}})
	require.NoError(t, err)

	// Nothing known yet: the legacy path.
	assert.Equal(t, []kiroEvent{{Kind: evText, Text: "legacy"}}, sendAndCollect(t, c, creds, kreq))

	// The runtime is back: the next model request asks again without the
	// backoff in between and takes the armed path.
	fail.Store(false)
	assert.Equal(t, []kiroEvent{{Kind: evText, Text: "create"}, {Kind: evMetadata, StopReason: "END_TURN"}},
		sendAndCollect(t, c, creds, kreq))
}

func TestAccountsSharingAProfileKeepTheirOwnRouting(t *testing.T) {
	// Two IdC users on one profile can sit in different experiment arms; the
	// answer cached for one must not choose the transport of the other.
	var mu sync.Mutex
	sent := map[string]string{} // by bearer token
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch requestTarget(req) {
		case "KiroRuntimeService.GetFeatureConfiguration":
			return featureConfigResponse(req.Header.Get("Authorization") == "Bearer tok-armed"), nil
		case "KiroRuntimeService.GenerateAssistantResponse":
			mu.Lock()
			sent[req.Header.Get("Authorization")] = "GenerateAssistantResponse"
			mu.Unlock()
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(
				esFrame(append(esStringHeader(":message-type", "event"), esStringHeader(":event-type", "assistantResponseEvent")...), []byte(`{"content":"legacy"}`)))), Header: http.Header{}}, nil
		case "":
			mu.Lock()
			sent[req.Header.Get("Authorization")] = "CreateResponse"
			mu.Unlock()
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
				Header: http.Header{"Content-Type": {"text/event-stream"}}}, nil
		}
		return nil, fmt.Errorf("unexpected call %s", req.URL)
	})
	c := NewKiroClient(&http.Client{Transport: rt})
	kreq, err := buildKiroRequest(&Config{}, &anthropicRequest{Model: "claude-sonnet-5", Messages: []anthropicMessage{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
	}})
	require.NoError(t, err)
	kreq.ProfileArn = "arn:shared"

	for _, id := range []string{"control", "armed", "control", "armed"} {
		stream, err := c.Send(context.Background(), fakeListCreds{id: id, token: "tok-" + id, region: "us-east-1", arn: "arn:shared"}, kreq, nil)
		require.NoError(t, err)
		_ = collectStream(t, stream)
	}
	assert.Equal(t, map[string]string{
		"Bearer tok-armed":   "CreateResponse",
		"Bearer tok-control": "GenerateAssistantResponse",
	}, sent)
}

func TestLastKnownCapabilitiesSurviveAFailedRefresh(t *testing.T) {
	var fail atomic.Bool
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if fail.Load() {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}}, nil
		}
		return featureConfigResponse(true), nil
	})
	c := NewKiroClient(&http.Client{Transport: rt})
	ctx := context.Background()
	armed := c.capabilities(ctx, "tok", "k", "us-east-1", "arn:x")
	require.True(t, armed.createResponse)

	// Expire the cached answer and make the next lookup fail.
	c.capsMu.Lock()
	c.caps["k"].nextAsk = time.Time{}
	c.capsMu.Unlock()
	fail.Store(true)
	assert.Equal(t, armed, c.capabilities(ctx, "tok", "k", "us-east-1", "arn:x"), "the last known answer keeps being served")
}

// ---------------------------------------------------------------------------
// Control plane and SSO-OIDC identity
// ---------------------------------------------------------------------------

func TestGetUsageSendsTheControlPlaneOperation(t *testing.T) {
	var req *http.Request
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req = r.Clone(r.Context())
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		writeJSON(w, http.StatusOK, map[string]any{
			"usageBreakdownList": []map[string]any{{"resourceType": "CREDIT", "currentUsage": 1, "usageLimit": 9}},
			"userInfo":           map[string]any{"email": "a@b.c", "userId": "u-1"},
		})
	}))
	t.Cleanup(srv.Close)
	client := &http.Client{Transport: &rewriteTransport{host: srv.URL[7:], scheme: "http"}}

	usage, err := (&KiroClient{client: client}).GetUsage(context.Background(), fakeListCreds{token: "tok", region: "us-east-1", arn: "arn:x"})
	require.NoError(t, err)
	assert.Equal(t, float64(8), usage.Credit.Remaining)
	assert.Equal(t, "a@b.c", usage.Email)
	assert.Equal(t, "u-1", usage.UserID)

	assert.Equal(t, "KiroControlPlaneBearerService.GetUsageLimits", requestTarget(req))
	assert.Equal(t, `{"profileArn":"arn:x","origin":"KIRO_CLI","isEmailRequired":true}`, body)
	assert.Equal(t, "attempt=1; max=1", requestHeader(req, "amz-sdk-request"))
	assert.Equal(t, kiroSDKControlPlane.userAgent(), req.Header.Get("User-Agent"))
	assert.Equal(t, "application/x-amz-json-1.0", requestHeader(req, "content-type"))
	assert.Empty(t, requestHeader(req, "x-amzn-codewhisperer-optout"), "only model requests opt out of content collection")
	assert.True(t, req.Close)
}

func TestPostOIDCSendsTheKiroCLIRustIdentity(t *testing.T) {
	var requests []*http.Request
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, r.Clone(r.Context()))
		bodies = append(bodies, string(body))
		if len(requests) == 1 {
			// A transient server failure is retried, like the SDK does.
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"server_error","error_description":"try again"}`))
			return
		}
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		_, _ = gz.Write([]byte(`{"accessToken":"a1","refreshToken":"r2","expiresIn":3600,"tokenType":"Bearer"}`))
		_ = gz.Close()
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(buf.Bytes())
	}))
	t.Cleanup(srv.Close)

	var out createTokenResp
	err := postOIDC(context.Background(), srv.Client(), srv.URL+"/token", createTokenRequest{
		ClientID: "cid", ClientSecret: "sec", GrantType: "refresh_token", RefreshToken: "rt",
	}, &out)
	require.NoError(t, err)
	assert.Equal(t, createTokenResp{AccessToken: "a1", RefreshToken: "r2", ExpiresIn: 3600, TokenType: "Bearer"}, out)

	require.Len(t, requests, 2, "a 5xx is retried")
	first := requests[0]
	assert.Equal(t, `{"clientId":"cid","clientSecret":"sec","grantType":"refresh_token","refreshToken":"rt"}`, bodies[0])
	assert.Equal(t, map[string]string{
		"user-agent":       kiroOIDCUserAgent(),
		"x-amz-user-agent": kiroOIDCUserAgent(),
		"amz-sdk-request":  "attempt=1; max=3",
		"accept":           "*/*",
		"accept-encoding":  "gzip",
		"content-type":     "application/json",
	}, withoutHeader(lowercased(first.Header), "amz-sdk-invocation-id"))
	assert.NoError(t, uuid.Validate(requestHeader(first, "amz-sdk-invocation-id")))
	assert.False(t, first.Close, "the Rust client keeps its connections")
	assert.Equal(t, "attempt=2; max=3", requestHeader(requests[1], "amz-sdk-request"))
}

func TestPostOIDCDoesNotRetryRejections(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Invalid refresh token provided"}`))
	}))
	t.Cleanup(srv.Close)

	err := postOIDC(context.Background(), srv.Client(), srv.URL+"/token",
		createTokenRequest{ClientID: "c", ClientSecret: "s", GrantType: "refresh_token", RefreshToken: "r"}, &createTokenResp{})
	require.Error(t, err)
	assert.Equal(t, 1, calls)
	assert.Contains(t, err.Error(), "400 Bad Request")
	assert.Contains(t, err.Error(), "invalid_grant")
	var status *oidcHTTPError
	require.ErrorAs(t, err, &status)
	assert.Equal(t, http.StatusBadRequest, status.code)
}

func TestStartLoginRegistersAsKiroCLI(t *testing.T) {
	var registered string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		registered = string(body)
		writeJSON(w, http.StatusOK, map[string]any{"clientId": "cid", "clientSecret": "sec", "clientSecretExpiresAt": 1})
	}))
	t.Cleanup(srv.Close)

	m := newLoginManager(&http.Client{Transport: &rewriteTransport{host: srv.URL[7:], scheme: "http"}})
	_, _, err := m.startLogin(context.Background(), "https://org.awsapps.com/start", "us-east-1", "", "http://localhost:27890/oauth/callback")
	require.NoError(t, err)
	assert.Equal(t, `{"clientName":"Kiro CLI","clientType":"public",`+
		`"scopes":["codewhisperer:completions","codewhisperer:analysis","codewhisperer:conversations"],`+
		`"grantTypes":["authorization_code","refresh_token"],`+
		`"redirectUris":["http://localhost:27890/oauth/callback"],"issuerUrl":"https://org.awsapps.com/start"}`, registered)
}

// ---------------------------------------------------------------------------
// Transport
// ---------------------------------------------------------------------------

func TestHTTPClientSpeaksHTTP11ToAnHTTP2Server(t *testing.T) {
	var protos []string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protos = append(protos, r.Proto)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	// Trust the test server's certificate; the protocol set is what newHTTPClient built.
	tr := newHTTPClient("").Transport.(*http.Transport).Clone()
	tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	resp, err := (&http.Client{Transport: tr}).Get(srv.URL)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, []string{"HTTP/1.1"}, protos)
}

func TestNewKiroClientDropsContentEncodingOffering(t *testing.T) {
	base := newHTTPClient("http://127.0.0.1:9")
	c := NewKiroClient(base)

	kiro := c.client.Transport.(*http.Transport)
	assert.True(t, kiro.DisableCompression, "the Node client sends no Accept-Encoding")
	proxyURL, err := kiro.Proxy(nil)
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:9", proxyURL.String(), "the caller's proxy setting is kept")
	assert.False(t, base.Transport.(*http.Transport).DisableCompression, "the caller's client is left alone")

	// A caller's own RoundTripper cannot be adjusted and is used as is.
	custom := &rewriteTransport{}
	assert.Same(t, custom, NewKiroClient(&http.Client{Transport: custom}).client.Transport)
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func collectStream(t *testing.T, stream *kiroStream) []kiroEvent {
	t.Helper()
	defer stream.Close()
	var out []kiroEvent
	for {
		ev, err := stream.Recv()
		if err == io.EOF {
			return out
		}
		require.NoError(t, err)
		out = append(out, *ev)
	}
}

// sendAndCollect sends one model request and returns every event of its
// stream.
func sendAndCollect(t *testing.T, c *KiroClient, creds kiroCredentials, kreq *kiroRequest) []kiroEvent {
	t.Helper()
	stream, err := c.Send(context.Background(), creds, kreq, nil)
	require.NoError(t, err)
	return collectStream(t, stream)
}

// headerValue returns the first value of the named header whatever casing it
// was sent with.
func headerValue(h http.Header, name string) string {
	for key, values := range h {
		if strings.EqualFold(key, name) && len(values) > 0 {
			return values[0]
		}
	}
	return ""
}

func featureConfigResponse(armed bool) *http.Response {
	body := featureConfigurationBody(armed)
	return &http.Response{
		StatusCode:    http.StatusOK,
		Status:        "200 OK",
		Header:        http.Header{"Content-Type": {"application/x-amz-json-1.0"}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

func lowercased(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for name, values := range h {
		for _, v := range values {
			out[strings.ToLower(name)] = v
		}
	}
	// The transport owns these two; they are asserted separately.
	delete(out, "host")
	delete(out, "content-length")
	return out
}

func withoutHeader(h map[string]string, name string) map[string]string {
	delete(h, name)
	return h
}

func sortStrings(s []string) {
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
}
