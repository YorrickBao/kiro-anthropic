package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMapModel(t *testing.T) {
	cases := map[string]string{
		"":                           "auto",
		"auto":                       "auto",
		"claude-opus-4.8":            "claude-opus-4.8", // known passthrough
		"claude-opus-4-8-20260101":   "claude-opus-4.8", // keyword: opus
		"claude-3-5-sonnet-20241022": "claude-sonnet-4.5",
		"claude-3-5-haiku-latest":    "claude-haiku-4.5",
		"gpt-4o":                     "gpt-4o", // unknown: sent as named
		"kimi-k3":                    "kimi-k3",
		"some-model-1.2":             "some-model-1.2", // dotted -> passthrough
		"glm-5":                      "glm-5",
	}
	for in, want := range cases {
		assert.Equalf(t, want, mapModel(in), "mapModel(%q)", in)
	}
}

func TestVersionRank(t *testing.T) {
	assert.Equal(t, []int{4, 8}, versionRank("claude-opus-4.8"))
	assert.Equal(t, []int{2, 5}, versionRank("minimax-m2.5"))
	assert.Equal(t, []int{3}, versionRank("qwen3-coder-next"))
	assert.Empty(t, versionRank("auto"))
}

func TestResolveModel(t *testing.T) {
	claude := []kiroModelInfo{
		{ModelID: "claude-opus-4.5"}, {ModelID: "claude-opus-4.8"},
		{ModelID: "claude-sonnet-4.5"}, {ModelID: "claude-haiku-4.5"},
	}
	gpt := []kiroModelInfo{
		{ModelID: "gpt-5.6-sol"}, {ModelID: "gpt-5.6-terra"}, {ModelID: "gpt-5.6-luna"},
	}
	glm := []kiroModelInfo{
		{ModelID: "glm-5"}, {ModelID: "deepseek-3.2"},
		{ModelID: "minimax-m2.5"}, {ModelID: "qwen3-coder-next"},
	}
	mixed := append(append([]kiroModelInfo{}, claude...), gpt...)

	cases := []struct {
		name   string
		query  string
		models []kiroModelInfo
		want   string // "" means ok=false
	}{
		{"exact id", "claude-opus-4.8", claude, "claude-opus-4.8"},
		{"exact id case-insensitive", "CLAUDE-OPUS-4.8", claude, "claude-opus-4.8"},
		{"model name match", "Opus 4.8", []kiroModelInfo{{ModelID: "claude-opus-4.8", ModelName: "Opus 4.8"}}, "claude-opus-4.8"},
		{"opus keyword", "anything-opus", claude, "claude-opus-4.8"},
		{"dated sonnet name", "claude-3-5-sonnet-20241022", claude, "claude-sonnet-4.5"},
		{"haiku keyword", "claude-3-haiku", claude, "claude-haiku-4.5"},
		{"bare claude picks highest", "claude", claude, "claude-opus-4.8"},
		{"gpt exact", "gpt-5.6-sol", gpt, "gpt-5.6-sol"},
		{"gpt keyword tie -> lexicographic", "gpt-4o", gpt, "gpt-5.6-terra"},
		{"glm exact", "glm-5", glm, "glm-5"},
		{"deepseek keyword", "deepseek-chat", glm, "deepseek-3.2"},
		{"qwen keyword", "qwen-2.5", glm, "qwen3-coder-next"},
		{"mixed claude", "claude-sonnet-4.5", mixed, "claude-sonnet-4.5"},
		{"mixed gpt", "gpt-5.6-luna", mixed, "gpt-5.6-luna"},
		{"claude query on gpt-only -> no match", "claude-sonnet-4.5", gpt, ""},
		{"gpt query on claude-only -> no match", "gpt-4o", claude, ""},
		{"unknown id never passes through", "some-bogus-9.9", claude, ""},
		{"auto with flagged default", "auto", []kiroModelInfo{{ModelID: "a"}, {ModelID: "b", Default: true}}, "b"},
		{"auto no default -> first", "auto", claude, "claude-opus-4.5"},
		{"empty -> first", "", claude, "claude-opus-4.5"},
		{"empty list -> no match", "claude-opus-4.8", nil, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, _, ok := resolveModel(c.query, c.models)
			if c.want == "" {
				assert.False(t, ok, "expected no match for %q", c.query)
				return
			}
			require.True(t, ok, "expected match %q for %q", c.want, c.query)
			assert.Equal(t, c.want, got)
		})
	}
}

// TestResolveModelTierAndLegacy covers the selection semantics added on review:
// flagship-tier preference on version ties, LEGACY filtering, and trimmed exact
// matching.
func TestResolveModelTierAndLegacy(t *testing.T) {
	// Tied versions: a bare "claude" prefers the opus flagship, not the
	// lexicographic sonnet.
	tied := []kiroModelInfo{
		{ModelID: "claude-opus-4.5"}, {ModelID: "claude-sonnet-4.5"}, {ModelID: "claude-haiku-4.5"},
	}
	got, _, ok := resolveModel("claude", tied)
	require.True(t, ok)
	assert.Equal(t, "claude-opus-4.5", got, "bare claude prefers opus on a version tie")

	// LEGACY models lose to active ones even at a higher version.
	mixed := []kiroModelInfo{
		{ModelID: "claude-opus-4.8", Status: "ACTIVE"},
		{ModelID: "claude-opus-4.9-preview", Status: "LEGACY"},
	}
	got, _, ok = resolveModel("opus", mixed)
	require.True(t, ok)
	assert.Equal(t, "claude-opus-4.8", got, "LEGACY must not win over an active model")

	// auto with no flagged default avoids a legacy models[0].
	autoList := []kiroModelInfo{
		{ModelID: "claude-haiku-4.5", Status: "LEGACY"},
		{ModelID: "claude-opus-4.8", Status: "ACTIVE"},
	}
	got, _, ok = resolveModel("auto", autoList)
	require.True(t, ok)
	assert.Equal(t, "claude-opus-4.8", got, "auto avoids the legacy first entry")

	// A whitespace-padded exact id matches exactly (no fallthrough to family).
	got, _, ok = resolveModel("  claude-opus-4.8  ", []kiroModelInfo{{ModelID: "claude-opus-4.8"}, {ModelID: "claude-opus-4.9"}})
	require.True(t, ok)
	assert.Equal(t, "claude-opus-4.8", got, "padded exact id must match exactly")
}

// buildKiroRequestWithModelAndConversationID must stamp the explicit modelId on
// every user turn (current, system preamble, each history user turn) and never
// use areq.Model.
func TestBuildKiroRequestWithModelAndConversationID(t *testing.T) {
	const custom = "gpt-5.6-sol"
	areq := &anthropicRequest{
		Model:  "claude-opus-4.8", // must be ignored in favor of the explicit id
		System: json.RawMessage(`"sys"`),
		Messages: []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"hi"`)},
			{Role: "assistant", Content: json.RawMessage(`"hello"`)},
			{Role: "user", Content: json.RawMessage(`"again"`)},
		},
	}
	k, err := buildKiroRequestWithModelAndConversationID(&Config{}, areq, custom, "test-conversation-id")
	require.NoError(t, err)

	assert.Equal(t, "test-conversation-id", k.ConversationState.ConversationID)
	assert.Equal(t, custom, k.ConversationState.CurrentMessage.UserInputMessage.ModelID)

	// history layout: [preamble-user, preamble-assistant, user-hi, assistant-hello]
	hist := k.ConversationState.History
	require.Len(t, hist, 4)
	require.NotNil(t, hist[0].UserInputMessage)
	assert.Equal(t, custom, hist[0].UserInputMessage.ModelID, "preamble user turn")
	require.NotNil(t, hist[1].AssistantResponseMessage)
	require.NotNil(t, hist[2].UserInputMessage)
	assert.Equal(t, custom, hist[2].UserInputMessage.ModelID, "history user turn")
	require.NotNil(t, hist[3].AssistantResponseMessage)
}

// When the last message is an assistant prefill, the synthesized current user
// turn carries the explicit modelId.
func TestBuildKiroRequestWithModelAndConversationIDPrefill(t *testing.T) {
	const custom = "glm-5"
	areq := &anthropicRequest{
		Messages: []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"hi"`)},
			{Role: "assistant", Content: json.RawMessage(`"partial"`)},
		},
	}
	k, err := buildKiroRequestWithModelAndConversationID(&Config{}, areq, custom, "test-conversation-id")
	require.NoError(t, err)
	assert.Equal(t, "test-conversation-id", k.ConversationState.ConversationID)
	assert.Equal(t, custom, k.ConversationState.CurrentMessage.UserInputMessage.ModelID)
}

