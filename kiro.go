package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// Conversation wire types. The field names come from the GenerateAssistantResponse model in
// Kiro's bundled client; the same request is the transport-neutral form the
// CreateResponse body is built from.
// ---------------------------------------------------------------------------

type kiroRequest struct {
	ConversationState            kiroConversationState `json:"conversationState"`
	ProfileArn                   string                `json:"profileArn,omitempty"`
	AgentMode                    string                `json:"agentMode,omitempty"`
	AdditionalModelRequestFields map[string]any        `json:"additionalModelRequestFields,omitempty"`
}

type kiroConversationState struct {
	ChatTriggerType string        `json:"chatTriggerType"`
	ConversationID  string        `json:"conversationId"`
	CurrentMessage  kiroMessage   `json:"currentMessage"`
	History         []kiroMessage `json:"history,omitempty"`
}

// kiroMessage is a union: exactly one of the two pointers is set.
type kiroMessage struct {
	UserInputMessage         *kiroUserInputMessage `json:"userInputMessage,omitempty"`
	AssistantResponseMessage *kiroAssistantMessage `json:"assistantResponseMessage,omitempty"`
}

type kiroUserInputMessage struct {
	Content                 string                       `json:"content"`
	ModelID                 string                       `json:"modelId,omitempty"`
	Origin                  string                       `json:"origin,omitempty"`
	UserInputMessageContext *kiroUserInputMessageContext `json:"userInputMessageContext,omitempty"`
	Images                  []kiroImage                  `json:"images,omitempty"`
	Documents               []kiroDocument               `json:"documents,omitempty"`
	// ToolImages are the pictures tools returned, lifted out of their tool
	// results, which carry text only. Not serialized: each channel decides
	// whether it can show them to the model.
	ToolImages []kiroImage     `json:"-"`
	CachePoint *kiroCachePoint `json:"cachePoint,omitempty"`
}

// kiroImage is a CodeWhisperer ImageBlock. Over AWS JSON 1.0 the source bytes
// blob is a base64 string, which matches Anthropic's source.data directly.
type kiroImage struct {
	Format string          `json:"format"` // png | jpeg | gif | webp
	Source kiroImageSource `json:"source"`
}

type kiroImageSource struct {
	Bytes string `json:"bytes"` // base64-encoded image bytes
}

type kiroUserInputMessageContext struct {
	Tools       []kiroTool       `json:"tools,omitempty"`
	ToolResults []kiroToolResult `json:"toolResults,omitempty"`
}

type kiroTool struct {
	ToolSpecification kiroToolSpecification `json:"toolSpecification"`
}

type kiroToolSpecification struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema kiroInputSchema `json:"inputSchema"`
}

type kiroInputSchema struct {
	JSON json.RawMessage `json:"json"`
}

type kiroToolResult struct {
	ToolUseID string                  `json:"toolUseId"`
	Content   []kiroToolResultContent `json:"content"`
	Status    string                  `json:"status,omitempty"` // "success" | "error"
}

type kiroToolResultContent struct {
	Text string          `json:"text,omitempty"`
	JSON json.RawMessage `json:"json,omitempty"`
}

type kiroAssistantMessage struct {
	Content          string                `json:"content"`
	ToolUses         []kiroToolUse         `json:"toolUses,omitempty"`
	ReasoningContent *kiroReasoningContent `json:"reasoningContent,omitempty"`
	CachePoint       *kiroCachePoint       `json:"cachePoint,omitempty"`
}

// kiroCachePoint is a CodeWhisperer prompt-caching breakpoint. Placing one on
// a message marks the prefix up to it as a cache checkpoint, mirroring
// Anthropic's cache_control. Live-verified against runtime.us-east-1.kiro.dev
// (2026-09): {"type":"default"} is accepted and the stream completes. Only
// GenerateAssistantResponse carries it; CreateResponse has no breakpoints
// because the runtime caches prefixes on its own there, and kiro-cli's engine
// sends none either way.
type kiroCachePoint struct {
	Type string `json:"type"` // "default"
}

// kiroReasoningContent is the CodeWhisperer ReasoningContent union carried on an
// assistant turn in history. Exactly one member is set: reasoningText for normal
// extended thinking (text + signature), or redactedContent for encrypted
// reasoning the backend chose to redact.
type kiroReasoningContent struct {
	ReasoningText   *kiroReasoningText `json:"reasoningText,omitempty"`
	RedactedContent string             `json:"redactedContent,omitempty"` // base64 blob
}

type kiroReasoningText struct {
	Text      string `json:"text"`
	Signature string `json:"signature,omitempty"`
}

type kiroToolUse struct {
	ToolUseID string          `json:"toolUseId"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input,omitempty"`
}

// kiroDocument is a CodeWhisperer DocumentBlock carried on a user turn.
// The shape mirrors the kiro-cli client model: a display name, a format
// enum (csv | doc | md | pdf | txt | xls), and a base64 bytes source.
type kiroDocument struct {
	Name   string             `json:"name"`
	Format string             `json:"format"`
	Source kiroDocumentSource `json:"source"`
}

type kiroDocumentSource struct {
	Bytes string `json:"bytes"` // base64-encoded document bytes
}

// ---------------------------------------------------------------------------
// Parsed streaming events (protocol-agnostic view for the translation layer).
// ---------------------------------------------------------------------------

type kiroEventKind int

const (
	evText kiroEventKind = iota
	evReasoning
	evToolUse
	evMetadata
	evError
	evOther
)

type kiroEvent struct {
	Kind kiroEventKind

	Text string // evText

	ReasoningText      string // evReasoning (partial thinking text chunk)
	ReasoningSignature string // evReasoning (thinking signature; arrives once, after text)
	ReasoningRedacted  string // evReasoning (base64 blob for redacted reasoning)

	ToolUseID string // evToolUse
	ToolName  string // evToolUse (present on first chunk)
	ToolInput string // evToolUse (partial JSON chunk)
	ToolStop  bool   // evToolUse (final chunk for this tool use)

	StopReason string // evMetadata (Kiro stop reason, e.g. END_TURN / TOOL_USE / MAX_TOKENS)

	ErrKind   string // evError
	ErrMsg    string // evError
	ErrReason string // evError (reason code of the failure, e.g. THINKING_SIGNATURE_INVALID)
	ErrStatus int    // evError (HTTP status of the exception the failure maps to; 0 when only the kind is known)
}

