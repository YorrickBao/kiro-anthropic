package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ---------------------------------------------------------------------------
// CreateResponse: POST /v1/responses.
//
// kiro-cli's engine sends its model requests here. The conversation is a flat
// `input` list of items (the system prompt and every turn), tools are a
// top-level list, per-model knobs live in `reasoning`, and the reply is an
// OpenAI-Responses-style SSE stream. Shapes below follow the engine's
// serializer (KAS 0.66.153), confirmed against captured traffic on
// 2026-12-07 and 2026-12-09.
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Request body
// ---------------------------------------------------------------------------

// createResponseRequest is the body of a CreateResponse call. The field order is
// the key order the official client serializes.
type createResponseRequest struct {
	Model      string                   `json:"model"`
	Input      []any                    `json:"input"`
	Tools      []createResponseTool     `json:"tools,omitempty"`
	Stream     bool                     `json:"stream"`
	Origin     string                   `json:"origin"`
	ProfileArn string                   `json:"profileArn"`
	Metadata   orderedMetadata          `json:"metadata"`
	Reasoning  *createResponseReasoning `json:"reasoning,omitempty"`
}

type createResponseTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

// createResponseReasoning carries the per-model reasoning knobs CreateResponse
// accepts. Only effort is set: the official client fills type and summary
// from thinking settings this service does not have.
type createResponseReasoning struct {
	Effort string `json:"effort"`
}

// Input items. A message's content is either a string or a list of parts.
type createResponseMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type createResponseTextPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type createResponseImagePart struct {
	Type     string `json:"type"`
	ImageURL string `json:"image_url"`
}

type createResponseFilePart struct {
	Type     string `json:"type"`
	Filename string `json:"filename"`
	FileData string `json:"file_data"`
}

// createResponseReasoningItem replays extended thinking. encrypted_content is the
// envelope the backend issued with an earlier reasoning item, or the same
// envelope built locally from an Anthropic thinking block.
type createResponseReasoningItem struct {
	Type             string `json:"type"`
	Summary          []any  `json:"summary"`
	EncryptedContent string `json:"encrypted_content"`
}

type createResponseFunctionCall struct {
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type createResponseFunctionCallOutput struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output string `json:"output"`
}

// orderedMetadata is a string-valued object serialized in insertion order.
type orderedMetadata []metadataPair

type metadataPair struct {
	Key   string
	Value string
}