func TestShortenToolName(t *testing.T) {
	short := "do_thing"
	assert.Equal(t, short, shortenToolName(short), "short name unchanged")

	long := strings.Repeat("mcp_long_tool_name_", 6) // > 64 chars
	assert.Greater(t, len(long), maxKiroToolName)
	got := shortenToolName(long)
	assert.LessOrEqual(t, len(got), maxKiroToolName, "shortened fits the limit")
	assert.Equal(t, got, shortenToolName(long), "deterministic")
	assert.NotEqual(t, got, shortenToolName(long+"_different"), "distinct long names shorten distinctly")
	assert.Equal(t, got, shortenToolName(got), "idempotent on already-short names")

	m := toolNameMapFor([]anthropicTool{{Name: long}, {Name: short}})
	assert.Equal(t, long, m[got], "map restores the original")
	_, present := m[short]
	assert.False(t, present, "short names are not in the map")
}

func TestBuildKiroRequestShortensToolNames(t *testing.T) {
	long := strings.Repeat("mcp_tool_name_", 6) // > 64 chars
	areq := &anthropicRequest{
		Model: "auto",
		Tools: []anthropicTool{{Name: long, InputSchema: json.RawMessage(`{"type":"object"}`)}},
		Messages: []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"go"`)},
			{Role: "assistant", Content: json.RawMessage(fmt.Sprintf(`[{"type":"tool_use","id":"tu1","name":%q,"input":{}}]`, long))},
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"tu1","content":"ok"}]`)},
		},
	}
	k, err := buildKiroRequest(&Config{}, areq)
	require.NoError(t, err)

	cur := k.ConversationState.CurrentMessage.UserInputMessage
	require.NotNil(t, cur.UserInputMessageContext)
	require.Len(t, cur.UserInputMessageContext.Tools, 1)
	defName := cur.UserInputMessageContext.Tools[0].ToolSpecification.Name
	assert.NotEqual(t, long, defName, "tool definition name shortened")
	assert.LessOrEqual(t, len(defName), maxKiroToolName)

	// The history assistant tool_use name is shortened to the same value.
	am := k.ConversationState.History[1].AssistantResponseMessage
	require.NotNil(t, am)
	require.Len(t, am.ToolUses, 1)
	assert.Equal(t, defName, am.ToolUses[0].Name, "history tool_use name shortened consistently")
}

func TestBlockAssemblerRestoresShortenedToolName(t *testing.T) {
	long := strings.Repeat("mcp_tool_", 9) // > 64 chars
	short := shortenToolName(long)
	require.Less(t, len(short), len(long))

	a := newBlockAssembler(nil, map[string]string{short: long})
	_ = a.addToolUse(&kiroEvent{Kind: evToolUse, ToolUseID: "t1", ToolName: short, ToolInput: `{}`})
	_ = a.addToolUse(&kiroEvent{Kind: evToolUse, ToolUseID: "t1", ToolStop: true})
	for _, b := range a.blocks {
		if b.Type == "tool_use" {
			assert.Equal(t, long, b.Name, "assembler restored the original tool name")
			return
		}
	}
	t.Fatal("no tool_use block produced")
}

func TestMediaTypeToKiroImageFormat(t *testing.T) {
	ok := map[string]string{
		"image/png": "png", "image/jpeg": "jpeg", "image/jpg": "jpeg",
		"image/gif": "gif", "image/webp": "webp", "IMAGE/PNG": "png", " image/png ": "png",
	}
	for mt, want := range ok {
		got, valid := mediaTypeToKiroImageFormat(mt)
		assert.Truef(t, valid, "mediaTypeToKiroImageFormat(%q) should be valid", mt)
		assert.Equalf(t, want, got, "mediaTypeToKiroImageFormat(%q)", mt)
	}
	for _, mt := range []string{"", "image/svg+xml", "text/plain"} {
		_, valid := mediaTypeToKiroImageFormat(mt)
		assert.Falsef(t, valid, "mediaTypeToKiroImageFormat(%q) should be invalid", mt)
	}
}

func TestConvertImage(t *testing.T) {
	b := anthropicContentBlock{Type: "image", Source: &anthropicImageSource{
		Type: "base64", MediaType: "image/png", Data: "QUJD"}}
	img, ok := convertImage(b)
	require.True(t, ok)
	assert.Equal(t, "png", img.Format)
	assert.Equal(t, "QUJD", img.Source.Bytes)

	// url source (no data) -> skipped
	_, ok = convertImage(anthropicContentBlock{Type: "image",
		Source: &anthropicImageSource{Type: "url", URL: "http://x/y.png"}})
	assert.False(t, ok, "url image should be skipped")

	// unsupported media type -> skipped
	_, ok = convertImage(anthropicContentBlock{Type: "image",
		Source: &anthropicImageSource{Type: "base64", MediaType: "image/svg+xml", Data: "QQ=="}})
	assert.False(t, ok, "svg image should be skipped")
}

func TestRequestedEffort(t *testing.T) {
	assert.Equal(t, "high", requestedEffort(&anthropicRequest{
		OutputConfig: &anthropicOutputConfig{Effort: "high"}, ReasoningEffort: "low"}),
		"output_config.effort should win")
	assert.Equal(t, "medium", requestedEffort(&anthropicRequest{ReasoningEffort: "medium"}),
		"reasoning_effort fallback")
	assert.Equal(t, "", requestedEffort(&anthropicRequest{}))
}

func TestNormalizeToolInput(t *testing.T) {
	assert.Equal(t, `{}`, string(normalizeToolInput("")), "empty should be {}")
	assert.Equal(t, `{"a":1}`, string(normalizeToolInput(`{"a":1}`)), "valid json should pass through")

	got := normalizeToolInput("not json")
	var m map[string]string
	require.NoError(t, json.Unmarshal(got, &m))
	assert.Equal(t, "not json", m["_raw"], "invalid json should be wrapped")
}

// objectToolInput must keep real objects and coerce anything else to {} so the
// Kiro runtime never sees "Invalid tool use format".
func TestObjectToolInput(t *testing.T) {
	cases := map[string]string{
		"":              `{}`,
		"null":          `{}`,
		"{}":            `{}`,
		`{"a":1}`:       `{"a":1}`,
		"  {\"a\":1}  ": `{"a":1}`,
		"[]":            `{}`, // array is not an object
		`"str"`:         `{}`, // scalar string
		"42":            `{}`, // number
		"true":          `{}`,
		"not json":      `{}`,
		`{"a":}`:        `{}`, // malformed object
	}
	for in, want := range cases {
		assert.Equal(t, want, string(objectToolInput(json.RawMessage(in))), "input %q", in)
	}
}