// ---------------------------------------------------------------------------
// Client
// ---------------------------------------------------------------------------

// KiroClient talks to the Kiro runtime and control plane. It is
// account-agnostic: every call takes a kiroCredentials for the account it
// should act as. Model requests take the account's CreateResponse path when
// the runtime has that experiment armed for it, and GenerateAssistantResponse
// otherwise.
type KiroClient struct {
	client *http.Client
	// legacy sends GenerateAssistantResponse. See newLegacyHTTPClient.
	legacy *http.Client

	capsMu sync.Mutex
	caps   map[string]*capabilityEntry
}

func NewKiroClient(client *http.Client) *KiroClient {
	c := &KiroClient{client: client, caps: map[string]*capabilityEntry{}}
	// kiro-cli's Node side offers no content encoding, and net/http adds
	// Accept-Encoding: gzip unless compression is off. A caller's custom
	// RoundTripper is used as is.
	if tr, ok := client.Transport.(*http.Transport); ok && !tr.DisableCompression {
		noCompression := tr.Clone()
		noCompression.DisableCompression = true
		c.client = &http.Client{
			Transport:     noCompression,
			CheckRedirect: client.CheckRedirect,
			Jar:           client.Jar,
			Timeout:       client.Timeout,
		}
	}
	c.legacy = newLegacyHTTPClient(c.client)
	return c
}

func (c *KiroClient) runtimeEndpoint(region string) string {
	if region == "" {
		region = "us-east-1"
	}
	return fmt.Sprintf("https://runtime.%s.kiro.dev/", region)
}

// managementEndpoint returns the control-plane root URL for a region.
func (c *KiroClient) managementEndpoint(region string) string {
	if region == "" {
		region = "us-east-1"
	}
	return fmt.Sprintf("https://management.%s.kiro.dev/", region)
}

// postAWSJSON issues one AWS JSON 1.0 operation against a kiro.dev endpoint
// with the identity of kiro-cli's JavaScript SDK. A 2xx response is decoded
// into out (unless nil); anything else is returned as a *kiroHTTPError.
func (c *KiroClient) postAWSJSON(ctx context.Context, client kiroSDKClient, endpoint, target string, maxAttempts int, token string, body, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header["Content-Type"] = []string{"application/x-amz-json-1.0"}
	req.Header["x-amz-target"] = []string{target}
	applyKiroSDKHeaders(req, client, token, maxAttempts)

	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return responsesHTTPError(resp.StatusCode, readSnippet(resp.Body))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out)
}

type streamRecvResult struct {
	ev  *kiroEvent
	err error
}

// kiroStream is an open streaming response.
type kiroStream struct {
	src eventSource

	// Priming can buffer multiple protocol-only events. If its short pre-commit
	// budget expires during a read, Recv takes ownership of pendingRead before it
	// touches the source, so there is never more than one concurrent read.
	primed      []streamRecvResult
	pendingRead <-chan streamRecvResult

	modelID string // concrete model selected for this physical runtime request

	// receiveObserver sees every result exactly once when Recv delivers it;
	// pre-commit inspection itself never invokes the observer.
	receiveObserver func(*kiroEvent, error)
}

// eventSource yields the parsed events of one open upstream stream.
type eventSource interface {
	// Next returns the next event, or io.EOF when the stream ends.
	Next() (*kiroEvent, error)
	// Close releases the stream's resources.
	Close() error
}

// awsEventSource reads the AWS event stream of a GenerateAssistantResponse
// response through smithy-go, which owns the framing, CRC validation and
// header decoding.
type awsEventSource struct {
	resp *http.Response
	dec  *eventStreamDecoder
}

func newAWSEventSource(resp *http.Response) *awsEventSource {
	return &awsEventSource{resp: resp, dec: newEventStreamDecoder(resp.Body)}
}

func (s *awsEventSource) Next() (*kiroEvent, error) {
	msg, err := s.dec.Next()
	if err != nil {
		return nil, err // io.EOF passes through cleanly at end of stream
	}
	if os.Getenv("KIRO_DEBUG_STREAM") != "" {
		fmt.Fprintf(os.Stderr, "[kiro-stream] :message-type=%s :event-type=%s :exception-type=%s payload=%s\n",
			msg.messageType(), msg.eventType(), msg.exceptionType(), msg.payload)
	}
	return parseKiroMessage(msg), nil
}

func (s *awsEventSource) Close() error {
	if s.resp != nil && s.resp.Body != nil {
		return s.resp.Body.Close()
	}
	return nil
}

// runtimeSendBlockedError reports that the dispatch gate rejected a physical
// runtime request. previous preserves a non-2xx response from an initial send
// when the gate rejects the post-refresh retry.
type runtimeSendBlockedError struct {
	cause    error
	previous error
}

func (e *runtimeSendBlockedError) Error() string { return e.cause.Error() }
func (e *runtimeSendBlockedError) Unwrap() error { return e.cause }

