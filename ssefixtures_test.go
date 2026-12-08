package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Fixtures for the model transport. Each *Frame helper renders the
// server-sent events an upstream outcome arrives as on CreateResponse, in the
// shapes captured from kiro-cli 3.8.2.

// sseFrame renders one server-sent event: the event-name line plus the data
// line that repeats the type.
func sseFrame(event string, payload any) []byte {
	data, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return []byte("event: " + event + "\ndata: " + string(data) + "\n\n")
}

// contentFrame streams one chunk of assistant text.
func contentFrame(text string) []byte {
	return sseFrame("response.output_text.delta", map[string]any{
		"type": "response.output_text.delta", "sequence_number": 4,
		"item_id": "msg_1", "output_index": 0, "content_index": 0, "delta": text,
	})
}

// reasoningFrame streams one chunk of thinking text.
func reasoningFrame(text string) []byte {
	return sseFrame("response.reasoning_text.delta", map[string]any{
		"type": "response.reasoning_text.delta", "sequence_number": 3,
		"item_id": "rs_1", "output_index": 0, "content_index": 0, "delta": text,
	})
}

// errorFrame streams a failed turn after its 200.
func errorFrame(err map[string]any) []byte {
	return sseFrame("error", map[string]any{"type": "error", "sequence_number": 2, "error": err})
}

// failureFrame streams a failed turn carrying the runtime's error object.
func failureFrame(errType, code, message string) []byte {
	err := map[string]any{"type": errType, "message": message}
	if code != "" {
		err["code"] = code
	}
	return errorFrame(err)
}

// serverErrorFrame streams an upstream failure.
func serverErrorFrame(message string) []byte { return failureFrame("server_error", "", message) }

// throttleFrame streams a rate-limit failure.
func throttleFrame(message string) []byte {
	return failureFrame("too_many_requests", "rate_limit_exceeded", message)
}

// validationFrame streams a request the runtime refused.
func validationFrame(message string) []byte { return failureFrame("invalid_request", "", message) }

// quotaErrorFrame streams a credit-exhausted failure.
func quotaErrorFrame(message string) []byte { return failureFrame("insufficient_quota", "", message) }

// promptTooLongFrame streams the context-size rejection as a failed turn.
func promptTooLongFrame() []byte {
	return errorFrame(map[string]any{
		"type": "invalid_request", "code": "context_length_exceeded", "message": "prompt exceeds context",
	})
}

// promptTooLongBody is the context-size rejection as an HTTP response body.
func promptTooLongBody() string {
	return `{"error":{"message":"prompt exceeds context","type":"invalid_request_error","param":"input","code":"context_length_exceeded"}}`
}

func thinkingSignatureExceptionFrame() []byte {
	return errorFrame(map[string]any{
		"type": "invalid_request", "code": "THINKING_SIGNATURE_INVALID", "message": "stale signature",
	})
}

func genericValidationExceptionFrame() []byte {
	return errorFrame(map[string]any{
		"type": "invalid_request", "code": "OTHER_ERROR", "message": "bad request",
	})
}

// toolInputText turns a toolUse input chunk into argument text: the old stream
// carried partial JSON as a string chunk, or a whole object.
func toolInputText(rawInput string) string {
	var chunk string
	if json.Unmarshal([]byte(rawInput), &chunk) == nil {
		return chunk
	}
	return strings.TrimSpace(rawInput)
}

// toolUseFrame streams a tool call. A frame with a name opens it, one with
// input streams arguments, and stop closes it; a single frame carrying all
// three is the whole call.
func toolUseFrame(id, name, rawInput string, stop bool) []byte {
	itemID := "fc_" + id
	args := toolInputText(rawInput)
	var out []byte
	if name != "" {
		out = append(out, sseFrame("response.output_item.added", map[string]any{
			"type": "response.output_item.added", "sequence_number": 3, "output_index": 1,
			"item": map[string]any{"type": "function_call", "id": itemID, "call_id": id, "name": name, "arguments": ""},
		})...)
	}
	if args != "" {
		out = append(out, sseFrame("response.function_call_arguments.delta", map[string]any{
			"type": "response.function_call_arguments.delta", "sequence_number": 4,
			"item_id": itemID, "output_index": 1, "delta": args,
		})...)
	}
	if stop {
		out = append(out, sseFrame("response.function_call_arguments.done", map[string]any{
			"type": "response.function_call_arguments.done", "sequence_number": 5,
			"item_id": itemID, "output_index": 1, "arguments": args,
		})...)
	}
	return out
}