// A tool_use echoed back with a null/missing input must still serialize as a
// valid object input on the way to Kiro.
func TestBuildKiroRequestToolUseInputCoerced(t *testing.T) {
	areq := &anthropicRequest{
		Model: "claude-opus-4.8",
		Messages: []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"go"`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"tu1","name":"noargs","input":null}]`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"tu1","content":"ok"}]`)},
		},
	}
	k, err := buildKiroRequest(&Config{}, areq)
	require.NoError(t, err)
	require.Len(t, k.ConversationState.History, 2)
	am := k.ConversationState.History[1].AssistantResponseMessage
	require.NotNil(t, am)
	require.Len(t, am.ToolUses, 1)
	assert.Equal(t, `{}`, string(am.ToolUses[0].Input), "null input must be coerced to {}")
}

func TestExtractText(t *testing.T) {
	assert.Equal(t, "hi", extractText(json.RawMessage(`"hi"`)))
	assert.Equal(t, "ab", extractText(json.RawMessage(`[{"type":"text","text":"a"},{"type":"text","text":"b"}]`)))
	assert.Equal(t, "", extractText(nil))
}

func TestConvertToolResult(t *testing.T) {
	// string content
	tr, images := convertToolResult(anthropicContentBlock{Type: "tool_result", ToolUseID: "t1",
		Content: json.RawMessage(`"result text"`)})
	assert.Equal(t, "t1", tr.ToolUseID)
	assert.Equal(t, "success", tr.Status)
	require.Len(t, tr.Content, 1)
	assert.Equal(t, "result text", tr.Content[0].Text)
	assert.Empty(t, images)

	// error flag
	tr, _ = convertToolResult(anthropicContentBlock{Type: "tool_result", ToolUseID: "t2",
		IsError: true, Content: json.RawMessage(`"boom"`)})
	assert.Equal(t, "error", tr.Status, "is_error should map to error status")

	// array of text blocks
	tr, _ = convertToolResult(anthropicContentBlock{Type: "tool_result", ToolUseID: "t3",
		Content: json.RawMessage(`[{"type":"text","text":"x"}]`)})
	require.Len(t, tr.Content, 1)
	assert.Equal(t, "x", tr.Content[0].Text)

	// A picture leaves the text-only result for the caller, in either form a
	// client sends it, and the result notes it in place.
	for _, content := range []string{
		`[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QQ=="}}]`,
		`[{"type":"image","data":"QQ==","media_type":"image/png"}]`,
	} {
		tr, images := convertToolResult(anthropicContentBlock{Type: "tool_result", ToolUseID: "t4",
			Content: json.RawMessage(content)})
		require.Len(t, images, 1, content)
		assert.Equal(t, kiroImage{Format: "png", Source: kiroImageSource{Bytes: "QQ=="}}, images[0], content)
		require.Len(t, tr.Content, 1, content)
		assert.Equal(t, toolImageAttached, tr.Content[0].Text, content)
	}

	// a picture that cannot be read is omitted
	tr, images = convertToolResult(anthropicContentBlock{Type: "tool_result", ToolUseID: "t5",
		Content: json.RawMessage(`[{"type":"image","source":{"type":"base64","media_type":"image/bmp","data":"QQ=="}}]`)})
	assert.Empty(t, images)
	require.Len(t, tr.Content, 1)
	assert.Equal(t, "[unsupported image omitted]", tr.Content[0].Text)

	// other non-text blocks -> preserved as JSON, not dropped
	tr, _ = convertToolResult(anthropicContentBlock{Type: "tool_result", ToolUseID: "t6",
		Content: json.RawMessage(`[{"type":"json","value":1}]`)})
	require.Len(t, tr.Content, 1)
	assert.Empty(t, tr.Content[0].Text)
	assert.Contains(t, string(tr.Content[0].JSON), "json")
}

func TestBuildKiroRequestBasic(t *testing.T) {
	areq := &anthropicRequest{
		Model:    "claude-opus-4.8",
		System:   json.RawMessage(`"you are helpful"`),
		Messages: []anthropicMessage{{Role: "user", Content: json.RawMessage(`"hello"`)}},
	}
	k, err := buildKiroRequest(&Config{AgentMode: "vibe"}, areq)
	require.NoError(t, err)
	assert.Equal(t, "MANUAL", k.ConversationState.ChatTriggerType)
	assert.Equal(t, "vibe", k.AgentMode)
	// The top-level systemPrompt field must not be modeled (it 400s), so the
	// marshaled body must not contain it.
	raw, err := json.Marshal(k)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), `"systemPrompt"`, "systemPrompt must be omitted from the wire body")

	um := k.ConversationState.CurrentMessage.UserInputMessage
	require.NotNil(t, um)
	assert.Equal(t, "hello", um.Content)
	assert.Equal(t, "claude-opus-4.8", um.ModelID)
	assert.Equal(t, kiroOrigin, um.Origin)

	// The system prompt is injected as a leading user/assistant turn pair in
	// history, since the runtime honors it there but rejects the top-level field.
	require.Len(t, k.ConversationState.History, 2, "system prompt should add a leading turn pair")
	spUser := k.ConversationState.History[0].UserInputMessage
	require.NotNil(t, spUser)
	assert.Equal(t, "you are helpful", spUser.Content)
	require.NotNil(t, k.ConversationState.History[1].AssistantResponseMessage, "preamble needs an assistant ack")
}

func TestBuildKiroRequestMultiTurnAndTools(t *testing.T) {
	areq := &anthropicRequest{
		Model: "claude-opus-4.8",
		Tools: []anthropicTool{{Name: "get_weather", Description: "w",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`)}},
		Messages: []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"weather?"`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"tu1","name":"get_weather","input":{"city":"NYC"}}]`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"tu1","content":"sunny"}]`)},
		},
	}
	k, err := buildKiroRequest(&Config{}, areq)
	require.NoError(t, err)

	// current = last user (tool_result)
	cur := k.ConversationState.CurrentMessage.UserInputMessage
	require.NotNil(t, cur)
	require.NotNil(t, cur.UserInputMessageContext)
	require.Len(t, cur.UserInputMessageContext.ToolResults, 1)
	assert.Equal(t, "tu1", cur.UserInputMessageContext.ToolResults[0].ToolUseID)

	// tools attached to current message
	require.Len(t, cur.UserInputMessageContext.Tools, 1)
	assert.Equal(t, "get_weather", cur.UserInputMessageContext.Tools[0].ToolSpecification.Name)

	// history: [user, assistant] and starts with user
	require.Len(t, k.ConversationState.History, 2)
	assert.NotNil(t, k.ConversationState.History[0].UserInputMessage, "history should start with a user turn")

	am := k.ConversationState.History[1].AssistantResponseMessage
	require.NotNil(t, am)
	require.Len(t, am.ToolUses, 1)
	assert.Equal(t, "tu1", am.ToolUses[0].ToolUseID)
}

func TestBuildKiroRequestImage(t *testing.T) {
	areq := &anthropicRequest{
		Model: "claude-opus-4.8",
		Messages: []anthropicMessage{{Role: "user", Content: json.RawMessage(
			`[{"type":"text","text":"what is this"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}}]`)}},
	}
	k, err := buildKiroRequest(&Config{}, areq)
	require.NoError(t, err)
	um := k.ConversationState.CurrentMessage.UserInputMessage
	require.Len(t, um.Images, 1)
	assert.Equal(t, "png", um.Images[0].Format)
	assert.Equal(t, "QUJD", um.Images[0].Source.Bytes)
}

func TestBuildKiroRequestEmptyMessages(t *testing.T) {
	_, err := buildKiroRequest(&Config{}, &anthropicRequest{})
	assert.Error(t, err, "expected error for empty messages")
}