// Send issues the request using the supplied credentials and returns a stream
// of events. It takes the account's CreateResponse path when the runtime says
// the create_response_api experiment is armed for it, and
// GenerateAssistantResponse otherwise — the same choice kiro-cli's engine
// makes, down to staying on the old path when the lookup fails.
//
// beforeSend runs immediately before each physical model request, including
// the one-time retry after a 401/403 credential refresh. The capability
// lookup that selects the path precedes it: it carries no conversation and
// is cached per account.
func (c *KiroClient) Send(ctx context.Context, creds kiroCredentials, req *kiroRequest, beforeSend func() error) (*kiroStream, error) {
	token, err := creds.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	region := creds.apiRegion()
	arn := req.ProfileArn
	if arn == "" {
		arn, _ = creds.profileArn(ctx) // best effort; some tiers don't need it
	}
	key := capabilityKey(creds.accountID(), arn)
	caps := c.capabilities(ctx, token, key, region, arn)

	send := func(ctx context.Context, token string) (*kiroStream, error) {
		if caps.createResponse {
			return c.sendCreateResponse(ctx, region, token, arn, req, caps, beforeSend)
		}
		return c.sendGenerateAssistantResponse(ctx, region, token, req, beforeSend)
	}
	stream, err := send(ctx, token)
	if err == nil {
		return stream, nil
	}
	var rejected *kiroHTTPError
	if !errors.As(err, &rejected) || (rejected.Status != http.StatusUnauthorized && rejected.Status != http.StatusForbidden) {
		return nil, err
	}
	// The dispatch gate (beforeSend) runs inside each attempt, after request
	// preparation and immediately before the HTTP request is issued.
	if rerr := creds.refresh(ctx); rerr != nil {
		return nil, rejected
	}
	token, terr := creds.accessToken(ctx)
	if terr != nil {
		return nil, rejected
	}
	stream, err = send(ctx, token)
	if err != nil {
		var blocked *runtimeSendBlockedError
		if errors.As(err, &blocked) {
			return nil, &runtimeSendBlockedError{cause: blocked.cause, previous: rejected}
		}
		return nil, err
	}
	// A refresh may have been due to the token the capability lookup saw
	// fail; let the next request ask again instead of waiting out the backoff.
	c.forgetCapabilities(key)
	return stream, nil
}

// legacyRequestBody is the GenerateAssistantResponse body kiro-cli's engine
// sends through its SDK.
type legacyRequestBody struct {
	ConversationState            kiroConversationState `json:"conversationState"`
	ProfileArn                   string                `json:"profileArn,omitempty"`
	AdditionalModelRequestFields map[string]any        `json:"additionalModelRequestFields,omitempty"`
	AgentMode                    string                `json:"agentMode,omitempty"`
}

// sendGenerateAssistantResponse issues one GenerateAssistantResponse attempt.
// A non-2xx response is returned as a *kiroHTTPError.
func (c *KiroClient) sendGenerateAssistantResponse(ctx context.Context, region, token string, req *kiroRequest, beforeSend func() error) (*kiroStream, error) {
	// Pictures tools returned ride on their user message here.
	attachToolImages(req)
	payload, err := json.Marshal(legacyRequestBody{
		ConversationState:            req.ConversationState,
		ProfileArn:                   req.ProfileArn,
		AdditionalModelRequestFields: req.AdditionalModelRequestFields,
		AgentMode:                    req.AgentMode,
	})
	if err != nil {
		return nil, err
	}

	endpoint := c.runtimeEndpoint(region)
	if os.Getenv("KIRO_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "[kiro-debug] POST %s\n[kiro-debug] body: %s\n", endpoint, payload)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header["Content-Type"] = []string{"application/x-amz-json-1.0"}
	httpReq.Header["x-amz-target"] = []string{"KiroRuntimeService.GenerateAssistantResponse"}
	applyKiroSDKHeaders(httpReq, kiroSDKRuntime, token, 3)
	if req.AgentMode != "" {
		httpReq.Header["x-amzn-kiro-agent-mode"] = []string{req.AgentMode}
	}

	if beforeSend != nil {
		if err := beforeSend(); err != nil {
			return nil, &runtimeSendBlockedError{cause: err}
		}
	}
	resp, err := c.legacy.Do(httpReq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body := readSnippet(resp.Body)
		resp.Body.Close()
		return nil, responsesHTTPError(resp.StatusCode, body)
	}
	return &kiroStream{src: newAWSEventSource(resp)}, nil
}

// attachToolImages moves the pictures tools returned onto their user message,
// the only place this operation carries images.
func attachToolImages(req *kiroRequest) {
	for i := range req.ConversationState.History {
		attachToolImagesTo(req.ConversationState.History[i].UserInputMessage)
	}
	attachToolImagesTo(req.ConversationState.CurrentMessage.UserInputMessage)
}

func attachToolImagesTo(um *kiroUserInputMessage) {
	if um == nil || len(um.ToolImages) == 0 {
		return
	}
	um.Images = append(um.Images, um.ToolImages...)
	um.ToolImages = nil
}

// primeUntil buffers events until ready accepts one, an error/EOF arrives, or
// the total budget expires. On timeout the active read is handed to Recv.
func (s *kiroStream) primeUntil(ctx context.Context, timeout time.Duration, ready func(*kiroEvent) bool) (*kiroEvent, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		ch := s.readAsync()
		select {
		case result := <-ch:
			s.primed = append(s.primed, result)
			if result.err != nil || ready(result.ev) {
				return result.ev, result.err
			}
		case <-timer.C:
			s.pendingRead = ch
			return nil, nil
		case <-ctx.Done():
			s.Close()
			return nil, ctx.Err()
		}
	}
}

func (s *kiroStream) readAsync() <-chan streamRecvResult {
	ch := make(chan streamRecvResult, 1)
	go func() {
		ev, err := s.recvRaw()
		ch <- streamRecvResult{ev: ev, err: err}
	}()
	return ch
}

// setReceiveObserver installs a delivery observer. Primed results are observed
// only when Recv replays them, so pre-commit inspection cannot double-observe.
func (s *kiroStream) setReceiveObserver(observer func(*kiroEvent, error)) {
	s.receiveObserver = observer
}

func (s *kiroStream) deliver(ev *kiroEvent, err error) (*kiroEvent, error) {
	if s.receiveObserver != nil {
		s.receiveObserver(ev, err)
	}
	return ev, err
}

// Recv returns the next parsed event, or io.EOF when the stream ends.
func (s *kiroStream) Recv() (*kiroEvent, error) {
	if len(s.primed) > 0 {
		result := s.primed[0]
		s.primed[0] = streamRecvResult{}
		s.primed = s.primed[1:]
		return s.deliver(result.ev, result.err)
	}
	if s.pendingRead != nil {
		ch := s.pendingRead
		s.pendingRead = nil
		result := <-ch
		return s.deliver(result.ev, result.err)
	}
	ev, err := s.recvRaw()
	return s.deliver(ev, err)
}