// metadataFrame ends the stream with the given stop reason and the trailing
// [DONE] marker.
func metadataFrame(reason string) []byte {
	status, event := "completed", "response.completed"
	response := map[string]any{"id": "resp_1", "status": status, "incomplete_details": nil, "output": []any{}, "usage": map[string]any{}}
	if reason == "MAX_TOKENS" {
		status, event = "incomplete", "response.incomplete"
		response["status"] = status
		response["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
	}
	out := sseFrame(event, map[string]any{"type": event, "sequence_number": 9, "response": response})
	return append(out, "data: [DONE]\n\n"...)
}

// protocolEventFrame renders an event the old stream interleaved with content.
func protocolEventFrame(kind, payload string) []byte {
	switch kind {
	case "reasoningContentEvent":
		var p struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal([]byte(payload), &p)
		return reasoningFrame(p.Text)
	case "toolUseEvent":
		var p struct {
			ToolUseID string          `json:"toolUseId"`
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
			Stop      bool            `json:"stop"`
		}
		_ = json.Unmarshal([]byte(payload), &p)
		return toolUseFrame(p.ToolUseID, p.Name, string(p.Input), p.Stop)
	case "metadataEvent":
		var p struct {
			StopReason string `json:"stopReason"`
		}
		_ = json.Unmarshal([]byte(payload), &p)
		return metadataFrame(p.StopReason)
	}
	// Every stream opens with lifecycle frames the proxy reads past.
	return sseFrame("response.created", map[string]any{
		"type": "response.created", "sequence_number": 0,
		"response": map[string]any{"id": "resp_1", "status": "in_progress"},
	})
}

func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func concatFrames(frames ...[]byte) []byte {
	var out []byte
	for _, f := range frames {
		out = append(out, f...)
	}
	return out
}

// featureConfigurationBody is a GetFeatureConfiguration response body; armed
// selects between an account the CreateResponse experiments are enabled for
// and one on the control arm.
func featureConfigurationBody(armed bool) string {
	if !armed {
		return `{"configuration":{}}`
	}
	return fmt.Sprintf(`{"configuration":{%q:"create_response",%q:true}}`,
		featureKey("create_response_api"), featureKey("vibe_to_default_v2_routing_enabled"))
}

// decodeModelRequest reads the body of a model request back into the
// transport-neutral kiroRequest, whichever runtime operation it was sent
// with, so tests can reason about the conversation the proxy sent.
func decodeModelRequest(r *http.Request) (*kiroRequest, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(r.URL.Path, "/v1/responses") {
		var legacy kiroRequest
		if err := json.Unmarshal(body, &legacy); err != nil {
			return nil, err
		}
		return &legacy, nil
	}
	var wire struct {
		Model      string                   `json:"model"`
		Input      []json.RawMessage        `json:"input"`
		Tools      []createResponseTool     `json:"tools"`
		ProfileArn string                   `json:"profileArn"`
		Metadata   map[string]string        `json:"metadata"`
		Reasoning  *createResponseReasoning `json:"reasoning"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return nil, err
	}
	req := &kiroRequest{
		ConversationState: kiroConversationState{
			ConversationID: strings.TrimPrefix(wire.Metadata["kiro:conversation_id"], "sess_"),
		},
		ProfileArn: wire.ProfileArn,
		AgentMode:  wire.Metadata["kiro:agent_mode"],
	}
	if wire.Reasoning != nil && wire.Reasoning.Effort != "" {
		req.AdditionalModelRequestFields = map[string]any{
			"reasoning": map[string]any{"effort": wire.Reasoning.Effort},
		}
	}

	var messages []kiroMessage
	var pending []kiroToolResult
	var assistant *kiroAssistantMessage
	closeAssistant := func() {
		if assistant != nil {
			messages = append(messages, kiroMessage{AssistantResponseMessage: assistant})
			assistant = nil
		}
	}
	for _, raw := range wire.Input {
		var head struct {
			Type string `json:"type"`
			Role string `json:"role"`
		}
		if err := json.Unmarshal(raw, &head); err != nil {
			return nil, err
		}
		switch {
		case head.Type == "function_call_output":
			var it createResponseFunctionCallOutput
			if err := json.Unmarshal(raw, &it); err != nil {
				return nil, err
			}
			pending = append(pending, kiroToolResult{
				ToolUseID: it.CallID,
				Content:   []kiroToolResultContent{{Text: strings.TrimPrefix(it.Output, "Error: ")}},
				Status:    map[bool]string{true: "error", false: "success"}[strings.HasPrefix(it.Output, "Error: ")],
			})

		case head.Type == "function_call":
			var it createResponseFunctionCall
			if err := json.Unmarshal(raw, &it); err != nil {
				return nil, err
			}
			if assistant == nil {
				assistant = &kiroAssistantMessage{}
			}
			assistant.ToolUses = append(assistant.ToolUses, kiroToolUse{
				ToolUseID: it.CallID, Name: it.Name, Input: json.RawMessage(it.Arguments),
			})

		case head.Type == "reasoning":
			var it createResponseReasoningItem
			if err := json.Unmarshal(raw, &it); err != nil {
				return nil, err
			}
			if assistant == nil {
				assistant = &kiroAssistantMessage{}
			}
			if env := decodeReasoningEnvelope(it.EncryptedContent); env != nil {
				switch {
				case env.ReasoningText != nil:
					assistant.ReasoningContent = &kiroReasoningContent{ReasoningText: &kiroReasoningText{
						Text: env.ReasoningText.Text, Signature: env.ReasoningText.Signature,
					}}
				case env.RedactedContent != "":
					assistant.ReasoningContent = &kiroReasoningContent{RedactedContent: env.RedactedContent}
				}
			}

		case head.Role == "assistant":
			var it createResponseMessage
			if err := json.Unmarshal(raw, &it); err != nil {
				return nil, err
			}
			if assistant == nil {
				assistant = &kiroAssistantMessage{}
			}
			assistant.Content, _ = it.Content.(string)

		case head.Role == "user":
			closeAssistant()
			var it createResponseMessage
			if err := json.Unmarshal(raw, &it); err != nil {
				return nil, err
			}
			um := &kiroUserInputMessage{ModelID: wire.Model}
			switch content := it.Content.(type) {
			case string:
				um.Content = content
			case []any:
				for _, part := range content {
					m, _ := part.(map[string]any)
					switch m["type"] {
					case "input_text":
						um.Content, _ = m["text"].(string)
					case "input_image":
						url, _ := m["image_url"].(string)
						format := strings.TrimSuffix(strings.SplitN(strings.TrimPrefix(url, "data:image/"), ";", 2)[0], "")
						um.Images = append(um.Images, kiroImage{Format: format, Source: kiroImageSource{
							Bytes: strings.TrimPrefix(url, "data:image/"+format+";base64,"),
						}})
					case "input_file":
						name, _ := m["filename"].(string)
						data, _ := m["file_data"].(string)
						ext := name[strings.LastIndex(name, ".")+1:]
						um.Documents = append(um.Documents, kiroDocument{Name: strings.TrimSuffix(name, "."+ext), Format: ext,
							Source: kiroDocumentSource{Bytes: data[strings.Index(data, "base64,")+len("base64,"):]}})
					}
				}
			}
			if len(pending) > 0 {
				um.UserInputMessageContext = &kiroUserInputMessageContext{ToolResults: pending}
				pending = nil
			}
			messages = append(messages, kiroMessage{UserInputMessage: um})
		}
	}
	closeAssistant()
	if len(pending) > 0 {
		messages = append(messages, kiroMessage{UserInputMessage: &kiroUserInputMessage{
			ModelID:                 wire.Model,
			UserInputMessageContext: &kiroUserInputMessageContext{ToolResults: pending},
		}})
	}
	if len(messages) == 0 {
		messages = []kiroMessage{{UserInputMessage: &kiroUserInputMessage{Content: " ", ModelID: wire.Model}}}
	}
	req.ConversationState.History = messages[:len(messages)-1]
	req.ConversationState.CurrentMessage = messages[len(messages)-1]
	if len(wire.Tools) > 0 {
		um := req.ConversationState.CurrentMessage.UserInputMessage
		if um.UserInputMessageContext == nil {
			um.UserInputMessageContext = &kiroUserInputMessageContext{}
		}
		for _, tool := range wire.Tools {
			um.UserInputMessageContext.Tools = append(um.UserInputMessageContext.Tools, kiroTool{
				ToolSpecification: kiroToolSpecification{Name: tool.Name, Description: tool.Description, InputSchema: kiroInputSchema{JSON: tool.Parameters}},
			})
		}
	}
	return req, nil
}

// requestTarget returns the X-Amz-Target of an upstream request. The SDK-style
// headers go out with the lowercase names the Node client uses, which
// Header.Get's canonical lookup does not see.
func requestTarget(r *http.Request) string {
	for name, values := range r.Header {
		if strings.EqualFold(name, "X-Amz-Target") && len(values) > 0 {
			return values[0]
		}
	}
	return ""
}

// requestHeader returns the first value of the named upstream request header,
// whatever casing it was sent with.
func requestHeader(r *http.Request, name string) string {
	for key, values := range r.Header {
		if strings.EqualFold(key, name) && len(values) > 0 {
			return values[0]
		}
	}
	return ""
}