// When the last message is an assistant turn (prefill), the current message is
// synthesized as a minimal user turn and everything goes into history.
func TestBuildKiroRequestAssistantLast(t *testing.T) {
	areq := &anthropicRequest{
		Model: "claude-opus-4.8",
		Messages: []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"hi"`)},
			{Role: "assistant", Content: json.RawMessage(`"partial answer"`)},
		},
	}
	k, err := buildKiroRequest(&Config{}, areq)
	require.NoError(t, err)

	cur := k.ConversationState.CurrentMessage.UserInputMessage
	require.NotNil(t, cur)
	assert.Equal(t, " ", cur.Content)
	assert.Equal(t, "claude-opus-4.8", cur.ModelID)

	require.Len(t, k.ConversationState.History, 2)
	assert.NotNil(t, k.ConversationState.History[0].UserInputMessage, "history[0] should be the user turn")
	am := k.ConversationState.History[1].AssistantResponseMessage
	require.NotNil(t, am)
	assert.Equal(t, "partial answer", am.Content)
}

// --- blockAssembler ---

func TestBlockAssemblerText(t *testing.T) {
	a := newBlockAssembler(nil, nil)
	_ = a.addText("Hello")
	_ = a.addText(" world")
	_ = a.closeOpen()
	require.Len(t, a.blocks, 1)
	assert.Equal(t, "text", a.blocks[0].Type)
	assert.Equal(t, "Hello world", a.blocks[0].Text)
	assert.Equal(t, "end_turn", a.stopReason())
}

func TestBlockAssemblerToolUse(t *testing.T) {
	a := newBlockAssembler(nil, nil)
	_ = a.addToolUse(&kiroEvent{Kind: evToolUse, ToolUseID: "t1", ToolName: "get_weather", ToolInput: `{"city":`})
	_ = a.addToolUse(&kiroEvent{Kind: evToolUse, ToolUseID: "t1", ToolInput: `"NYC"}`, ToolStop: true})
	require.Len(t, a.blocks, 1)
	b := a.blocks[0]
	assert.Equal(t, "tool_use", b.Type)
	assert.Equal(t, "t1", b.ID)
	assert.Equal(t, "get_weather", b.Name)
	assert.Equal(t, `{"city":"NYC"}`, string(b.Input))
	assert.Equal(t, "tool_use", a.stopReason())
}

func TestBlockAssemblerTextThenTool(t *testing.T) {
	a := newBlockAssembler(nil, nil)
	_ = a.addText("Answer:")
	_ = a.addToolUse(&kiroEvent{Kind: evToolUse, ToolUseID: "t9", ToolName: "f", ToolInput: `{}`, ToolStop: true})
	_ = a.closeOpen()
	require.Len(t, a.blocks, 2)
	assert.Equal(t, "text", a.blocks[0].Type)
	assert.Equal(t, "tool_use", a.blocks[1].Type)
}

func TestBlockAssemblerSSEEvents(t *testing.T) {
	var events []string
	emit := func(event string, data any) error {
		events = append(events, event)
		return nil
	}
	a := newBlockAssembler(emit, nil)
	_ = a.addText("hi")
	_ = a.closeOpen()
	assert.Equal(t, []string{"content_block_start", "content_block_delta", "content_block_stop"}, events)
}

func TestBlockAssemblerToolUseSSE(t *testing.T) {
	type rec struct {
		name string
		data map[string]any
	}
	var got []rec
	emit := func(name string, data any) error {
		got = append(got, rec{name, data.(map[string]any)})
		return nil
	}
	a := newBlockAssembler(emit, nil)
	_ = a.addToolUse(&kiroEvent{Kind: evToolUse, ToolUseID: "t1", ToolName: "get_weather",
		ToolInput: `{"city":"NYC"}`, ToolStop: true})

	require.Len(t, got, 3)
	assert.Equal(t, "content_block_start", got[0].name)
	cb, _ := got[0].data["content_block"].(map[string]any)
	require.NotNil(t, cb)
	assert.Equal(t, "tool_use", cb["type"])
	assert.Equal(t, "t1", cb["id"])
	assert.Equal(t, "get_weather", cb["name"])

	assert.Equal(t, "content_block_delta", got[1].name)
	delta, _ := got[1].data["delta"].(map[string]any)
	require.NotNil(t, delta)
	assert.Equal(t, "input_json_delta", delta["type"])
	assert.Equal(t, `{"city":"NYC"}`, delta["partial_json"])

	assert.Equal(t, "content_block_stop", got[2].name)
}

func TestEstimateTokens(t *testing.T) {
	cases := map[int]int{0: 0, -5: 0, 1: 1, 4: 1, 5: 2, 8: 2, 9: 3}
	for in, want := range cases {
		assert.Equalf(t, want, estimateTokens(in), "estimateTokens(%d)", in)
	}
}

// --- extended thinking / reasoning ---

func TestRequestedEffortThinking(t *testing.T) {
	// thinking disabled -> minimize sentinel
	assert.Equal(t, effortMinimize, requestedEffort(&anthropicRequest{Thinking: &anthropicThinking{Type: "disabled"}}),
		"disabled thinking -> minimize sentinel")
	// thinking enabled -> default (empty = top out)
	assert.Equal(t, "", requestedEffort(&anthropicRequest{Thinking: &anthropicThinking{Type: "enabled", BudgetTokens: 5000}}),
		"enabled thinking -> empty")
	// explicit effort still wins over the thinking toggle
	assert.Equal(t, "high", requestedEffort(&anthropicRequest{
		OutputConfig: &anthropicOutputConfig{Effort: "high"},
		Thinking:     &anthropicThinking{Type: "disabled"}}),
		"explicit effort should win")
	// suppression flag
	assert.True(t, thinkingSuppressed(&anthropicRequest{Thinking: &anthropicThinking{Type: "disabled"}}),
		"disabled thinking should be suppressed")
	assert.False(t, thinkingSuppressed(&anthropicRequest{Thinking: &anthropicThinking{Type: "enabled"}}),
		"enabled thinking should not be suppressed")
	assert.False(t, thinkingSuppressed(&anthropicRequest{}),
		"absent thinking should not be suppressed")
}

func TestBlockAssemblerReasoning(t *testing.T) {
	a := newBlockAssembler(nil, nil)
	_ = a.addReasoning(&kiroEvent{Kind: evReasoning, ReasoningText: "let me "})
	_ = a.addReasoning(&kiroEvent{Kind: evReasoning, ReasoningText: "think"})
	_ = a.addReasoning(&kiroEvent{Kind: evReasoning, ReasoningSignature: "SIG=="})
	_ = a.addText("answer")
	_ = a.closeOpen()
	require.Len(t, a.blocks, 2)
	assert.Equal(t, "thinking", a.blocks[0].Type)
	assert.Equal(t, "let me think", a.blocks[0].Thinking)
	assert.Equal(t, "SIG==", a.blocks[0].Signature)
	assert.Equal(t, "text", a.blocks[1].Type)
	assert.Equal(t, "answer", a.blocks[1].Text)
	// thinking precedes text and is not a tool turn
	assert.Equal(t, "end_turn", a.stopReason())
}

func TestBlockAssemblerStopReason(t *testing.T) {
	// 1. tool_use inferred from sawToolUse when no authoritative reason.
	a := newBlockAssembler(nil, nil)
	_ = a.addToolUse(&kiroEvent{Kind: evToolUse, ToolUseID: "t", ToolName: "f"})
	_ = a.addToolUse(&kiroEvent{Kind: evToolUse, ToolUseID: "t", ToolStop: true})
	_ = a.closeOpen()
	assert.Equal(t, "tool_use", a.stopReason(), "inferred tool_use")

	// 2. authoritative metadataEvent.stopReason wins over the guess.
	a.setStopReason("MAX_TOKENS")
	assert.Equal(t, "max_tokens", a.stopReason(), "authoritative should win")

	// 3. unknown backend value is ignored -> fallback still applies.
	a2 := newBlockAssembler(nil, nil)
	_ = a2.addText("hi")
	_ = a2.closeOpen()
	a2.setStopReason("WHATEVER")
	assert.Equal(t, "end_turn", a2.stopReason(), "unknown reason should fall back")
}

func TestBlockAssemblerReasoningSSE(t *testing.T) {
	type rec struct {
		name string
		data map[string]any
	}
	var got []rec
	emit := func(name string, data any) error {
		got = append(got, rec{name, data.(map[string]any)})
		return nil
	}
	a := newBlockAssembler(emit, nil)
	_ = a.addReasoning(&kiroEvent{Kind: evReasoning, ReasoningText: "hmm"})
	_ = a.addReasoning(&kiroEvent{Kind: evReasoning, ReasoningSignature: "SIG=="})
	_ = a.closeOpen()
	// content_block_start(thinking) -> thinking_delta -> signature_delta -> stop
	require.Len(t, got, 4)
	cb := got[0].data["content_block"].(map[string]any)
	assert.Equal(t, "content_block_start", got[0].name)
	assert.Equal(t, "thinking", cb["type"])

	d1 := got[1].data["delta"].(map[string]any)
	assert.Equal(t, "content_block_delta", got[1].name)
	assert.Equal(t, "thinking_delta", d1["type"])
	assert.Equal(t, "hmm", d1["thinking"])

	d2 := got[2].data["delta"].(map[string]any)
	assert.Equal(t, "content_block_delta", got[2].name)
	assert.Equal(t, "signature_delta", d2["type"])
	assert.Equal(t, "SIG==", d2["signature"])

	assert.Equal(t, "content_block_stop", got[3].name)
}

func TestBlockAssemblerReasoningSuppressed(t *testing.T) {
	a := newBlockAssembler(nil, nil)
	a.emitThinking = false
	_ = a.addReasoning(&kiroEvent{Kind: evReasoning, ReasoningText: "secret"})
	_ = a.addReasoning(&kiroEvent{Kind: evReasoning, ReasoningSignature: "SIG=="})
	_ = a.addText("answer")
	_ = a.closeOpen()
	require.Len(t, a.blocks, 1)
	assert.Equal(t, "text", a.blocks[0].Type)
}

func TestBlockAssemblerRedactedThinking(t *testing.T) {
	var events []string
	emit := func(name string, _ any) error { events = append(events, name); return nil }
	a := newBlockAssembler(emit, nil)
	_ = a.addReasoning(&kiroEvent{Kind: evReasoning, ReasoningRedacted: "REDACTED=="})
	_ = a.closeOpen()
	require.Len(t, a.blocks, 1)
	assert.Equal(t, "redacted_thinking", a.blocks[0].Type)
	assert.Equal(t, "REDACTED==", a.blocks[0].Data)
	// redacted reasoning has no delta: start (carrying data) then stop.
	assert.Equal(t, []string{"content_block_start", "content_block_stop"}, events)
}

func TestBuildKiroRequestThinkingHistory(t *testing.T) {
	areq := &anthropicRequest{
		Model: "claude-opus-4.8",
		Messages: []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"solve it"`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"thinking","thinking":"reasoning...","signature":"SIG=="},{"type":"text","text":"the answer"}]`)},
			{Role: "user", Content: json.RawMessage(`"thanks"`)},
		},
	}
	k, err := buildKiroRequest(&Config{}, areq)
	require.NoError(t, err)
	am := k.ConversationState.History[1].AssistantResponseMessage
	require.NotNil(t, am)
	require.NotNil(t, am.ReasoningContent)
	require.NotNil(t, am.ReasoningContent.ReasoningText)
	assert.Equal(t, "reasoning...", am.ReasoningContent.ReasoningText.Text)
	assert.Equal(t, "SIG==", am.ReasoningContent.ReasoningText.Signature)
	assert.Equal(t, "the answer", am.Content)

	// the round-tripped reasoningContent must serialize under the union shape.
	raw, _ := json.Marshal(am)
	assert.Contains(t, string(raw), `"reasoningContent":{"reasoningText":{"text":"reasoning...","signature":"SIG=="}}`)
}

func TestBuildKiroRequestRedactedThinkingHistory(t *testing.T) {
	areq := &anthropicRequest{
		Model: "claude-opus-4.8",
		Messages: []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"q"`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"redacted_thinking","data":"ENC=="},{"type":"text","text":"a"}]`)},
			{Role: "user", Content: json.RawMessage(`"more"`)},
		},
	}
	k, err := buildKiroRequest(&Config{}, areq)
	require.NoError(t, err)
	am := k.ConversationState.History[1].AssistantResponseMessage
	require.NotNil(t, am)
	require.NotNil(t, am.ReasoningContent)
	assert.Equal(t, "ENC==", am.ReasoningContent.RedactedContent)
}

// A turn replays as one reasoning item: its last sealed thinking block. Models
// that sign only after the answer stream the visible reasoning unsigned and
// close a second reasoning item, text "...", that carries the signature, so a
// client echoing every block back must not lose it.
func TestBuildKiroRequestThinkingHistoryLastSealed(t *testing.T) {
	tests := []struct {
		name   string
		blocks string
		text   string
		sig    string
	}{
		{
			name:   "signature carrier after the answer",
			blocks: `[{"type":"thinking","thinking":"visible reasoning","signature":""},{"type":"text","text":"Hi!"},{"type":"thinking","thinking":"...","signature":"SIG=="}]`,
			text:   "...",
			sig:    "SIG==",
		},
		{
			name:   "signature carrier after a tool call",
			blocks: `[{"type":"thinking","thinking":"visible reasoning"},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}},{"type":"thinking","thinking":"...","signature":"SIG=="}]`,
			text:   "...",
			sig:    "SIG==",
		},
		{
			name:   "interleaved with tool calls keeps the last sealed block",
			blocks: `[{"type":"thinking","thinking":"first","signature":"S1"},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}},{"type":"thinking","thinking":"second","signature":"S2"},{"type":"tool_use","id":"toolu_2","name":"Bash","input":{"command":"pwd"}}]`,
			text:   "second",
			sig:    "S2",
		},
		{
			name:   "no sealed block keeps the first",
			blocks: `[{"type":"thinking","thinking":"first"},{"type":"text","text":"a"},{"type":"thinking","thinking":"second"}]`,
			text:   "first",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			areq := &anthropicRequest{
				Model: "gpt-6-luna",
				Messages: []anthropicMessage{
					{Role: "user", Content: json.RawMessage(`"hihi"`)},
					{Role: "assistant", Content: json.RawMessage(tt.blocks)},
					{Role: "user", Content: json.RawMessage(`"and now?"`)},
				},
			}
			k, err := buildKiroRequest(&Config{}, areq)
			require.NoError(t, err)
			am := k.ConversationState.History[1].AssistantResponseMessage
			require.NotNil(t, am)
			require.NotNil(t, am.ReasoningContent)
			require.NotNil(t, am.ReasoningContent.ReasoningText)
			assert.Equal(t, tt.text, am.ReasoningContent.ReasoningText.Text)
			assert.Equal(t, tt.sig, am.ReasoningContent.ReasoningText.Signature)
		})
	}
}

func TestStripReasoningFromHistory(t *testing.T) {
	kreq := &kiroRequest{ConversationState: kiroConversationState{History: []kiroMessage{
		{UserInputMessage: &kiroUserInputMessage{Content: "hi"}},
		{AssistantResponseMessage: &kiroAssistantMessage{Content: "a",
			ReasoningContent: &kiroReasoningContent{ReasoningText: &kiroReasoningText{Text: "t", Signature: "s"}}}},
	}}}
	assert.True(t, hasReasoningInHistory(kreq), "reasoning should be detected")
	assert.True(t, stripReasoningFromHistory(kreq), "should report stripped")
	assert.Nil(t, kreq.ConversationState.History[1].AssistantResponseMessage.ReasoningContent,
		"reasoningContent not stripped")
	assert.False(t, hasReasoningInHistory(kreq), "stripped history should not report reasoning")
	// nothing left to strip -> false
	assert.False(t, stripReasoningFromHistory(kreq), "second strip should be false")
}

func TestTrimOldestCompleteTurnPlain(t *testing.T) {
	req := &anthropicRequest{
		System: json.RawMessage(`"keep system"`),
		Messages: []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"u1"`)},
			{Role: "assistant", Content: json.RawMessage(`"a1"`)},
			{Role: "user", Content: json.RawMessage(`"u2"`)},
			{Role: "assistant", Content: json.RawMessage(`"a2"`)},
			{Role: "user", Content: json.RawMessage(`"current"`)},
		},
	}

	require.True(t, trimOldestCompleteTurn(req))
	require.Len(t, req.Messages, 3, "only one turn should be removed")
	assert.JSONEq(t, `"u2"`, string(req.Messages[0].Content))
	assert.JSONEq(t, `"keep system"`, string(req.System), "system must be preserved")

	require.True(t, trimOldestCompleteTurn(req))
	require.Len(t, req.Messages, 1)
	assert.JSONEq(t, `"current"`, string(req.Messages[0].Content))
	assert.False(t, trimOldestCompleteTurn(req), "current message is not removable")
}