// recvRaw reads the next event directly from the source, bypassing the peek
// buffer.
func (s *kiroStream) recvRaw() (*kiroEvent, error) {
	return s.src.Next()
}

// Close releases the underlying response body. It closes directly rather than
// draining first: closing a still-streaming response early, draining to EOF
// could block until the server sends more bytes. The cost is that an HTTP/1.1
// connection carrying the stream is not reused, an acceptable trade for not
// stalling failover and context-size retries, which close a stream before it
// completes.
func (s *kiroStream) Close() error {
	return s.src.Close()
}

func normalizeKiroEventKind(kind string) string {
	return strings.ToLower(strings.TrimSpace(kind))
}

func isKiroErrorEventKind(kind string) bool {
	switch normalizeKiroEventKind(kind) {
	case "invalidstateevent", "internalserverexception",
		"throttlingerror", "throttlingexception",
		"servicequotaexceedederror", "servicequotaexceededexception",
		"conversationexpirederror", "dryrunsucceedevent":
		return true
	default:
		return false
	}
}

// parseKiroMessage converts a raw framed message into a kiroEvent.
func parseKiroMessage(msg *eventMessage) *kiroEvent {
	// Service-level exceptions are flagged in the message headers.
	if msg.messageType() == "exception" {
		errMsg, reason := extractMessageAndReason(msg.payload)
		return &kiroEvent{Kind: evError, ErrKind: msg.exceptionType(), ErrMsg: errMsg, ErrReason: reason}
	}

	eventType := msg.eventType()
	if isKiroErrorEventKind(eventType) {
		// Error-ish union members may use either legacy *Error or AWS-style
		// *Exception names. Preserve the raw kind while classifying aliases
		// case-insensitively downstream.
		errMsg, reason := extractMessageAndReason(msg.payload)
		return &kiroEvent{Kind: evError, ErrKind: eventType, ErrMsg: errMsg, ErrReason: reason}
	}

	switch eventType {
	case "assistantResponseEvent":
		var p struct {
			Content string `json:"content"`
		}
		_ = json.Unmarshal(msg.payload, &p)
		return &kiroEvent{Kind: evText, Text: p.Content}

	case "reasoningContentEvent":
		// Extended-thinking stream: text chunks arrive first, then a single
		// frame carrying the signature; redactedContent appears when the
		// backend encrypts the reasoning. See ReasoningContentEvent in Kiro's
		// bundled CodeWhisperer client.
		var p struct {
			Text            string `json:"text"`
			Signature       string `json:"signature"`
			RedactedContent string `json:"redactedContent"`
		}
		_ = json.Unmarshal(msg.payload, &p)
		return &kiroEvent{
			Kind:               evReasoning,
			ReasoningText:      p.Text,
			ReasoningSignature: p.Signature,
			ReasoningRedacted:  p.RedactedContent,
		}

	case "toolUseEvent":
		var p struct {
			ToolUseID string          `json:"toolUseId"`
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
			Stop      bool            `json:"stop"`
		}
		_ = json.Unmarshal(msg.payload, &p)
		return &kiroEvent{
			Kind:      evToolUse,
			ToolUseID: p.ToolUseID,
			ToolName:  p.Name,
			ToolInput: rawToInputString(p.Input),
			ToolStop:  p.Stop,
		}

	case "metadataEvent":
		// Terminal frame. stopReason is the backend's authoritative finish
		// reason (END_TURN / TOOL_USE / MAX_TOKENS / ...).
		var p struct {
			StopReason string `json:"stopReason"`
		}
		_ = json.Unmarshal(msg.payload, &p)
		return &kiroEvent{Kind: evMetadata, StopReason: p.StopReason}

	default:
		// codeReferenceEvent, followupPromptEvent, supplementaryWebLinksEvent,
		// contextUsageEvent, etc. are not needed for the Anthropic mapping.
		return &kiroEvent{Kind: evOther}
	}
}

// rawToInputString turns a toolUse "input" chunk into a string. The field may
// arrive as a JSON string chunk ("...") or a raw JSON fragment; both are
// concatenated as text on the Anthropic side.
func rawToInputString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return string(raw)
}

// extractMessageAndReason pulls the human-readable message and the machine
// reason code (CodeWhisperer ValidationException carries {message, reason})
// out of an error payload. reason is "" when absent.
func extractMessageAndReason(payload []byte) (message, reason string) {
	var p struct {
		Message string `json:"message"`
		Msg     string `json:"Message"`
		Reason  string `json:"reason"`
	}
	if err := json.Unmarshal(payload, &p); err == nil {
		reason = p.Reason
		switch {
		case p.Message != "":
			return p.Message, reason
		case p.Msg != "":
			return p.Msg, reason
		}
	}
	return string(payload), reason
}

// reason returns the machine-readable reason code of the error, or "".
func (e *kiroHTTPError) reason() string {
	return e.ReasonCode
}

// kiroHTTPError carries a non-2xx runtime response or a failed turn. Kind is
// the exception the runtime's error maps to (e.g.
// "ServiceQuotaExceededException"); ReasonCode is its machine-readable reason
// when the error carried one.
type kiroHTTPError struct {
	Status     int
	Body       string
	ReasonCode string
	Kind       string
}

func (e *kiroHTTPError) Error() string {
	return fmt.Sprintf("kiro runtime returned %d: %s", e.Status, e.Body)
}