func (m orderedMetadata) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, pair := range m {
		if i > 0 {
			b.WriteByte(',')
		}
		key, err := json.Marshal(pair.Key)
		if err != nil {
			return nil, err
		}
		value, err := json.Marshal(pair.Value)
		if err != nil {
			return nil, err
		}
		b.Write(key)
		b.WriteByte(':')
		b.Write(value)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// reasoningEnvelope is the JSON carried in a reasoning item's
// encrypted_content. It is an envelope, not ciphertext: reasoningText pairs
// the visible thinking with the signature that validates it, redactedContent
// is an opaque blob the backend produced.
type reasoningEnvelope struct {
	ReasoningText   *reasoningTextEnvelope `json:"reasoningText,omitempty"`
	RedactedContent string                 `json:"redactedContent,omitempty"`
}

type reasoningTextEnvelope struct {
	Text      string `json:"text"`
	Signature string `json:"signature,omitempty"`
}

// documentMIME maps the Kiro document formats to the content types the
// engine declares on input_file parts.
var documentMIME = map[string]string{
	"pdf":  "application/pdf",
	"csv":  "text/csv",
	"doc":  "application/msword",
	"docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"xls":  "application/vnd.ms-excel",
	"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"html": "text/html",
	"txt":  "text/plain",
	"md":   "text/markdown",
}

// responsesOptions carries what the caller knows about the account and the
// run beyond the conversation itself.
type responsesOptions struct {
	// agentMode is the kiro:agent_mode / kiro:mode_identifier metadata value.
	agentMode string
	// continuationID is the kiro:agent_continuation_id metadata value: one
	// agent run (a user prompt and the tool calls it triggers) keeps the same
	// id across its requests.
	continuationID string
}

// buildResponsesRequest turns the transport-neutral kiroRequest into a
// CreateResponse body.
func buildResponsesRequest(kreq *kiroRequest, opts responsesOptions) *createResponseRequest {
	cs := &kreq.ConversationState

	metadata := orderedMetadata{
		{"kiro:agent_mode", opts.agentMode},
		{"kiro:mode_identifier", opts.agentMode},
		{"kiro:conversation_id", sessionConversationID(cs.ConversationID)},
		{"kiro:root_conversation_id", sessionConversationID(cs.ConversationID)},
		{"kiro:agent_continuation_id", opts.continuationID},
	}
	kept := metadata[:0]
	for _, pair := range metadata {
		if pair.Value != "" {
			kept = append(kept, pair)
		}
	}

	return &createResponseRequest{
		Model:      responsesModelID(cs),
		Input:      buildResponsesInput(cs),
		Tools:      buildResponsesTools(cs),
		Stream:     true,
		Origin:     kiroOrigin,
		ProfileArn: kreq.ProfileArn,
		Metadata:   kept,
		Reasoning:  responsesReasoningFrom(kreq.AdditionalModelRequestFields),
	}
}

// sessionConversationID spells a conversation id the way the official client
// does: a "sess_"-prefixed UUID.
func sessionConversationID(id string) string {
	if id == "" || strings.HasPrefix(id, "sess_") {
		return id
	}
	return "sess_" + id
}

// responsesModelID is the concrete model of the current turn. Every user turn
// is stamped with it; the current one is authoritative.
func responsesModelID(cs *kiroConversationState) string {
	if um := cs.CurrentMessage.UserInputMessage; um != nil && um.ModelID != "" {
		return um.ModelID
	}
	for i := len(cs.History) - 1; i >= 0; i-- {
		if um := cs.History[i].UserInputMessage; um != nil && um.ModelID != "" {
			return um.ModelID
		}
	}
	return ""
}

// buildResponsesInput flattens history and the current message into the
// ordered input list.
func buildResponsesInput(cs *kiroConversationState) []any {
	out := make([]any, 0, len(cs.History)+1)
	for i := range cs.History {
		appendResponsesMessage(&out, &cs.History[i])
	}
	appendResponsesMessage(&out, &cs.CurrentMessage)
	return out
}

// appendResponsesMessage appends the items one conversation message maps to.
// Tool results leave the message they were nested in: each becomes a
// function_call_output item, and only remaining text, images and documents
// form a user message.
func appendResponsesMessage(out *[]any, m *kiroMessage) {
	switch {
	case m.UserInputMessage != nil:
		um := m.UserInputMessage
		if ctx := um.UserInputMessageContext; ctx != nil {
			for _, tr := range ctx.ToolResults {
				*out = append(*out, createResponseFunctionCallOutput{
					Type:   "function_call_output",
					CallID: tr.ToolUseID,
					Output: toolResultOutput(tr),
				})
			}
		}
		if len(um.Images) == 0 && len(um.Documents) == 0 && len(um.ToolImages) == 0 {
			if um.Content != "" {
				*out = append(*out, createResponseMessage{Role: "user", Content: um.Content})
			}
			return
		}
		parts := make([]any, 0, 1+len(um.Images)+len(um.Documents)+len(um.ToolImages))
		if um.Content != "" {
			parts = append(parts, createResponseTextPart{Type: "input_text", Text: um.Content})
		}
		for _, img := range um.Images {
			parts = append(parts, createResponseImagePart{
				Type:     "input_image",
				ImageURL: "data:image/" + strings.ToLower(img.Format) + ";base64," + img.Source.Bytes,
			})
		}
		// A picture a tool returned follows the tool outputs as the turn's own
		// input: a function_call_output carries text only.
		for _, img := range um.ToolImages {
			parts = append(parts, createResponseImagePart{
				Type:     "input_image",
				ImageURL: "data:image/" + strings.ToLower(img.Format) + ";base64," + img.Source.Bytes,
			})
		}
		for _, doc := range um.Documents {
			parts = append(parts, createResponseFilePart{
				Type:     "input_file",
				Filename: doc.Name + "." + doc.Format,
				FileData: "data:" + documentMIMEOrOctetStream(doc.Format) + ";base64," + doc.Source.Bytes,
			})
		}
		if len(parts) > 0 {
			*out = append(*out, createResponseMessage{Role: "user", Content: parts})
		}

	case m.AssistantResponseMessage != nil:
		am := m.AssistantResponseMessage
		if am.ReasoningContent != nil {
			*out = append(*out, createResponseReasoningItem{
				Type:             "reasoning",
				Summary:          []any{},
				EncryptedContent: encodeReasoningEnvelope(am.ReasoningContent),
			})
		}
		if am.Content != "" {
			*out = append(*out, createResponseMessage{Role: "assistant", Content: am.Content})
		}
		for _, tu := range am.ToolUses {
			*out = append(*out, createResponseFunctionCall{
				Type:      "function_call",
				CallID:    tu.ToolUseID,
				Name:      tu.Name,
				Arguments: toolArguments(tu.Input),
			})
		}
	}
}

// toolResultOutput renders a tool result as the text a function_call_output
// carries. The Responses input has no status member, so a failed tool call
// keeps its meaning through an "Error: " prefix.
func toolResultOutput(tr kiroToolResult) string {
	parts := make([]string, 0, len(tr.Content))
	for _, p := range tr.Content {
		if len(p.JSON) != 0 {
			parts = append(parts, string(p.JSON))
			continue
		}
		parts = append(parts, p.Text)
	}
	out := strings.Join(parts, "\n")
	if tr.Status == "error" {
		return "Error: " + out
	}
	return out
}

// toolArguments is the JSON text a function_call replays a tool use with.
func toolArguments(input json.RawMessage) string {
	if len(input) == 0 {
		return "{}"
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, input); err != nil {
		return "{}"
	}
	return compact.String()
}

func documentMIMEOrOctetStream(format string) string {
	if mime, ok := documentMIME[strings.ToLower(format)]; ok {
		return mime
	}
	return "application/octet-stream"
}

// encodeReasoningEnvelope builds the encrypted_content a replayed thinking
// block carries. The engine re-encodes instead of echoing what it received, so
// the wire text is the canonical JSON of the envelope rather than the bytes of
// an earlier response.
func encodeReasoningEnvelope(rc *kiroReasoningContent) string {
	env := reasoningEnvelope{}
	switch {
	case rc.ReasoningText != nil:
		env.ReasoningText = &reasoningTextEnvelope{Text: rc.ReasoningText.Text, Signature: rc.ReasoningText.Signature}
	case rc.RedactedContent != "":
		env.RedactedContent = rc.RedactedContent
	default:
		return ""
	}
	encoded, err := encodeJSON(env)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// decodeReasoningEnvelope reads the envelope of a reasoning item the backend
// just completed. It returns nil when the content is not an envelope this
// service understands.
func decodeReasoningEnvelope(encrypted string) *reasoningEnvelope {
	if encrypted == "" {
		return nil
	}
	var env reasoningEnvelope
	if err := json.Unmarshal([]byte(encrypted), &env); err != nil {
		return nil
	}
	return &env
}

// buildResponsesTools maps the current turn's tool specifications to the
// top-level tools list. Tools without a name are dropped, as the engine does.
func buildResponsesTools(cs *kiroConversationState) []createResponseTool {
	um := cs.CurrentMessage.UserInputMessage
	if um == nil || um.UserInputMessageContext == nil {
		return nil
	}
	specs := um.UserInputMessageContext.Tools
	if len(specs) == 0 {
		return nil
	}
	tools := make([]createResponseTool, 0, len(specs))
	for _, t := range specs {
		if t.ToolSpecification.Name == "" {
			continue
		}
		schema := t.ToolSpecification.InputSchema.JSON
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		tools = append(tools, createResponseTool{
			Type:        "function",
			Name:        t.ToolSpecification.Name,
			Description: t.ToolSpecification.Description,
			Parameters:  schema,
		})
	}
	return tools
}

// responsesReasoningFrom narrows additionalModelRequestFields to the
// reasoning object CreateResponse accepts: the effort under output_config or,
// failing that, under reasoning. max_tokens has no CreateResponse counterpart
// and the official client does not send one, so it is not carried over.
func responsesReasoningFrom(fields map[string]any) *createResponseReasoning {
	for _, path := range []string{"output_config", "reasoning"} {
		if node, ok := fields[path].(map[string]any); ok {
			if effort, ok := node["effort"].(string); ok && effort != "" {
				return &createResponseReasoning{Effort: effort}
			}
		}
	}
	return nil
}

// encodeJSON serializes v the way the engine's JSON.stringify does: compact,
// and without escaping HTML characters.
func encodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// agentMode resolves the agent mode metadata for an account. With the
// default-v2 routing experiment armed, the engine labels its default-mode runs
// default-v2 instead of vibe.
func agentMode(requested string, caps accountCapabilities) string {
	if caps.defaultV2 && requested == "vibe" {
		return "default-v2"
	}
	return requested
}

// agentContinuationID derives the continuation id of the current agent run.
// The run is identified by the latest user turn that carries no tool results,
// so every request of one run (the prompt and each tool-result follow-up)
// shares the id, and a retry of the same request reproduces it.
func agentContinuationID(cs *kiroConversationState) string {
	trigger := ""
	consider := func(um *kiroUserInputMessage) {
		if um == nil || (um.UserInputMessageContext != nil && len(um.UserInputMessageContext.ToolResults) > 0) {
			return
		}
		trigger = fmt.Sprintf("%s\x00%d\x00%d", um.Content, len(um.Images), len(um.Documents))
	}
	for i := range cs.History {
		consider(cs.History[i].UserInputMessage)
	}
	consider(cs.CurrentMessage.UserInputMessage)

	// Format the digest as a version-4 UUID, the shape the engine's random
	// ids have.
	sum := sha256.Sum256([]byte(cs.ConversationID + "\x1e" + trigger))
	digest := sum[:16]
	digest[6] = (digest[6] & 0x0f) | 0x40
	digest[8] = (digest[8] & 0x3f) | 0x80
	id, err := uuid.FromBytes(digest)
	if err != nil {
		return ""
	}
	return id.String()
}

// ---------------------------------------------------------------------------
// Account capabilities (GetFeatureConfiguration)
// ---------------------------------------------------------------------------

// accountCapabilities is what the runtime's feature configuration says about
// an account.
type accountCapabilities struct {
	// createResponse reports whether model requests go to CreateResponse. The
	// engine only leaves the GenerateAssistantResponse path for accounts the
	// create_response_api experiment is armed for.
	createResponse bool
	// defaultV2 reports whether the vibe_to_default_v2_routing_enabled
	// experiment is armed for the account.
	defaultV2 bool
}

// featureConfigurationRequest is the body of a GetFeatureConfiguration call.
type featureConfigurationRequest struct {
	Origin     string `json:"origin"`
	Version    string `json:"version"`
	ProfileArn string `json:"profileArn,omitempty"`
}

const (
	// kiroFeatureKeySalt is the prefix the runtime hashes experiment names
	// with to produce the keys of its configuration object.
	kiroFeatureKeySalt = "kiro-feature-config-key-salt-3e9b1d7a"

	// capabilitiesTTL is how long a fetched configuration is trusted; the
	// engine refreshes it on the same cadence.
	capabilitiesTTL = 15 * time.Minute
	// capabilitiesRetryTTL is how long the engine waits before asking again
	// after a failed fetch.
	capabilitiesRetryTTL = time.Minute
	// capabilitiesTimeout bounds one GetFeatureConfiguration call.
	capabilitiesTimeout = 5 * time.Second
)

// featureKey is the configuration key of the named experiment.
func featureKey(name string) string {
	sum := sha256.Sum256([]byte(kiroFeatureKeySalt + name))
	return hex.EncodeToString(sum[:])
}

// fetchCapabilities asks the runtime which experiments the account is in.
func (c *KiroClient) fetchCapabilities(ctx context.Context, region, token, arn string) (accountCapabilities, error) {
	type configuration struct {
		Configuration map[string]json.RawMessage `json:"configuration"`
	}
	var out configuration
	err := c.postAWSJSON(ctx, kiroSDKRuntime, c.runtimeEndpoint(region), "KiroRuntimeService.GetFeatureConfiguration", 1, token, featureConfigurationRequest{
		Origin:     kiroOrigin,
		Version:    kiroCLIVersion,
		ProfileArn: arn,
	}, &out)
	if err != nil {
		return accountCapabilities{}, err
	}
	var caps accountCapabilities
	var arm string
	if raw := out.Configuration[featureKey("create_response_api")]; json.Unmarshal(raw, &arm) == nil && arm == "create_response" {
		caps.createResponse = true
	}
	if raw := out.Configuration[featureKey("vibe_to_default_v2_routing_enabled")]; json.Unmarshal(raw, &caps.defaultV2) != nil {
		caps.defaultV2 = false
	}
	return caps, nil
}

// capabilityEntry is the cached configuration of one account.
type capabilityEntry struct {
	caps    accountCapabilities
	fetched bool      // caps came from the service
	nextAsk time.Time // earliest time to ask the service again
	// forcedAsk is set while the backoff in nextAsk was left by a lookup that
	// a model request forced (see capabilities), so one backoff period
	// carries at most one of them.
	forcedAsk bool
	asking    chan struct{}
}

// capabilities returns the account's capabilities, asking the runtime when
// the cache is cold or stale. A failed fetch keeps serving the last known
// answer, or none at all (every model request then stays on
// GenerateAssistantResponse, the engine's own fallback), so a control-plane
// hiccup never fails a model request. While nothing is known, a model request
// does not wait out the backoff of a failed fetch: like the engine before a
// session's first model call, it asks once more right away, once per backoff
// period. Concurrent callers share one fetch.
func (c *KiroClient) capabilities(ctx context.Context, token, key, region, arn string) accountCapabilities {
	c.capsMu.Lock()
	entry := c.caps[key]
	if entry == nil {
		entry = &capabilityEntry{}
		c.caps[key] = entry
	}
	forced := time.Now().Before(entry.nextAsk)
	asking := entry.asking
	if asking == nil && (!forced || !entry.fetched && !entry.forcedAsk) {
		entry.forcedAsk = forced
		asking = make(chan struct{})
		entry.asking = asking
		go c.refreshCapabilities(entry, asking, region, token, arn)
	}
	caps := entry.caps
	c.capsMu.Unlock()

	if asking == nil {
		return caps
	}
	select {
	case <-asking:
	case <-ctx.Done():
	}
	c.capsMu.Lock()
	defer c.capsMu.Unlock()
	return entry.caps
}

// refreshCapabilities performs one fetch on behalf of every caller waiting on
// entry.asking, and wakes them when it is done.
func (c *KiroClient) refreshCapabilities(entry *capabilityEntry, asking chan struct{}, region, token, arn string) {
	// Wakers read entry.caps only after the channel closes, so they see the
	// values this fetch stored.
	defer func() {
		c.capsMu.Lock()
		entry.asking = nil
		c.capsMu.Unlock()
		close(asking)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), capabilitiesTimeout)
	defer cancel()
	caps, err := c.fetchCapabilities(ctx, region, token, arn)

	c.capsMu.Lock()
	defer c.capsMu.Unlock()
	if err != nil {
		entry.nextAsk = time.Now().Add(capabilitiesRetryTTL)
		return
	}
	entry.caps = caps
	entry.fetched = true
	entry.nextAsk = time.Now().Add(capabilitiesTTL)
}

// capabilityKey identifies the account a cached configuration belongs to.
// Distinct accounts share a profile in IdC while sitting in different
// experiment arms, so the key is the account itself, plus the profile the
// lookup is scoped to in case the account's profile is re-resolved.
func capabilityKey(accountID, arn string) string {
	return accountID + "\n" + arn
}

// forgetCapabilities schedules the next capability lookup for key to ask the
// service again as soon as nothing is known yet. It runs after a credential
// refresh, which may have been prompted by the lookup itself. The next lookup
// is a fresh one, so this also frees the retry: a forced lookup still in
// flight must not spend it on the backoff its own failure leaves behind.
func (c *KiroClient) forgetCapabilities(key string) {
	c.capsMu.Lock()
	defer c.capsMu.Unlock()
	if entry := c.caps[key]; entry != nil && !entry.fetched {
		entry.nextAsk = time.Time{}
		entry.forcedAsk = false
	}
}

// ---------------------------------------------------------------------------
// Sending
// ---------------------------------------------------------------------------

// sendCreateResponse issues one CreateResponse attempt. A non-2xx response is
// returned as a *kiroHTTPError.
func (c *KiroClient) sendCreateResponse(ctx context.Context, region, token, arn string, req *kiroRequest, caps accountCapabilities, beforeSend func() error) (*kiroStream, error) {
	body := buildResponsesRequest(req, responsesOptions{
		agentMode:      agentMode(req.AgentMode, caps),
		continuationID: agentContinuationID(&req.ConversationState),
	})
	payload, err := encodeJSON(body)
	if err != nil {
		return nil, err
	}

	endpoint := strings.TrimRight(c.runtimeEndpoint(region), "/") + "/v1/responses"
	if os.Getenv("KIRO_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "[kiro-debug] POST %s\n[kiro-debug] body: %s\n", endpoint, payload)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	applyKiroModelHeaders(httpReq, token, firstNonEmpty(body.ProfileArn, arn))
	if beforeSend != nil {
		if err := beforeSend(); err != nil {
			return nil, &runtimeSendBlockedError{cause: err}
		}
	}
	resp, err := c.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body := readSnippet(resp.Body)
		resp.Body.Close()
		return nil, responsesHTTPError(resp.StatusCode, body)
	}
	return &kiroStream{src: newCreateResponseEventSource(resp)}, nil
}

// responsesHTTPError classifies a non-2xx runtime response. Both the Responses
// error body ({"error":{type,code,message}}) and the awsJson error body
// ({__type, message, reason}) are understood.
func responsesHTTPError(status int, body string) *kiroHTTPError {
	var envelope struct {
		Error   *createResponseError `json:"error"`
		Type    string               `json:"__type"`
		Message string               `json:"message"`
		Msg     string               `json:"Message"`
		Reason  string               `json:"reason"`
	}
	_ = json.Unmarshal([]byte(body), &envelope)

	errType, code, message := envelope.Type, envelope.Reason, firstNonEmpty(envelope.Message, envelope.Msg)
	if e := envelope.Error; e != nil {
		errType = firstNonEmpty(e.Type, errType)
		code = firstNonEmpty(e.Code, code)
		message = firstNonEmpty(e.Message, message)
	}
	if message == "" {
		message = body
	}
	reason := responsesReason(code)
	return &kiroHTTPError{
		Status:     status,
		Body:       message,
		ReasonCode: reason,
		Kind:       firstNonEmpty(modeledExceptionName(errType), responsesExceptionName(status, errType, reason)),
	}
}

// ---------------------------------------------------------------------------
// Stream decoding
// ---------------------------------------------------------------------------

var (
	sseDataPrefix = []byte("data:")
	sseDoneMarker = []byte("[DONE]")
)

// createResponseStreamItem is the output item carried by output_item events.
type createResponseStreamItem struct {
	Type             string `json:"type"`
	ID               string `json:"id"`
	CallID           string `json:"call_id"`
	Name             string `json:"name"`
	Arguments        string `json:"arguments"`
	Status           string `json:"status"`
	EncryptedContent string `json:"encrypted_content"`
}

// createResponseResponse is the response object embedded in lifecycle events.
type createResponseResponse struct {
	Status            string `json:"status"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Error *createResponseError `json:"error"`
}

// createResponseStreamEvent is one decoded SSE frame.
type createResponseStreamEvent struct {
	Type      string                    `json:"type"`
	Delta     string                    `json:"delta"`
	Arguments string                    `json:"arguments"`
	Refusal   string                    `json:"refusal"`
	ItemID    string                    `json:"item_id"`
	Item      *createResponseStreamItem `json:"item"`
	Error     *createResponseError      `json:"error"`
	Response  *createResponseResponse   `json:"response"`
}

// createResponseCall tracks one function_call output item between its
// output_item.added and output_item.done events.
type createResponseCall struct {
	callID   string
	streamed bool // argument deltas were delivered
	stopped  bool // the closing chunk was delivered
}

// createResponseEventSource decodes a CreateResponse SSE stream into kiroEvents.
type createResponseEventSource struct {
	resp   *http.Response
	reader *bufio.Reader
	debug  bool

	calls     map[string]*createResponseCall // by output item id
	callOrder []*createResponseCall          // in first-seen order
	sawCall   bool
	refusals  bool // refusal deltas were delivered

	pending []*kiroEvent
}

func newCreateResponseEventSource(resp *http.Response) *createResponseEventSource {
	return &createResponseEventSource{
		resp:   resp,
		reader: bufio.NewReaderSize(resp.Body, 64*1024),
		debug:  os.Getenv("KIRO_DEBUG_STREAM") != "",
		calls:  map[string]*createResponseCall{},
	}
}

// Next returns the next event, or io.EOF when the stream ends.
func (s *createResponseEventSource) Next() (*kiroEvent, error) {
	for {
		if len(s.pending) > 0 {
			ev := s.pending[0]
			s.pending[0] = nil
			s.pending = s.pending[1:]
			return ev, nil
		}
		line, err := s.reader.ReadBytes('\n')
		if len(line) > 0 {
			s.handleLine(line)
		}
		if len(s.pending) == 0 && err != nil {
			return nil, err
		}
	}
}

// Close releases the response body.
func (s *createResponseEventSource) Close() error {
	if s.resp != nil && s.resp.Body != nil {
		return s.resp.Body.Close()
	}
	return nil
}

func (s *createResponseEventSource) emit(ev *kiroEvent) {
	s.pending = append(s.pending, ev)
}

// handleLine consumes one SSE line. Only data lines carry payload; the event
// name is repeated inside it. The trailing "data: [DONE]" frame is dropped
// and the stream ends with EOF.
func (s *createResponseEventSource) handleLine(line []byte) {
	line = bytes.TrimRight(line, "\r\n")
	if !bytes.HasPrefix(line, sseDataPrefix) {
		return
	}
	data := bytes.TrimSpace(line[len(sseDataPrefix):])
	if len(data) == 0 || bytes.Equal(data, sseDoneMarker) {
		return
	}
	if s.debug {
		fmt.Fprintf(os.Stderr, "[kiro-stream] %s\n", data)
	}
	var ev createResponseStreamEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return
	}
	s.dispatch(&ev)
}

func (s *createResponseEventSource) dispatch(ev *createResponseStreamEvent) {
	switch ev.Type {
	case "response.output_text.delta":
		if ev.Delta != "" {
			s.emit(&kiroEvent{Kind: evText, Text: ev.Delta})
		}

	case "response.reasoning_text.delta", "response.reasoning.delta":
		if ev.Delta != "" {
			s.emit(&kiroEvent{Kind: evReasoning, ReasoningText: ev.Delta})
		}

	case "response.refusal.delta":
		s.refusals = true
		if ev.Delta != "" {
			s.emit(&kiroEvent{Kind: evText, Text: ev.Delta})
		}
	case "response.refusal.done":
		if !s.refusals && ev.Refusal != "" {
			s.emit(&kiroEvent{Kind: evText, Text: ev.Refusal})
		}

	case "response.output_item.added":
		if item := ev.Item; item != nil && item.Type == "function_call" {
			s.callAdded(outputItemKey(ev.ItemID, item), item)
		}

	case "response.function_call_arguments.delta":
		if call := s.callFor(ev.ItemID); call != nil && ev.Delta != "" {
			call.streamed = true
			s.emit(&kiroEvent{Kind: evToolUse, ToolUseID: call.callID, ToolInput: ev.Delta})
		}

	case "response.function_call_arguments.done":
		// Like the engine, stop here. Should no delta have arrived, the
		// complete arguments spare the call from being replayed empty.
		if call := s.callFor(ev.ItemID); call != nil {
			if !call.streamed && ev.Arguments != "" {
				call.streamed = true
				s.emit(&kiroEvent{Kind: evToolUse, ToolUseID: call.callID, ToolInput: ev.Arguments})
			}
			s.stopCall(call)
		}

	case "response.output_item.done":
		if item := ev.Item; item != nil {
			switch item.Type {
			case "function_call":
				s.callDone(outputItemKey(ev.ItemID, item), item)
			case "reasoning":
				s.reasoningDone(item)
			}
		}

	case "response.completed", "response.incomplete":
		s.terminal(ev)

	case "error", "response.failed":
		s.failed(ev)
	}
}

func (s *createResponseEventSource) remember(itemID string, call *createResponseCall) {
	if itemID != "" {
		s.calls[itemID] = call
	}
	s.callOrder = append(s.callOrder, call)
	s.sawCall = true
}

// callAdded opens a tool use when its function_call item appears.
func (s *createResponseEventSource) callAdded(itemID string, item *createResponseStreamItem) {
	call := &createResponseCall{callID: firstNonEmpty(item.CallID, item.ID)}
	s.remember(itemID, call)
	ev := &kiroEvent{Kind: evToolUse, ToolUseID: call.callID, ToolName: item.Name, ToolInput: item.Arguments}
	s.emit(ev)
}

// outputItemKey is the key argument events of a function_call item refer to:
// the item's own id, which output_item events nest inside item.
func outputItemKey(eventItemID string, item *createResponseStreamItem) string {
	return firstNonEmpty(item.ID, eventItemID)
}

// callFor returns the call an event's item_id refers to. Deltas without an
// item id belong to the call that opened last.
func (s *createResponseEventSource) callFor(itemID string) *createResponseCall {
	if call := s.calls[itemID]; call != nil {
		return call
	}
	if itemID == "" && len(s.callOrder) > 0 {
		return s.callOrder[len(s.callOrder)-1]
	}
	return nil
}

// callDone closes a tool use. A call whose argument deltas never arrived gets
// its complete arguments from the item.
func (s *createResponseEventSource) callDone(itemID string, item *createResponseStreamItem) {
	call := s.calls[itemID]
	if call == nil {
		call = &createResponseCall{callID: firstNonEmpty(item.CallID, item.ID)}
		s.remember(itemID, call)
		s.emit(&kiroEvent{Kind: evToolUse, ToolUseID: call.callID, ToolName: item.Name})
	}
	if !call.streamed && item.Arguments != "" {
		call.streamed = true
		s.emit(&kiroEvent{Kind: evToolUse, ToolUseID: call.callID, ToolInput: item.Arguments})
	}
	s.stopCall(call)
}

func (s *createResponseEventSource) stopCall(call *createResponseCall) {
	if call == nil || call.stopped {
		return
	}
	call.stopped = true
	s.emit(&kiroEvent{Kind: evToolUse, ToolUseID: call.callID, ToolStop: true})
}

// reasoningDone delivers the signature (or the redacted blob) of a finished
// reasoning item.
func (s *createResponseEventSource) reasoningDone(item *createResponseStreamItem) {
	env := decodeReasoningEnvelope(item.EncryptedContent)
	if env == nil {
		return
	}
	switch {
	case env.ReasoningText != nil && env.ReasoningText.Signature != "":
		s.emit(&kiroEvent{Kind: evReasoning, ReasoningSignature: env.ReasoningText.Signature})
	case env.RedactedContent != "":
		s.emit(&kiroEvent{Kind: evReasoning, ReasoningRedacted: env.RedactedContent})
	}
}

// terminal maps response.completed / response.incomplete to the metadata
// event that ends a stream. Open tool uses are closed first.
func (s *createResponseEventSource) terminal(ev *createResponseStreamEvent) {
	for _, call := range s.callOrder {
		s.stopCall(call)
	}

	incomplete := ev.Type == "response.incomplete" ||
		(ev.Response != nil && ev.Response.Status == "incomplete")
	stop := "END_TURN"
	switch {
	case incomplete:
		if r := ev.Response; r != nil && r.IncompleteDetails != nil && r.IncompleteDetails.Reason == "max_output_tokens" {
			stop = "MAX_TOKENS"
		}
	case s.sawCall:
		stop = "TOOL_USE"
	}

	s.emit(&kiroEvent{Kind: evMetadata, StopReason: stop})
}

// failed maps an error event to an in-stream error.
func (s *createResponseEventSource) failed(ev *createResponseStreamEvent) {
	e := ev.Error
	if e == nil && ev.Response != nil {
		e = ev.Response.Error
	}
	if e == nil {
		e = &createResponseError{Message: "CreateResponse stream failed (unknown)"}
	}
	errType, code := e.Type, e.Code
	if errType == "" && streamErrorTypeCodes[code] {
		errType, code = code, ""
	}
	status := responsesErrorStatus(errType, code)
	reason := responsesReason(code)
	s.emit(&kiroEvent{
		Kind:      evError,
		ErrKind:   responsesExceptionName(status, errType, reason),
		ErrMsg:    firstNonEmpty(e.Message, "CreateResponse stream failed"),
		ErrReason: reason,
		ErrStatus: status,
	})
}

// ---------------------------------------------------------------------------
// Error classification
// ---------------------------------------------------------------------------

// createResponseError is the error object of a failed CreateResponse call.
type createResponseError struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// streamErrorTypeCodes are codes an error event may carry in place of a type.
var streamErrorTypeCodes = map[string]bool{
	"invalid_request":    true,
	"not_found":          true,
	"too_many_requests":  true,
	"insufficient_quota": true,
	"server_error":       true,
	"model_error":        true,
}

// The reason codes the runtime may send in an error's code field.
var (
	validationReasons = reasonSet(
		"CONTENT_LENGTH_EXCEEDS_THRESHOLD", "DOCUMENT_COUNT_EXCEEDED", "DOCUMENT_DUPLICATE_NAME",
		"DOCUMENT_MAXIMUM_PAGES_EXCEEDED", "DOCUMENT_MODEL_NOT_SUPPORTED", "DOCUMENT_PASSWORD_PROTECTED",
		"DOCUMENT_SIZE_EXCEEDED", "IMAGE_COUNT_EXCEEDED", "IMAGE_DIMENSION_EXCEEDED", "IMAGE_FORMAT_UNSUPPORTED",
		"IMAGE_MIME_MISMATCH", "IMAGE_SIZE_EXCEEDED", "INVALID_CONVERSATION_ID", "INVALID_KMS_GRANT",
		"INVALID_MODEL_ID", "PROMPT_TOO_LONG", "REQUEST_BODY_INVALID", "REQUEST_BODY_INVALID_JSON",
		"THINKING_SIGNATURE_INVALID", "TOOL_CONFIG_MISSING", "TOOL_DUPLICATE", "TOOL_SCHEMA_INVALID",
		"TOOL_USE_RESULT_MISMATCH",
	)
	quotaReasons    = reasonSet("CONVERSATION_LIMIT_EXCEEDED", "MONTHLY_REQUEST_COUNT", "OVERAGE_REQUEST_LIMIT_EXCEEDED")
	throttleReasons = reasonSet(
		"CREDIT_CONSUMPTION_RATE_EXCEEDED", "DAILY_REQUEST_COUNT", "INSUFFICIENT_MODEL_CAPACITY",
		"MONTHLY_REQUEST_COUNT", "SERVICE_REQUEST_RATE_EXCEEDED", "USER_REQUEST_RATE_EXCEEDED",
	)
	accessDeniedReasons = reasonSet("FEATURE_NOT_SUPPORTED")
)

var invalidCodePrefix = regexp.MustCompile(`^(invalid|unsupported|missing)_`)

func reasonSet(codes ...string) map[string]bool {
	set := make(map[string]bool, len(codes))
	for _, code := range codes {
		set[code] = true
	}
	return set
}

// responsesReason normalizes an error code to the reason of the exception it
// maps to, as the engine's client does. Unknown codes pass through verbatim.
func responsesReason(code string) string {
	switch code {
	case "context_length_exceeded":
		return "CONTENT_LENGTH_EXCEEDS_THRESHOLD"
	case "model_not_found":
		return "INVALID_MODEL_ID"
	case "invalid_function_parameters":
		return "TOOL_SCHEMA_INVALID"
	case "invalid_json":
		return "REQUEST_BODY_INVALID_JSON"
	case "kiro:model_requires_user_opt_in":
		return "MODEL_REQUIRES_USER_OPT_IN"
	case "server_is_overloaded":
		return "MODEL_TEMPORARILY_UNAVAILABLE"
	case "rate_limit_exceeded":
		return "USER_REQUEST_RATE_EXCEEDED"
	}
	trimmed := strings.TrimPrefix(code, "kiro:")
	upper := strings.ToUpper(trimmed)
	if validationReasons[upper] || quotaReasons[upper] || throttleReasons[upper] || accessDeniedReasons[upper] {
		return upper
	}
	return code
}

// responsesErrorStatus infers the HTTP status of the exception an error
// arrives without (an in-stream error event).
func responsesErrorStatus(errType, code string) int {
	typ := strings.ToLower(errType)
	upper := strings.ToUpper(strings.TrimPrefix(code, "kiro:"))
	switch {
	case code == "context_length_exceeded":
		return http.StatusRequestEntityTooLarge
	case code == "model_not_found" || typ == "not_found":
		return http.StatusNotFound
	case typ == "too_many_requests" || code == "rate_limit_exceeded":
		return http.StatusTooManyRequests
	case typ == "insufficient_quota" || code == "credit_balance_exhausted":
		return http.StatusPaymentRequired
	case code == "access_denied" || code == "kiro:model_requires_user_opt_in" || accessDeniedReasons[upper]:
		return http.StatusForbidden
	case typ == "invalid_request":
		return http.StatusBadRequest
	case code == "server_is_overloaded":
		return http.StatusServiceUnavailable
	case typ == "model_error" || typ == "server_error":
		return http.StatusInternalServerError
	case typ == "" && code != "":
		switch {
		case validationReasons[upper] || invalidCodePrefix.MatchString(code):
			return http.StatusBadRequest
		case quotaReasons[upper]:
			return http.StatusPaymentRequired
		case throttleReasons[upper]:
			return http.StatusTooManyRequests
		}
	}
	return http.StatusInternalServerError
}

// responsesExceptionName names the exception the runtime's error maps to,
// given its status, type and reason.
func responsesExceptionName(status int, errType, reason string) string {
	typ := strings.ToLower(errType)
	switch {
	case status == http.StatusTooManyRequests || strings.Contains(typ, "throttl"):
		return "ThrottlingException"
	case status == http.StatusPaymentRequired || strings.Contains(typ, "quota") || strings.Contains(typ, "insufficient"):
		return "ServiceQuotaExceededException"
	case status == http.StatusForbidden || strings.Contains(typ, "access") || strings.Contains(typ, "denied"):
		if reason == "MODEL_REQUIRES_USER_OPT_IN" {
			return "ValidationException"
		}
		return "AccessDeniedException"
	case typ == "not_found" || (status == http.StatusNotFound && reason == "INVALID_MODEL_ID"):
		return "ValidationException"
	case status == http.StatusBadRequest || status == http.StatusRequestEntityTooLarge || strings.Contains(typ, "validation"):
		return "ValidationException"
	case status == http.StatusServiceUnavailable || strings.Contains(typ, "service_unavailable"):
		return "ServiceUnavailableException"
	case status == http.StatusInternalServerError || typ == "server_error" || typ == "model_error":
		return "InternalServerException"
	}
	if errType != "" {
		return errType
	}
	return "KiroRuntimeServiceException"
}

// modeledExceptionName extracts the exception name from an awsJson __type
// such as "com.amazon.kiro.runtimeservice#ValidationException".
func modeledExceptionName(errType string) string {
	if i := strings.LastIndex(errType, "#"); i >= 0 {
		return errType[i+1:]
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