func TestTrimOldestCompleteToolChain(t *testing.T) {
	req := &anthropicRequest{Messages: []anthropicMessage{
		{Role: "user", Content: json.RawMessage(`"research"`)},
		{Role: "assistant", Content: json.RawMessage(`[
			{"type":"tool_use","id":"t1","name":"one","input":{}},
			{"type":"tool_use","id":"t2","name":"two","input":{}}
		]`)},
		{Role: "user", Content: json.RawMessage(`[
			{"type":"tool_result","tool_use_id":"t2","content":"two"},
			{"type":"tool_result","tool_use_id":"t1","content":"one"}
		]`)},
		{Role: "assistant", Content: json.RawMessage(`[
			{"type":"text","text":"one more"},
			{"type":"tool_use","id":"t3","name":"three","input":{}}
		]`)},
		{Role: "user", Content: json.RawMessage(`[
			{"type":"tool_result","tool_use_id":"t3","content":"three"}
		]`)},
		{Role: "assistant", Content: json.RawMessage(`"done"`)},
		{Role: "user", Content: json.RawMessage(`"current"`)},
	}}

	require.True(t, trimOldestCompleteTurn(req))
	require.Len(t, req.Messages, 1, "the entire multi-step tool chain should be atomic")
	assert.JSONEq(t, `"current"`, string(req.Messages[0].Content))
}