// kiroModelInfo describes one model returned by ListAvailableModels.
type kiroModelInfo struct {
	ModelID   string `json:"modelId"`
	ModelName string `json:"modelName"`
	// Some responses flag the account default; we surface it best-effort.
	Default   bool `json:"default"`
	IsDefault bool `json:"isDefault"`
	// Per-model schema describing where reasoning-effort / max_tokens go.
	AdditionalModelRequestFieldsSchema json.RawMessage `json:"additionalModelRequestFieldsSchema"`
	// Context window limits.
	TokenLimits struct {
		MaxInputTokens  int `json:"maxInputTokens"`
		MaxOutputTokens int `json:"maxOutputTokens"`
	} `json:"tokenLimits"`
	// Per-model credit consumption multiplier returned by the control plane
	// (e.g. 1.3 means each request costs 1.3x the base credit). Display-only;
	// the real per-request cost comes from the stream's metering event.
	RateMultiplier float64 `json:"rateMultiplier,omitempty"`
	RateUnit       string  `json:"rateUnit,omitempty"`
	// Human-readable model description.
	Description string `json:"description,omitempty"`
	// Lifecycle status, e.g. "ACTIVE", "LEGACY".
	Status string `json:"status,omitempty"`
	// Accepted input modalities, e.g. ["text", "image"].
	SupportedInputTypes []string `json:"supportedInputTypes,omitempty"`
	// Prompt-caching capability.
	PromptCaching *struct {
		SupportsPromptCaching             bool `json:"supportsPromptCaching"`
		MaximumCacheCheckpointsPerRequest int  `json:"maximumCacheCheckpointsPerRequest,omitempty"`
		MinimumTokensPerCacheCheckpoint   int  `json:"minimumTokensPerCacheCheckpoint,omitempty"`
	} `json:"promptCaching,omitempty"`
}

// acceptsImages reports whether the model lists IMAGE among its input types.
func (m kiroModelInfo) acceptsImages() bool {
	for _, t := range m.SupportedInputTypes {
		if strings.EqualFold(strings.TrimSpace(t), "IMAGE") {
			return true
		}
	}
	return false
}