func TestTrimOldestCompleteTurnPreservesActiveToolChain(t *testing.T) {
	active := []anthropicMessage{
		{Role: "user", Content: json.RawMessage(`"run tool"`)},
		{Role: "assistant", Content: json.RawMessage(`[
			{"type":"tool_use","id":"active","name":"run","input":{}}
		]`)},
		{Role: "user", Content: json.RawMessage(`[
			{"type":"tool_result","tool_use_id":"active","content":"result"}
		]`)},
	}

	req := &anthropicRequest{Messages: append([]anthropicMessage(nil), active...)}
	before := append([]anthropicMessage(nil), req.Messages...)
	assert.False(t, trimOldestCompleteTurn(req), "a chain ending at the current tool result is still active")
	assert.Equal(t, before, req.Messages)

	req.Messages = append([]anthropicMessage{
		{Role: "user", Content: json.RawMessage(`"old question"`)},
		{Role: "assistant", Content: json.RawMessage(`"old answer"`)},
	}, active...)
	require.True(t, trimOldestCompleteTurn(req), "an older closed turn remains removable")
	assert.Equal(t, active, req.Messages)
	assert.False(t, trimOldestCompleteTurn(req), "the active chain must remain intact")
}

func TestTrimOldestCompleteTurnPreservesAssistantPrefill(t *testing.T) {
	req := &anthropicRequest{Messages: []anthropicMessage{
		{Role: "user", Content: json.RawMessage(`"old"`)},
		{Role: "assistant", Content: json.RawMessage(`"answer"`)},
		{Role: "user", Content: json.RawMessage(`"continue with"`)},
		{Role: "assistant", Content: json.RawMessage(`"prefill"`)},
	}}

	require.True(t, trimOldestCompleteTurn(req))
	require.Len(t, req.Messages, 2)
	assert.False(t, trimOldestCompleteTurn(req), "the final assistant-prefill unit must remain")
}

func TestTrimOldestCompleteTurnRejectsUnsafeHistory(t *testing.T) {
	tests := map[string][]anthropicMessage{
		"leading tool result": {
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"t","content":"x"}]`)},
			{Role: "assistant", Content: json.RawMessage(`"done"`)},
			{Role: "user", Content: json.RawMessage(`"current"`)},
		},
		"missing tool result": {
			{Role: "user", Content: json.RawMessage(`"q"`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"t","name":"f","input":{}}]`)},
			{Role: "user", Content: json.RawMessage(`"not a result"`)},
			{Role: "assistant", Content: json.RawMessage(`"done"`)},
			{Role: "user", Content: json.RawMessage(`"current"`)},
		},
		"mismatched tool result": {
			{Role: "user", Content: json.RawMessage(`"q"`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"t1","name":"f","input":{}}]`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"t2","content":"x"}]`)},
			{Role: "assistant", Content: json.RawMessage(`"done"`)},
			{Role: "user", Content: json.RawMessage(`"current"`)},
		},
		"duplicate tool use": {
			{Role: "user", Content: json.RawMessage(`"q"`)},
			{Role: "assistant", Content: json.RawMessage(`[
				{"type":"tool_use","id":"t","name":"f","input":{}},
				{"type":"tool_use","id":"t","name":"g","input":{}}
			]`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"t","content":"x"}]`)},
			{Role: "assistant", Content: json.RawMessage(`"done"`)},
			{Role: "user", Content: json.RawMessage(`"current"`)},
		},
		"assistant boundary before active tool": {
			{Role: "user", Content: json.RawMessage(`"q"`)},
			{Role: "assistant", Content: json.RawMessage(`"partial"`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"t","name":"f","input":{}}]`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"t","content":"x"}]`)},
		},
		"assistant boundary before prefill": {
			{Role: "user", Content: json.RawMessage(`"q"`)},
			{Role: "assistant", Content: json.RawMessage(`"answer"`)},
			{Role: "assistant", Content: json.RawMessage(`"prefill"`)},
		},
		"boundary leaves tool result": {
			{Role: "user", Content: json.RawMessage(`"q"`)},
			{Role: "assistant", Content: json.RawMessage(`"answer"`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"unknown","content":"x"}]`)},
		},
		"invalid role sequence": {
			{Role: "assistant", Content: json.RawMessage(`"a"`)},
			{Role: "user", Content: json.RawMessage(`"u"`)},
			{Role: "assistant", Content: json.RawMessage(`"a2"`)},
			{Role: "user", Content: json.RawMessage(`"current"`)},
		},
	}

	for name, messages := range tests {
		t.Run(name, func(t *testing.T) {
			req := &anthropicRequest{Messages: append([]anthropicMessage(nil), messages...)}
			before := append([]anthropicMessage(nil), req.Messages...)
			assert.False(t, trimOldestCompleteTurn(req))
			assert.Equal(t, before, req.Messages, "unsafe input must remain unchanged")
		})
	}
}

func TestTrimOldestCompleteTurnConsecutiveRoles(t *testing.T) {
	// Split tool-use + text across consecutive assistant messages: trimmable.
	t.Run("split tool use across assistant", func(t *testing.T) {
		req := &anthropicRequest{Messages: []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"old"`)},
			{Role: "assistant", Content: json.RawMessage(`"text part"`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"t1","name":"f","input":{}}]`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"t1","content":"x"}]`)},
			{Role: "assistant", Content: json.RawMessage(`"final"`)},
			{Role: "user", Content: json.RawMessage(`"current"`)},
		}}
		require.True(t, trimOldestCompleteTurn(req), "old multi-message tool chain should be removable")
		require.Len(t, req.Messages, 1)
		assert.JSONEq(t, `"current"`, string(req.Messages[0].Content))
	})

	// Split user-text + tool_result across consecutive user messages: trimmable
	// as one complete tool chain.
	t.Run("split tool result across user", func(t *testing.T) {
		req := &anthropicRequest{Messages: []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"old"`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"t1","name":"f","input":{}}]`)},
			{Role: "user", Content: json.RawMessage(`"extra context"`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"t1","content":"x"}]`)},
			{Role: "assistant", Content: json.RawMessage(`"done"`)},
			{Role: "user", Content: json.RawMessage(`"current"`)},
		}}
		require.True(t, trimOldestCompleteTurn(req))
		require.Len(t, req.Messages, 1)
		assert.JSONEq(t, `"current"`, string(req.Messages[0].Content))
	})

	// Consecutive assistant prefill: old closed turn can still be removed.
	t.Run("consecutive assistant prefill", func(t *testing.T) {
		req := &anthropicRequest{Messages: []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"old"`)},
			{Role: "assistant", Content: json.RawMessage(`"answer"`)},
			{Role: "user", Content: json.RawMessage(`"continue"`)},
			{Role: "assistant", Content: json.RawMessage(`"prefill part 1"`)},
			{Role: "assistant", Content: json.RawMessage(`"prefill part 2"`)},
		}}
		require.True(t, trimOldestCompleteTurn(req), "old closed unit before consecutive prefill is removable")
		assert.False(t, trimOldestCompleteTurn(req), "the prefill unit must remain")
	})

	// Duplicate tool-use ID across consecutive assistant messages: rejected.
	t.Run("duplicate across consecutive assistant", func(t *testing.T) {
		messages := []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"q"`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"t","name":"f","input":{}}]`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"t","name":"g","input":{}}]`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"t","content":"x"}]`)},
			{Role: "assistant", Content: json.RawMessage(`"done"`)},
			{Role: "user", Content: json.RawMessage(`"current"`)},
		}
		req := &anthropicRequest{Messages: append([]anthropicMessage(nil), messages...)}
		before := append([]anthropicMessage(nil), req.Messages...)
		assert.False(t, trimOldestCompleteTurn(req))
		assert.Equal(t, before, req.Messages)
	})

	// Two rounds with consecutive messages in the old round: one trim per call.
	t.Run("two rounds with consecutive", func(t *testing.T) {
		req := &anthropicRequest{Messages: []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"round1"`)},
			{Role: "assistant", Content: json.RawMessage(`"thinking"`)},
			{Role: "assistant", Content: json.RawMessage(`"answer"`)},
			{Role: "user", Content: json.RawMessage(`"round2"`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"t1","name":"f","input":{}}]`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"t2","name":"g","input":{}}]`)},
			{Role: "user", Content: json.RawMessage(`"note"`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"t1","content":"x"},{"type":"tool_result","tool_use_id":"t2","content":"y"}]`)},
			{Role: "assistant", Content: json.RawMessage(`"final"`)},
			{Role: "user", Content: json.RawMessage(`"current"`)},
		}}
		require.True(t, trimOldestCompleteTurn(req), "first round removable")
		assert.Len(t, req.Messages, 7, "first round: user+2*assistant removed")
		require.True(t, trimOldestCompleteTurn(req), "second round (tool chain) also removable")
		assert.Len(t, req.Messages, 1)
	})
}

// --- tool-call marker leak fix (strip-only) ---

func firstText(blocks []anthropicRespBlock) string {
	for _, b := range blocks {
		if b.Type == "text" {
			return b.Text
		}
	}
	return ""
}

func countToolUse(blocks []anthropicRespBlock) int {
	n := 0
	for _, b := range blocks {
		if b.Type == "tool_use" {
			n++
		}
	}
	return n
}

// deepseek leaks only the opening marker as trailing text; the tool itself
// arrives structured. The marker must be stripped, the tool kept.
func TestToolLeakDeepSeekTrailingMarker(t *testing.T) {
	a := newBlockAssembler(nil, nil)
	require.NoError(t, a.ingestText("I'll get the weather.\n\n<｜DSML｜function_calls"))
	require.NoError(t, a.addToolUse(&kiroEvent{Kind: evToolUse, ToolUseID: "t1",
		ToolName: "get_weather", ToolInput: `{"city":"Paris"}`, ToolStop: true}))
	require.NoError(t, a.finish())

	txt := firstText(a.blocks)
	assert.NotContains(t, txt, "DSML", "marker must be stripped")
	assert.NotContains(t, txt, "function_calls")
	assert.Equal(t, "I'll get the weather.\n\n", txt)
	assert.Equal(t, 1, countToolUse(a.blocks))
	assert.Equal(t, "tool_use", a.stopReason())
}

// The opening marker split across frames must still be stripped.
func TestToolLeakCrossFrameSplitMarker(t *testing.T) {
	a := newBlockAssembler(nil, nil)
	require.NoError(t, a.ingestText("Answer.\n\n<｜DSML｜function_c"))
	require.NoError(t, a.ingestText("alls"))
	require.NoError(t, a.addToolUse(&kiroEvent{Kind: evToolUse, ToolUseID: "t1",
		ToolName: "f", ToolInput: `{}`, ToolStop: true}))
	require.NoError(t, a.finish())

	txt := firstText(a.blocks)
	assert.NotContains(t, txt, "DSML")
	assert.NotContains(t, txt, "function_c")
	assert.Equal(t, "Answer.\n\n", txt)
	assert.Equal(t, 1, countToolUse(a.blocks))
}

// The Anthropic-style "<function_calls>" opener is stripped too.
func TestToolLeakAnthropicMarker(t *testing.T) {
	a := newBlockAssembler(nil, nil)
	require.NoError(t, a.ingestText("Done.\n<function_calls>"))
	require.NoError(t, a.finish())
	assert.Equal(t, "Done.\n", firstText(a.blocks))
}

// A frame boundary landing inside the multibyte "｜" (U+FF5C, 3 bytes) of the
// DSML marker must not split the rune in an emitted delta, and the marker must
// still be stripped once completed.
func TestToolLeakSplitInsideMultibyteRune(t *testing.T) {
	var deltas []string
	emit := func(event string, data any) error {
		if event == "content_block_delta" {
			m := data.(map[string]any)
			if d, ok := m["delta"].(map[string]any); ok && d["type"] == "text_delta" {
				deltas = append(deltas, d["text"].(string))
			}
		}
		return nil
	}
	a := newBlockAssembler(emit, nil)
	// Split the marker mid-"｜": "<\xef" ends the first frame, "\xbd\x9c..." the next.
	full := "Hi.\n\n" + dsmlFunctionCalls
	mid := len("Hi.\n\n<") + 1 // one byte into the first ｜
	require.NoError(t, a.ingestText(full[:mid]))
	require.NoError(t, a.ingestText(full[mid:]))
	require.NoError(t, a.finish())

	for _, d := range deltas {
		assert.True(t, utf8.ValidString(d), "each delta must be valid UTF-8: %q", d)
	}
	assert.Equal(t, "Hi.\n\n", firstText(a.blocks))
}

// A dangling marker with no following tool (pure leak) is stripped at flush.
func TestToolLeakTrailingMarkerOnlyStripped(t *testing.T) {
	a := newBlockAssembler(nil, nil)
	require.NoError(t, a.ingestText("Here you go.\n\n<｜DSML｜function_calls"))
	require.NoError(t, a.finish())
	assert.Equal(t, "Here you go.\n\n", firstText(a.blocks))
	assert.Equal(t, 0, countToolUse(a.blocks))
}

// Leaked tool-call BODY is NOT parsed into a phantom tool: strip-only leaves the
// markup as text and never invents a tool_use. (No parse/rescue by design.)
func TestToolLeakBodyNotParsedIntoPhantomTool(t *testing.T) {
	a := newBlockAssembler(nil, nil)
	require.NoError(t, a.ingestText(`x <invoke name="f"><parameter name="a">1</parameter></invoke>`))
	require.NoError(t, a.finish())
	assert.Equal(t, 0, countToolUse(a.blocks), "no phantom tool synthesized")
	assert.Contains(t, firstText(a.blocks), "<invoke", "body kept as text")
}

// Legitimate text ending in "count" must not be eaten (no count-corruption rule).
func TestToolLeakCountNotEaten(t *testing.T) {
	a := newBlockAssembler(nil, nil)
	require.NoError(t, a.ingestText("The final word count"))
	require.NoError(t, a.finish())
	assert.Equal(t, "The final word count", firstText(a.blocks))
	assert.Equal(t, 0, countToolUse(a.blocks))
}

// Prose mentioning "function" or a lone '<' is untouched, and a mid-text
// "<function_calls>" (not at the end) is not stripped.
func TestToolLeakNoFalsePositiveOnProse(t *testing.T) {
	a := newBlockAssembler(nil, nil)
	require.NoError(t, a.ingestText("Use the function foo() when a < b holds"))
	require.NoError(t, a.finish())
	assert.Equal(t, "Use the function foo() when a < b holds", firstText(a.blocks))

	b := newBlockAssembler(nil, nil)
	require.NoError(t, b.ingestText("The <function_calls> tag opens a call."))
	require.NoError(t, b.finish())
	assert.Equal(t, "The <function_calls> tag opens a call.", firstText(b.blocks))
}

// A held trailing fragment that turns out to be normal text is emitted intact
// once more text arrives (no data loss from cross-frame hold).
func TestToolLeakHeldFragmentReleased(t *testing.T) {
	a := newBlockAssembler(nil, nil)
	require.NoError(t, a.ingestText("ends with <")) // '<' could start a marker
	require.NoError(t, a.ingestText("b so a<b"))    // ...but it was just prose
	require.NoError(t, a.finish())
	assert.Equal(t, "ends with <b so a<b", firstText(a.blocks))
}

// Streaming: no text_delta ever carries the leaked marker, and the structured
// tool block is still emitted.
func TestToolLeakStreamingNoMarkerInDeltas(t *testing.T) {
	var textDeltas []string
	var sawToolStart bool
	emit := func(event string, data any) error {
		m := data.(map[string]any)
		if event == "content_block_delta" {
			if d, ok := m["delta"].(map[string]any); ok && d["type"] == "text_delta" {
				textDeltas = append(textDeltas, d["text"].(string))
			}
		}
		if event == "content_block_start" {
			if cb, ok := m["content_block"].(map[string]any); ok && cb["type"] == "tool_use" {
				sawToolStart = true
			}
		}
		return nil
	}
	a := newBlockAssembler(emit, nil)
	require.NoError(t, a.ingestText("Weather:\n\n<｜DSML｜function_c"))
	require.NoError(t, a.ingestText("alls"))
	require.NoError(t, a.addToolUse(&kiroEvent{Kind: evToolUse, ToolUseID: "t1",
		ToolName: "get_weather", ToolInput: `{"city":"Paris"}`, ToolStop: true}))
	require.NoError(t, a.finish())

	joined := ""
	for _, d := range textDeltas {
		joined += d
	}
	assert.NotContains(t, joined, "DSML", "no leaked marker in any text_delta")
	assert.NotContains(t, joined, "function_c")
	assert.Equal(t, "Weather:\n\n", joined)
	assert.True(t, sawToolStart, "structured tool block still emitted")
}

func TestConvertDocumentForwarded(t *testing.T) {
	areq := &anthropicRequest{
		Model: "claude-opus-4.8",
		Messages: []anthropicMessage{{Role: "user", Content: json.RawMessage(
			`[{"type":"document","title":"notes.txt","source":{"type":"base64","media_type":"application/pdf","data":"QUJD"}}]`)}},
	}
	k, err := buildKiroRequest(&Config{}, areq)
	require.NoError(t, err)
	um := k.ConversationState.CurrentMessage.UserInputMessage
	require.Len(t, um.Documents, 1)
	assert.Equal(t, "notes", um.Documents[0].Name, "the title's extension is dropped")
	assert.Equal(t, "pdf", um.Documents[0].Format)
	assert.Equal(t, "QUJD", um.Documents[0].Source.Bytes)
}

func TestConvertDocumentTextSource(t *testing.T) {
	b := anthropicContentBlock{Type: "document", Title: "readme",
		Source: &anthropicImageSource{Type: "text", MediaType: "text/plain", Data: "hello"}}
	doc, ok := convertDocument(b)
	require.True(t, ok)
	assert.Equal(t, "txt", doc.Format)
	enc := base64.StdEncoding.EncodeToString([]byte("hello"))
	assert.Equal(t, enc, doc.Source.Bytes)
}

func TestConvertDocumentUnsupportedMediaType(t *testing.T) {
	b := anthropicContentBlock{Type: "document",
		Source: &anthropicImageSource{Type: "base64", MediaType: "application/zip", Data: "UEs="}}
	_, ok := convertDocument(b)
	assert.False(t, ok)
}

func TestKiroDocumentName(t *testing.T) {
	cases := map[string]string{
		"notes.txt":                 "notes",
		"Q3.2026.report":            "Q3-2026",
		"file.tar.gz":               "file-tar",
		"Quarterly  Report (final)": "Quarterly Report (final)",
		"a/b:c*d":                   "a-b-c-d",
		"预算.xlsx":                   "-",
		"":                          "document",
		".env":                      "document",
		strings.Repeat("a", 250):    strings.Repeat("a", 200),
	}
	for title, want := range cases {
		assert.Equal(t, want, kiroDocumentName(title), "%q", title)
	}
}

func TestCachePointAttached(t *testing.T) {
	areq := &anthropicRequest{
		Model: "claude-opus-4.8",
		Messages: []anthropicMessage{{Role: "user", Content: json.RawMessage(
			`[{"type":"text","text":"big context"},{"type":"text","text":"question","cache_control":{"type":"ephemeral"}}]`)}},
	}
	k, err := buildKiroRequest(&Config{}, areq)
	require.NoError(t, err)
	require.NotNil(t, k.ConversationState.CurrentMessage.UserInputMessage.CachePoint)
	assert.Equal(t, "default", k.ConversationState.CurrentMessage.UserInputMessage.CachePoint.Type)

	// Serialized wire names must match the kiro-cli model.
	out, err := json.Marshal(k)
	require.NoError(t, err)
	assert.Contains(t, string(out), `"cachePoint":{"type":"default"}`)
}

func TestCachePointOmittedWithoutBreakpoint(t *testing.T) {
	areq := &anthropicRequest{
		Model: "claude-opus-4.8",
		Messages: []anthropicMessage{{Role: "user", Content: json.RawMessage(
			`[{"type":"text","text":"no breakpoints here"}]`)}},
	}
	k, err := buildKiroRequest(&Config{}, areq)
	require.NoError(t, err)
	assert.Nil(t, k.ConversationState.CurrentMessage.UserInputMessage.CachePoint)
}

func TestAssistantCachePointAttached(t *testing.T) {
	areq := &anthropicRequest{
		Model: "claude-opus-4.8",
		Messages: []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"hi"`)},
			{Role: "assistant", Content: json.RawMessage(
				`[{"type":"text","text":"prefill","cache_control":{"type":"ephemeral"}}]`)},
		},
	}
	k, err := buildKiroRequest(&Config{}, areq)
	require.NoError(t, err)
	// Prefill assistant turn is pushed into history.
	require.NotEmpty(t, k.ConversationState.History)
	am := k.ConversationState.History[len(k.ConversationState.History)-1].AssistantResponseMessage
	require.NotNil(t, am)
	require.NotNil(t, am.CachePoint)
	assert.Equal(t, "default", am.CachePoint.Type)
}