// maxTokensRange reports the [min, max] the model accepts for the additional
// "max_tokens" field, and whether the model accepts it at all (its schema must
// declare max_tokens). Returns ok=false for models with no schema (e.g. "auto",
// claude-sonnet-4.5).
func (m kiroModelInfo) maxTokensRange() (min, max int, ok bool) {
	if len(m.AdditionalModelRequestFieldsSchema) == 0 {
		return 0, 0, false
	}
	var schema struct {
		Properties map[string]struct {
			Maximum int `json:"maximum"`
			Minimum int `json:"minimum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(m.AdditionalModelRequestFieldsSchema, &schema); err != nil {
		return 0, 0, false
	}
	node, present := schema.Properties["max_tokens"]
	if !present {
		return 0, 0, false
	}
	max = node.Maximum
	if max <= 0 {
		max = m.TokenLimits.MaxOutputTokens
	}
	if max <= 0 {
		return 0, 0, false
	}
	min = node.Minimum
	if min < 1 {
		min = 1
	}
	return min, max, true
}

// allEffortLevels is the full set of reasoning-effort levels, ordered low..high.
// Used when reporting per-model capabilities.
var allEffortLevels = []string{"low", "medium", "high", "xhigh", "max"}

// effortConfig describes a model's reasoning-effort capability, mirroring
// Kiro's own extraction (schemaPath is "output_config" or "reasoning").
type effortConfig struct {
	SchemaPath string   // where the effort value is placed in additionalModelRequestFields
	Levels     []string // advertised levels, ordered low..high
}

// has reports whether the model advertises the given effort level.
func (e effortConfig) has(level string) bool {
	for _, l := range e.Levels {
		if l == level {
			return true
		}
	}
	return false
}

// max returns the highest advertised effort level.
func (e effortConfig) max() string {
	if len(e.Levels) == 0 {
		return ""
	}
	return e.Levels[len(e.Levels)-1]
}

// min returns the lowest advertised effort level.
func (e effortConfig) min() string {
	if len(e.Levels) == 0 {
		return ""
	}
	return e.Levels[0]
}

// clamp returns desired if the model advertises it, else the highest level.
func (e effortConfig) clamp(desired string) string {
	for _, l := range e.Levels {
		if l == desired {
			return desired
		}
	}
	return e.max()
}

// effort extracts the reasoning-effort schema from a model's
// additionalModelRequestFieldsSchema. Returns ok=false when the model does not
// support effort (e.g. "auto", claude-sonnet-4.5).
func (m kiroModelInfo) effort() (effortConfig, bool) {
	if len(m.AdditionalModelRequestFieldsSchema) == 0 {
		return effortConfig{}, false
	}
	var schema struct {
		Properties map[string]struct {
			Properties map[string]struct {
				Enum []string `json:"enum"`
			} `json:"properties"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(m.AdditionalModelRequestFieldsSchema, &schema); err != nil {
		return effortConfig{}, false
	}
	// Kiro looks for effort under either "output_config" or "reasoning".
	for _, path := range []string{"output_config", "reasoning"} {
		if node, ok := schema.Properties[path]; ok {
			if eff, ok := node.Properties["effort"]; ok && len(eff.Enum) > 0 {
				return effortConfig{SchemaPath: path, Levels: eff.Enum}, true
			}
		}
	}
	return effortConfig{}, false
}

// ---------------------------------------------------------------------------
// Account usage / limits (GetUsageLimits).
//
// GetUsageLimits is a KiroControlPlaneBearerService operation served from
// management.<region>.kiro.dev, like ListAvailableModels and
// ListAvailableProfiles. The official CLI calls it as an AWS JSON operation,
// and so does this service.
// ---------------------------------------------------------------------------

// kiroUsage is a parsed, page-friendly view of a GetUsageLimits response. Raw
// preserves the full upstream JSON so the admin page can surface every field.
type kiroUsage struct {
	SubscriptionTitle string           `json:"subscription_title,omitempty"`
	SubscriptionType  string           `json:"subscription_type,omitempty"`
	Email             string           `json:"email,omitempty"`
	UserID            string           `json:"user_id,omitempty"`
	NextDateReset     float64          `json:"next_date_reset,omitempty"` // Unix seconds
	ResetAt           string           `json:"reset_at,omitempty"`        // RFC3339 (from NextDateReset)
	OverageStatus     string           `json:"overage_status,omitempty"`
	Credit            *kiroCreditUsage `json:"credit,omitempty"`
	Raw               json.RawMessage  `json:"raw,omitempty"`
}

// kiroCreditUsage is the CREDIT line of usageBreakdownList. Remaining merges
// the plan balance, an active free trial, bonus credit packs, and purchased
// add-on credits, because the runtime spends all of them; it is the routing
// balance, not just the plan line.
type kiroCreditUsage struct {
	DisplayName     string  `json:"display_name,omitempty"`
	Unit            string  `json:"unit,omitempty"`
	Currency        string  `json:"currency,omitempty"`
	Used            float64 `json:"used"`
	Limit           float64 `json:"limit"`
	Remaining       float64 `json:"remaining"`
	OverageCap      float64 `json:"overage_cap,omitempty"`
	OverageRate     float64 `json:"overage_rate,omitempty"`
	FreeTrialActive bool    `json:"free_trial_active,omitempty"`
	FreeTrialUsed   float64 `json:"free_trial_used,omitempty"`
	FreeTrialLimit  float64 `json:"free_trial_limit,omitempty"`
	// Bonus credit packs and purchased add-on credits attached to the CREDIT
	// breakdown line (2.21.x wire members `bonuses` / `addOnMetadata`). Decoded
	// leniently: an unexpected upstream shape yields nil, never an error.
	BonusPacks []kiroBonusPack `json:"bonus_packs,omitempty"`
	AddOn      *kiroAddOnUsage `json:"add_on,omitempty"`
}

// kiroBonusPack is one granted credit pack on the CREDIT line's `bonuses`
// list, with its own balance and expiry (mirrors how the official CLI lists
// "Bonus Credits" beside the plan balance).
type kiroBonusPack struct {
	Name      string  `json:"name,omitempty"`
	Used      float64 `json:"used"`
	Total     float64 `json:"total"`
	ExpiresAt string  `json:"expires_at,omitempty"` // RFC3339 or verbatim, best effort
}

// kiroAddOnUsage summarizes purchased add-on credits (CREDIT line member
// `addOnMetadata`: add_ons / add_on_total_limit / add_on_total_usage).
type kiroAddOnUsage struct {
	Count int     `json:"count,omitempty"` // number of packs, when the wire carries a list
	Used  float64 `json:"used"`
	Limit float64 `json:"limit"`
}

// usageLimitsWire mirrors the fields of a GetUsageLimits response we care about.
type usageLimitsWire struct {
	NextDateReset    float64 `json:"nextDateReset"`
	SubscriptionInfo struct {
		SubscriptionTitle string `json:"subscriptionTitle"`
		Type              string `json:"type"`
	} `json:"subscriptionInfo"`
	OverageConfiguration struct {
		OverageStatus string `json:"overageStatus"`
	} `json:"overageConfiguration"`
	UserInfo struct {
		Email  string `json:"email"`
		UserID string `json:"userId"`
	} `json:"userInfo"`
	UsageBreakdownList []struct {
		ResourceType              string  `json:"resourceType"`
		DisplayName               string  `json:"displayName"`
		Unit                      string  `json:"unit"`
		Currency                  string  `json:"currency"`
		CurrentUsage              float64 `json:"currentUsage"`
		CurrentUsageWithPrecision float64 `json:"currentUsageWithPrecision"`
		UsageLimit                float64 `json:"usageLimit"`
		UsageLimitWithPrecision   float64 `json:"usageLimitWithPrecision"`
		OverageCap                float64 `json:"overageCap"`
		OverageCapWithPrecision   float64 `json:"overageCapWithPrecision"`
		OverageRate               float64 `json:"overageRate"`
		FreeTrialInfo             *struct {
			FreeTrialStatus           string  `json:"freeTrialStatus"`
			CurrentUsage              float64 `json:"currentUsage"`
			CurrentUsageWithPrecision float64 `json:"currentUsageWithPrecision"`
			UsageLimit                float64 `json:"usageLimit"`
			UsageLimitWithPrecision   float64 `json:"usageLimitWithPrecision"`
		} `json:"freeTrialInfo"`
		// Decoded leniently after the strict pass (see parseBonusPacks /
		// parseAddOnMetadata): their inner shapes are newer than the ones this
		// service live-verified, so a mismatch must not fail the whole usage
		// decode.
		Bonuses       json.RawMessage `json:"bonuses,omitempty"`
		AddOnMetadata json.RawMessage `json:"addOnMetadata,omitempty"`
	} `json:"usageBreakdownList"`
}

// friendlySubscriptionType turns a raw subscription enum such as
// "Q_DEVELOPER_STANDALONE_PRO_PLUS" into a human label like "Pro+". Unknown
// values fall back to a title-cased form of the tier suffix.
func friendlySubscriptionType(raw string) string {
	if raw == "" {
		return ""
	}
	s := strings.ToUpper(strings.TrimSpace(raw))
	// Drop the common product prefixes, leaving the tier (FREE / PRO / PRO_PLUS / POWER).
	for _, p := range []string{"Q_DEVELOPER_STANDALONE_", "Q_DEVELOPER_", "QDEVELOPER_"} {
		s = strings.TrimPrefix(s, p)
	}
	switch s {
	case "FREE":
		return "Free"
	case "PRO":
		return "Pro"
	case "PRO_PLUS", "PROPLUS":
		return "Pro+"
	case "POWER":
		return "Power"
	case "ENTERPRISE":
		return "Enterprise"
	}
	// Fallback: "SOME_TIER" -> "Some Tier".
	return titleCaseWords(strings.ReplaceAll(s, "_", " "))
}

// friendlyUnit turns a raw usage unit enum into a readable label.
func friendlyUnit(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "INVOCATIONS", "INVOCATION":
		return "次调用"
	case "CREDIT", "CREDITS":
		return "credits"
	case "TOKENS", "TOKEN":
		return "tokens"
	default:
		return titleCaseWords(strings.ToLower(strings.ReplaceAll(raw, "_", " ")))
	}
}

// titleCaseWords upper-cases the first letter of each space-separated word.
func titleCaseWords(s string) string {
	parts := strings.Fields(s)
	for i, p := range parts {
		if p == "" {
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + strings.ToLower(p[1:])
	}
	return strings.Join(parts, " ")
}

// pick returns the precise value when present, else the integer fallback.
func pick(precise, fallback float64) float64 {
	if precise != 0 {
		return precise
	}
	return fallback
}

// parseBonusPacks decodes the CREDIT line's `bonuses` member into packs.
// Lenient by design: the member is newer than the shapes this service
// live-verified, so any mismatch (wrong container, string expiry, absent
// fields) yields nil or a best-effort pack instead of a decode error on the
// hot usage path.
func parseBonusPacks(raw json.RawMessage) []kiroBonusPack {
	if len(raw) == 0 {
		return nil
	}
	var packs []struct {
		Name                      string          `json:"name"`
		CurrentUsage              float64         `json:"currentUsage"`
		CurrentUsageWithPrecision float64         `json:"currentUsageWithPrecision"`
		UsageLimit                float64         `json:"usageLimit"`
		UsageLimitWithPrecision   float64         `json:"usageLimitWithPrecision"`
		ExpiresAt                 json.RawMessage `json:"expiresAt"`
	}
	if err := json.Unmarshal(raw, &packs); err != nil {
		return nil
	}
	var out []kiroBonusPack
	for _, p := range packs {
		out = append(out, kiroBonusPack{
			Name:      p.Name,
			Used:      pick(p.CurrentUsageWithPrecision, p.CurrentUsage),
			Total:     pick(p.UsageLimitWithPrecision, p.UsageLimit),
			ExpiresAt: parseFlexibleTimestamp(p.ExpiresAt),
		})
	}
	return out
}

// parseAddOnMetadata decodes the CREDIT line's `addOnMetadata` member
// ({addOns, addOnTotalLimit, addOnTotalUsage}). `addOns` may be a pack list or
// a bare count depending on tier; both render as a pack count. Lenient like
// parseBonusPacks: nil on any surprise.
func parseAddOnMetadata(raw json.RawMessage) *kiroAddOnUsage {
	if len(raw) == 0 {
		return nil
	}
	var m struct {
		AddOns          json.RawMessage `json:"addOns"`
		AddOnTotalUsage float64         `json:"addOnTotalUsage"`
		AddOnTotalLimit float64         `json:"addOnTotalLimit"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	if m.AddOnTotalLimit == 0 && m.AddOnTotalUsage == 0 && len(m.AddOns) == 0 {
		return nil
	}
	addOn := &kiroAddOnUsage{Used: m.AddOnTotalUsage, Limit: m.AddOnTotalLimit}
	var list []any
	if err := json.Unmarshal(m.AddOns, &list); err == nil {
		addOn.Count = len(list)
	} else {
		var n float64
		if err := json.Unmarshal(m.AddOns, &n); err == nil {
			addOn.Count = int(n)
		}
	}
	return addOn
}

// parseFlexibleTimestamp renders a wire timestamp as RFC3339 when it is a Unix
// seconds number (the breakdown entries use the same epoch convention as
// nextDateReset), passes through RFC3339 strings verbatim, and returns ""
// for anything else.
func parseFlexibleTimestamp(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var secs float64
	if err := json.Unmarshal(raw, &secs); err == nil && secs > 0 {
		return time.Unix(int64(secs), 0).UTC().Format(time.RFC3339)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if _, err := time.Parse(time.RFC3339, s); err == nil {
			return s
		}
	}
	return ""
}

// parseKiroUsage turns a raw GetUsageLimits body into a kiroUsage. The CREDIT
// breakdown line drives the balance; an ACTIVE free trial is merged into the
// totals. Raw is retained verbatim for full display.
func parseKiroUsage(raw []byte) (*kiroUsage, error) {
	var w usageLimitsWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, fmt.Errorf("decode usage: %w", err)
	}

	u := &kiroUsage{
		SubscriptionTitle: w.SubscriptionInfo.SubscriptionTitle,
		SubscriptionType:  friendlySubscriptionType(w.SubscriptionInfo.Type),
		Email:             w.UserInfo.Email,
		UserID:            w.UserInfo.UserID,
		NextDateReset:     w.NextDateReset,
		OverageStatus:     w.OverageConfiguration.OverageStatus,
		Raw:               json.RawMessage(raw),
	}
	if w.NextDateReset > 0 {
		u.ResetAt = time.Unix(int64(w.NextDateReset), 0).UTC().Format(time.RFC3339)
	}

	for _, b := range w.UsageBreakdownList {
		if b.ResourceType != "CREDIT" && b.DisplayName != "Credit" && b.DisplayName != "Credits" {
			continue
		}
		c := &kiroCreditUsage{
			DisplayName: b.DisplayName,
			Unit:        friendlyUnit(b.Unit),
			Currency:    b.Currency,
			Used:        pick(b.CurrentUsageWithPrecision, b.CurrentUsage),
			Limit:       pick(b.UsageLimitWithPrecision, b.UsageLimit),
			OverageCap:  pick(b.OverageCapWithPrecision, b.OverageCap),
			OverageRate: b.OverageRate,
		}
		if ft := b.FreeTrialInfo; ft != nil && ft.FreeTrialStatus == "ACTIVE" {
			c.FreeTrialActive = true
			c.FreeTrialUsed = pick(ft.CurrentUsageWithPrecision, ft.CurrentUsage)
			c.FreeTrialLimit = pick(ft.UsageLimitWithPrecision, ft.UsageLimit)
			c.Used += c.FreeTrialUsed
			c.Limit += c.FreeTrialLimit
		}
		c.BonusPacks = parseBonusPacks(b.Bonuses)
		c.AddOn = parseAddOnMetadata(b.AddOnMetadata)
		c.Remaining = c.Limit - c.Used
		// Bonus packs and purchased add-on credits stay spendable on the runtime
		// after the plan balance is gone, so they count toward Remaining just
		// like an active free trial already does above. Without this, a
		// bonus-only account is classified as depleted and starved even though
		// every runtime request would succeed.
		for _, pack := range c.BonusPacks {
			if r := pack.Total - pack.Used; r > 0 {
				c.Remaining += r
			}
		}
		if c.AddOn != nil {
			if r := c.AddOn.Limit - c.AddOn.Used; r > 0 {
				c.Remaining += r
			}
		}
		if c.Remaining < 0 {
			c.Remaining = 0
		}
		u.Credit = c
		break
	}
	return u, nil
}

// usageLimitsRequest is the body of a GetUsageLimits call. isEmailRequired is
// the one member the official client does not send: this service asks for the
// email because the admin page lists accounts by it.
type usageLimitsRequest struct {
	ProfileArn      string `json:"profileArn,omitempty"`
	Origin          string `json:"origin"`
	IsEmailRequired bool   `json:"isEmailRequired,omitempty"`
}

// GetUsage fetches the account's usage/limits from the control plane. On a
// 401/403 the token is force-refreshed and the request retried once.
func (c *KiroClient) GetUsage(ctx context.Context, creds kiroCredentials) (*kiroUsage, error) {
	token, err := creds.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	arn, _ := creds.profileArn(ctx) // best effort; some tiers don't need it
	region := creds.apiRegion()

	raw, err := c.usageRaw(ctx, region, token, arn)
	if isAuthRejected(err) {
		if rerr := creds.refresh(ctx); rerr == nil {
			if token, terr := creds.accessToken(ctx); terr == nil {
				raw, err = c.usageRaw(ctx, region, token, arn)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	return parseKiroUsage(raw)
}

// usageRaw performs one GetUsageLimits call and returns the raw response body.
func (c *KiroClient) usageRaw(ctx context.Context, region, token, arn string) (json.RawMessage, error) {
	var raw json.RawMessage
	err := c.postAWSJSON(ctx, kiroSDKControlPlane, c.managementEndpoint(region),
		"KiroControlPlaneBearerService.GetUsageLimits", 1, token, usageLimitsRequest{
			ProfileArn:      arn,
			Origin:          kiroOrigin,
			IsEmailRequired: true,
		}, &raw)
	return raw, err
}

// listAvailableModelsWire mirrors a ListAvailableModels response. defaultModel
// names the account's default model — the resolution target for client
// "auto"/"default" requests; the real backend sends it as an object
// ({"modelId": "auto"}, seen in a captured response), so it is decoded
// leniently via defaultModelID. nextToken pages the catalog: the official
// CLI's smithy model carries maxResults/nextToken (though its client never
// loops), so we follow the token defensively when the backend starts paging.
type listAvailableModelsWire struct {
	Models       []kiroModelInfo `json:"models"`
	DefaultModel json.RawMessage `json:"defaultModel"`
	NextToken    string          `json:"nextToken"`
}

// defaultModelID extracts the default model id from the defaultModel member:
// an object {"modelId": "..."} (the observed wire shape) or a bare string.
// Any other shape yields "".
func defaultModelID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var obj struct {
		ModelID string `json:"modelId"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && obj.ModelID != "" {
		return obj.ModelID
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	return ""
}

// listModelsPageLimit bounds the defensive pagination loop: far beyond any
// observed catalog size, so a backend echo of nextToken cannot spin forever.
const listModelsPageLimit = 8

// listAvailableModelsRequest is the body of a ListAvailableModels call.
type listAvailableModelsRequest struct {
	Origin     string `json:"origin"`
	ProfileArn string `json:"profileArn,omitempty"`
	NextToken  string `json:"nextToken,omitempty"`
}

// ListModels queries the Kiro control plane for the model IDs available to this
// account (KiroControlPlaneBearerService.ListAvailableModels). When the
// response names a defaultModel, the matching entry is flagged Default so
// client "auto" requests resolve to the backend's own default.
func (c *KiroClient) ListModels(ctx context.Context, creds kiroCredentials) ([]kiroModelInfo, error) {
	token, err := creds.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	arn, _ := creds.profileArn(ctx) // best effort; some tiers don't need it
	endpoint := c.managementEndpoint(creds.apiRegion())

	var merged []kiroModelInfo
	var defaultModel string
	nextToken := ""
	for page := 0; ; page++ {
		var out listAvailableModelsWire
		err := c.postAWSJSON(ctx, kiroSDKControlPlane, endpoint,
			"KiroControlPlaneBearerService.ListAvailableModels", 3, token,
			listAvailableModelsRequest{Origin: kiroOrigin, ProfileArn: arn, NextToken: nextToken}, &out)
		if err != nil {
			return nil, fmt.Errorf("decode models: %w", err)
		}

		merged = append(merged, out.Models...)
		if id := defaultModelID(out.DefaultModel); id != "" {
			defaultModel = id
		}
		if out.NextToken == "" || page+1 >= listModelsPageLimit {
			break
		}
		nextToken = out.NextToken
	}

	if defaultModel != "" {
		for i := range merged {
			if strings.EqualFold(merged[i].ModelID, defaultModel) {
				merged[i].Default = true
				break
			}
		}
	}
	return merged, nil
}

// ResolveProfileArn returns the first profile arn the account may use
// (AmazonCodeWhispererService.ListAvailableProfiles).
func (c *KiroClient) ResolveProfileArn(ctx context.Context, region, token string) (string, error) {
	var out struct {
		Profiles []struct {
			Arn string `json:"arn"`
		} `json:"profiles"`
	}
	if err := c.postAWSJSON(ctx, kiroSDKControlPlane, c.managementEndpoint(region),
		"AmazonCodeWhispererService.ListAvailableProfiles", 3, token, struct{}{}, &out); err != nil {
		return "", err
	}
	if len(out.Profiles) == 0 || out.Profiles[0].Arn == "" {
		return "", fmt.Errorf("no profiles returned")
	}
	return out.Profiles[0].Arn, nil
}

// isAuthRejected reports whether an upstream call was rejected with 401/403.
func isAuthRejected(err error) bool {
	var he *kiroHTTPError
	return errors.As(err, &he) && (he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden)
}