// TestCacheControlDoesNotChangeTheWireBody pins that cache_control breakpoints
// have no counterpart on CreateResponse: the runtime caches prefixes on its
// own, and kiro-cli sends none.
func TestCacheControlDoesNotChangeTheWireBody(t *testing.T) {
	body := func(blockSuffix string) string {
		areq := &anthropicRequest{
			Model:  "claude-opus-4.8",
			System: json.RawMessage(`[{"type":"text","text":"you are helpful"` + blockSuffix + `}]`),
			Messages: []anthropicMessage{
				{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"big context"` + blockSuffix + `},{"type":"text","text":"weather?"}]`)},
				{Role: "assistant", Content: json.RawMessage(`[{"type":"text","text":"sure"` + blockSuffix + `}]`)},
				{Role: "user", Content: json.RawMessage(`"thanks"`)},
			},
		}
		kreq, err := buildKiroRequestWithModelAndConversationID(&Config{}, areq, "claude-opus-4.8", "11111111-2222-4333-8444-555555555555")
		require.NoError(t, err)
		payload, err := encodeJSON(buildResponsesRequest(kreq, responsesOptions{}))
		require.NoError(t, err)
		return string(payload)
	}
	without := body("")
	assert.Contains(t, without, `"content":"big contextweather?"`, "the breakpoint is not text")
	assert.Equal(t, without, body(`,"cache_control":{"type":"ephemeral"}`))
}
