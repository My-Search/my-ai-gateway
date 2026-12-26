// Streaming protocol translation (OpenAI SSE chunks ↔ Anthropic SSE events).
//
// This file reproduces SseHandler's translation dispatch together with
// OpenAiToAnthropicTranslator and AnthropicToOpenAiTranslator, including the
// per-trace cross-chunk state machines.
//
// A translator call returns a list of payloads: an empty list means "drop this
// event" (the Java translators returned null).
package relay

import (
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// StreamTranslateState is the cross-chunk translator state for one trace.
type StreamTranslateState interface {
	translatorName() string
}

// OpenAIToAnthropicState mirrors OpenAiToAnthropicState.
type OpenAIToAnthropicState struct {
	MessageStartSent       bool
	MessageDeltaSent       bool
	UsageReceived          bool
	FinishReasonSeen       bool
	PendingFinishReason    string
	HasPendingFinishReason bool
	CurrentBlockType       string
	ContentBlockIndex      int
	ToolCallBaseIndex      int
	ToolCallMaxIndexOffset int
	PromptTokens           int
	CompletionTokens       int
	ToolCallAccumulators   map[int]*toolCallAccumulator
}

type toolCallAccumulator struct {
	Index     int
	ID        string
	Name      string
	Arguments strings.Builder
}

func (s *OpenAIToAnthropicState) translatorName() string { return "openai->anthropic" }

// AnthropicToOpenAIState mirrors AnthropicToOpenAiState.
type AnthropicToOpenAIState struct {
	ResponseID           string
	Model                string
	MessageStartSent     bool
	MessageDeltaSent     bool
	FinishReason         string
	PendingToolCallIndex int
	PendingToolCallID    string
	PendingToolCallName  string
	PendingArguments     strings.Builder
	PromptTokens         int
	CompletionTokens     int
}

func (s *AnthropicToOpenAIState) translatorName() string { return "anthropic->openai" }

// NewTranslateState creates the state for a provider→client direction.
func NewTranslateState(provider, clientFormat string) StreamTranslateState {
	// Upstream speaks Responses. When the client does too, the relay loop
	// passes events through (provider == clientFormat) and the state is unused;
	// other clients are served by translating Responses SSE → chat chunks first.
	if provider == ProtoResponses {
		switch clientFormat {
		case ProtoOpenAI, ProtoResponses:
			return &ResponsesToOpenAIState{}
		case ProtoAnthropic:
			return &ResponsesToAnthropicState{}
		default:
			return &ResponsesToOpenAIState{}
		}
	}
	if clientFormat == ProtoResponses {
		if provider == ProtoResponses {
			provider = ProtoOpenAI
		}
		return &ResponsesState{Provider: provider}
	}
	if provider == ProtoAnthropic {
		return &AnthropicToOpenAIState{}
	}
	return &OpenAIToAnthropicState{}
}

// TranslateStreamEvent converts one upstream event.
// Returns nil when the event must be dropped.
func TranslateStreamEvent(state StreamTranslateState, provider, eventType, eventData, originalModel string) []string {
	if state == nil {
		return nil
	}
	if s, ok := state.(*ResponsesState); ok {
		return responsesEventFromProvider(s, provider, eventType, eventData, originalModel)
	}
	if provider == ProtoResponses {
		return responsesProviderEvent(state, eventType, eventData, originalModel)
	}
	if provider == ProtoAnthropic {
		if s, ok := state.(*AnthropicToOpenAIState); ok {
			return anthropicEventToOpenAI(s, eventType, eventData, originalModel)
		}
		return nil
	}
	if s, ok := state.(*OpenAIToAnthropicState); ok {
		return openAIEventToAnthropic(s, eventData, originalModel)
	}
	return nil
}

// TranslateStreamEnd flushes the terminating events for a trace.
func TranslateStreamEnd(state StreamTranslateState, provider, originalModel string) []string {
	if state == nil {
		return nil
	}
	if s, ok := state.(*ResponsesState); ok {
		return responsesStreamEnd(s, originalModel)
	}
	if provider == ProtoResponses {
		return responsesProviderStreamEnd(state, originalModel)
	}
	if provider == ProtoAnthropic {
		if s, ok := state.(*AnthropicToOpenAIState); ok {
			return anthropicStreamEnd(s, originalModel)
		}
		return nil
	}
	if s, ok := state.(*OpenAIToAnthropicState); ok {
		return openAIStreamEnd(s, originalModel)
	}
	return nil
}

// ---------------------------------------------------------------------------
// OpenAI → Anthropic
// ---------------------------------------------------------------------------

func openAIEventToAnthropic(s *OpenAIToAnthropicState, eventData, originalModel string) []string {
	if eventData == "[DONE]" {
		return nil
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(eventData), &root); err != nil {
		return nil
	}
	chunkID := strVal(root["id"])
	chunkModel := strVal(root["model"])
	if chunkModel == "" {
		chunkModel = originalModel
	}

	choices, _ := root["choices"].([]any)
	// 场景 D：usage-only chunk（choices 为空但带 usage）
	if len(choices) == 0 {
		if usage, ok := root["usage"].(map[string]any); ok {
			extractOpenAIUsage(usage, s)
			s.UsageReceived = true
			if s.FinishReasonSeen && !s.MessageDeltaSent {
				return []string{buildMessageDeltaAndStop(s, chunkID, chunkModel)}
			}
		}
		return nil
	}

	choice, _ := choices[0].(map[string]any)
	if choice == nil {
		return nil
	}
	delta, _ := choice["delta"].(map[string]any)

	// 提前提取 usage（某些上游在任意 chunk 中携带）
	if usage, ok := root["usage"].(map[string]any); ok {
		extractOpenAIUsage(usage, s)
		s.UsageReceived = true
	}

	var out []string

	// 第一个含 choices 的 chunk 时发出 message_start
	if !s.MessageStartSent {
		s.MessageStartSent = true
		id := chunkID
		if id == "" {
			id = "msg_" + randHex(32)
		}
		out = append(out, mustJSONString(map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id": id, "type": "message", "role": "assistant", "model": chunkModel,
				"usage": map[string]any{"input_tokens": s.PromptTokens, "output_tokens": 0},
			},
		}))
	}

	// finish_reason：空字符串不视为结束信号
	finishReason := ""
	hasFinish := false
	if fr, ok := choice["finish_reason"]; ok && fr != nil {
		if s, ok := fr.(string); ok && s != "" {
			finishReason = s
			hasFinish = true
		}
	}
	if hasFinish {
		s.FinishReasonSeen = true
		s.PendingFinishReason = finishReason
		s.HasPendingFinishReason = true
		if s.UsageReceived {
			return append(out, buildMessageDeltaAndStop(s, chunkID, chunkModel))
		}
		// usage 尚未就绪：延迟关闭，等 usage-only chunk
		return out
	}

	if delta == nil {
		return out
	}

	// 1. reasoning_content（thinking）
	if rc, ok := delta["reasoning_content"]; ok && rc != nil {
		if reasoning, ok := rc.(string); ok && reasoning != "" {
			out = append(out, switchToBlock(s, "thinking")...)
			out = append(out, mustJSONString(map[string]any{
				"type":  "content_block_delta",
				"index": s.ContentBlockIndex,
				"delta": map[string]any{"type": "thinking_delta", "thinking": reasoning},
			}))
		}
	}

	// 2. 文本 content
	if c, ok := delta["content"]; ok && c != nil {
		if content, ok := c.(string); ok && content != "" {
			out = append(out, switchToBlock(s, "text")...)
			out = append(out, mustJSONString(map[string]any{
				"type":  "content_block_delta",
				"index": s.ContentBlockIndex,
				"delta": map[string]any{"type": "text_delta", "text": content},
			}))
		}
	}

	// 3. tool_calls
	if tcs, ok := delta["tool_calls"].([]any); ok {
		out = append(out, switchToBlock(s, "tools")...)
		for _, tcAny := range tcs {
			tc, _ := tcAny.(map[string]any)
			if tc == nil {
				continue
			}
			idx := intVal(tc["index"])
			offset := idx
			if offset > s.ToolCallMaxIndexOffset {
				s.ToolCallMaxIndexOffset = offset
			}
			if s.ToolCallAccumulators == nil {
				s.ToolCallAccumulators = map[int]*toolCallAccumulator{}
			}
			if id, ok := tc["id"]; ok && id != nil {
				acc := s.ToolCallAccumulators[idx]
				if acc == nil {
					acc = &toolCallAccumulator{}
					s.ToolCallAccumulators[idx] = acc
				}
				acc.Index = idx
				acc.ID = strVal(id)
				if fn, ok := tc["function"].(map[string]any); ok {
					acc.Name = strVal(fn["name"])
				}
				blockIdx := s.ToolCallBaseIndex + offset
				out = append(out, mustJSONString(map[string]any{
					"type":  "content_block_start",
					"index": blockIdx,
					"content_block": map[string]any{
						"type": "tool_use", "id": acc.ID, "name": acc.Name, "input": map[string]any{},
					},
				}))
			}
			if fn, ok := tc["function"].(map[string]any); ok {
				if args, ok := fn["arguments"]; ok && args != nil {
					arguments := strVal(args)
					acc := s.ToolCallAccumulators[idx]
					if acc == nil {
						acc = &toolCallAccumulator{}
						acc.Index = idx
						s.ToolCallAccumulators[idx] = acc
					}
					acc.Arguments.WriteString(arguments)
					blockIdx := s.ToolCallBaseIndex + offset
					out = append(out, mustJSONString(map[string]any{
						"type":  "content_block_delta",
						"index": blockIdx,
						"delta": map[string]any{"type": "input_json_delta", "partial_json": arguments},
					}))
				}
			}
		}
	}
	return out
}

// switchToBlock mirrors OpenAiToAnthropicTranslator.switchToBlock.
func switchToBlock(s *OpenAIToAnthropicState, newType string) []string {
	if newType == s.CurrentBlockType {
		return nil
	}
	out := stopOpenBlocks(s)
	switch newType {
	case "text":
		s.ContentBlockIndex++
		out = append(out, mustJSONString(map[string]any{
			"type": "content_block_start", "index": s.ContentBlockIndex,
			"content_block": map[string]any{"type": "text", "text": ""},
		}))
	case "thinking":
		s.ContentBlockIndex++
		out = append(out, mustJSONString(map[string]any{
			"type": "content_block_start", "index": s.ContentBlockIndex,
			"content_block": map[string]any{"type": "thinking", "thinking": ""},
		}))
	case "tools":
		s.ToolCallBaseIndex = s.ContentBlockIndex + 1
		s.ToolCallMaxIndexOffset = 0
	}
	s.CurrentBlockType = newType
	return out
}

// stopOpenBlocks mirrors OpenAiToAnthropicTranslator.stopOpenBlocks.
func stopOpenBlocks(s *OpenAIToAnthropicState) []string {
	var out []string
	switch s.CurrentBlockType {
	case "text", "thinking":
		out = append(out, mustJSONString(map[string]any{
			"type": "content_block_stop", "index": s.ContentBlockIndex,
		}))
	case "tools":
		for offset := 0; offset <= s.ToolCallMaxIndexOffset; offset++ {
			out = append(out, mustJSONString(map[string]any{
				"type": "content_block_stop", "index": s.ToolCallBaseIndex + offset,
			}))
		}
		s.ContentBlockIndex = s.ToolCallBaseIndex + s.ToolCallMaxIndexOffset
	}
	return out
}

func buildMessageDeltaAndStop(s *OpenAIToAnthropicState, chunkID, chunkModel string) string {
	var out []string
	// 极端场景：收到 finish_reason 前从未发过 message_start，先补发
	if !s.MessageStartSent {
		s.MessageStartSent = true
		id := chunkID
		if id == "" {
			id = "msg_" + randHex(32)
		}
		out = append(out, mustJSONString(map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id": id, "type": "message", "role": "assistant", "model": chunkModel,
				"usage": map[string]any{"input_tokens": s.PromptTokens, "output_tokens": 0},
			},
		}))
	}
	out = append(out, stopOpenBlocks(s)...)
	pending := s.PendingFinishReason
	if !s.HasPendingFinishReason {
		pending = ""
	}
	out = append(out, mustJSONString(map[string]any{
		"type": "message_delta",
		"delta": map[string]any{
			"stop_reason": mapOpenAIStopReason(pending), "stop_sequence": nil,
		},
		"usage": map[string]any{"input_tokens": s.PromptTokens, "output_tokens": s.CompletionTokens},
	}))
	out = append(out, mustJSONString(map[string]any{"type": "message_stop"}))
	s.MessageDeltaSent = true
	return strings.Join(out, "\n")
}

func openAIStreamEnd(s *OpenAIToAnthropicState, originalModel string) []string {
	if !s.MessageDeltaSent {
		return []string{buildMessageDeltaAndStop(s, "", originalModel)}
	}
	return nil
}

func extractOpenAIUsage(usage map[string]any, s *OpenAIToAnthropicState) {
	s.PromptTokens = intVal(usage["prompt_tokens"])
	s.CompletionTokens = intVal(usage["completion_tokens"])
}

// ---------------------------------------------------------------------------
// Anthropic → OpenAI
// ---------------------------------------------------------------------------

func anthropicEventToOpenAI(s *AnthropicToOpenAIState, eventType, eventData, originalModel string) []string {
	var root map[string]any
	if err := json.Unmarshal([]byte(eventData), &root); err != nil {
		return nil
	}
	switch eventType {
	case "message_start":
		if msg, ok := root["message"].(map[string]any); ok {
			s.ResponseID = strVal(msg["id"])
			s.Model = strOrDefault(msg["model"], originalModel)
		}
		s.MessageStartSent = true
		return []string{createOpenAIChunk(originalModel, nil, nil)}
	case "content_block_start":
		block, _ := root["content_block"].(map[string]any)
		if block != nil && blockType(block) == "tool_use" {
			index := intVal(root["index"])
			s.PendingToolCallIndex = index
			s.PendingToolCallID = strVal(block["id"])
			s.PendingToolCallName = strVal(block["name"])
			s.PendingArguments.Reset()
			delta := map[string]any{"tool_calls": []any{map[string]any{
				"index": index, "id": s.PendingToolCallID, "type": "function",
				"function": map[string]any{"name": s.PendingToolCallName, "arguments": ""},
			}}}
			return []string{createOpenAIChunk(originalModel, nil, delta)}
		}
		return nil
	case "content_block_delta":
		delta, _ := root["delta"].(map[string]any)
		if delta == nil {
			return nil
		}
		deltaType := strOrDefault(delta["type"], "text_delta")
		switch deltaType {
		case "text_delta":
			return []string{createOpenAIChunk(originalModel, nil, map[string]any{"content": strVal(delta["text"])})}
		case "input_json_delta":
			partial := strVal(delta["partial_json"])
			s.PendingArguments.WriteString(partial)
			index := s.PendingToolCallIndex
			if v, ok := root["index"]; ok {
				index = intVal(v)
			}
			return []string{createOpenAIChunk(originalModel, nil, map[string]any{
				"tool_calls": []any{map[string]any{"index": index, "function": map[string]any{"arguments": partial}}},
			})}
		}
		return nil
	case "message_delta":
		stopReason := "stop"
		if d, ok := root["delta"].(map[string]any); ok {
			if sr, ok := d["stop_reason"]; ok && sr != nil {
				stopReason = strVal(sr)
			}
		}
		s.FinishReason = mapAnthropicStopReason(stopReason)
		s.MessageDeltaSent = true
		chunk := createOpenAIChunk(originalModel, strPtr(s.FinishReason), map[string]any{})
		if usage, ok := root["usage"].(map[string]any); ok {
			s.PromptTokens = intVal(usage["input_tokens"])
			s.CompletionTokens = intVal(usage["output_tokens"])
			var m map[string]any
			if err := json.Unmarshal([]byte(chunk), &m); err == nil {
				m["usage"] = map[string]any{
					"prompt_tokens":     s.PromptTokens,
					"completion_tokens": s.CompletionTokens,
					"total_tokens":      s.PromptTokens + s.CompletionTokens,
				}
				return []string{mustJSONString(m)}
			}
		}
		return []string{chunk}
	}
	return nil
}

func anthropicStreamEnd(s *AnthropicToOpenAIState, originalModel string) []string {
	if s.MessageDeltaSent {
		return nil
	}
	finishReason := s.FinishReason
	if finishReason == "" {
		finishReason = "stop"
	}
	chunk := createOpenAIChunk(originalModel, &finishReason, map[string]any{})
	if s.PromptTokens > 0 || s.CompletionTokens > 0 {
		var m map[string]any
		if err := json.Unmarshal([]byte(chunk), &m); err == nil {
			m["usage"] = map[string]any{
				"prompt_tokens":     s.PromptTokens,
				"completion_tokens": s.CompletionTokens,
				"total_tokens":      s.PromptTokens + s.CompletionTokens,
			}
			return []string{mustJSONString(m)}
		}
	}
	return []string{chunk}
}

// createOpenAIChunk mirrors AnthropicToOpenAiTranslator.createChunk.
func createOpenAIChunk(model string, finishReason *string, delta map[string]any) string {
	choice := map[string]any{"index": 0, "finish_reason": finishReason}
	if delta == nil {
		delta = map[string]any{}
	}
	choice["delta"] = delta
	return mustJSONString(map[string]any{
		"id":      "chatcmpl-" + randHex(24),
		"object":  "chat.completion.chunk",
		"created": nowUnix(),
		"model":   model,
		"choices": []any{choice},
	})
}

func strPtr(s string) *string { return &s }

func nowUnix() int64 { return time.Now().Unix() }

func mustJSONString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// ---------------------------------------------------------------------------
// Content extraction / usage (SseHandler.extractTextContentFromRawData etc.)
// ---------------------------------------------------------------------------

// isInertHeartbeat reports whether a raw SSE data payload is a pure liveness
// heartbeat: something the upstream sends to keep the connection alive without
// carrying any part of the answer. Only these are allowed to leave the stream's
// no-progress deadline untouched.
//
// The test is deliberately one-sided — it recognizes the known-inert shapes and
// treats EVERYTHING else as progress. Reasoning-only deltas
// (delta.reasoning_content), tool-call deltas and any future event type must
// keep a long-running stream alive; misclassifying real output as a heartbeat
// would kill valid responses, which is far worse than missing a heartbeat.
func isInertHeartbeat(data string) bool {
	s := strings.TrimSpace(data)
	if s == "" {
		return true
	}
	// SSE comment lines (": keep-alive") carry no data field at all.
	if strings.HasPrefix(s, ":") {
		return true
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(s), &root); err != nil {
		// Unparseable payload: assume it matters rather than risk a false kill.
		return false
	}
	if choices, ok := root["choices"].([]any); ok && len(choices) > 0 {
		if choice, ok := choices[0].(map[string]any); ok {
			if delta, ok := choice["delta"].(map[string]any); ok {
				// A non-empty delta of any kind is progress. An empty object
				// (some providers open with it) or a nil content is not.
				for k, v := range delta {
					if k == "role" {
						continue
					}
					if v == nil {
						continue
					}
					if str, isStr := v.(string); isStr && str == "" {
						continue
					}
					return false
				}
				return true
			}
			// No delta but a choice body: role/finish/usage chunk, not output.
			return true
		}
		return true
	}
	// Anything unrecognized (Anthropic block events, Responses events, ...)
	// counts as progress.
	return false
}

// sseHasPayload reports whether a raw SSE data payload carries actual body
// content: text, reasoning, tool calls, or a provider-specific content event.
// It is deliberately one-sided: known inert shapes (comments, empty deltas,
// role-only deltas, usage/finish frames, [DONE]) return false, while anything
// unrecognized is treated as content so a new provider event type cannot make
// a valid stream look empty. This is stricter than isInertHeartbeat (which only
// protects the no-progress deadline) because a 2xx stream with no body content
// must fail the candidate rather than be reported as a successful answer.
func sseHasPayload(data, provider string) bool {
	s := strings.TrimSpace(data)
	if s == "" || s == "[DONE]" || strings.HasPrefix(s, ":") {
		return false
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(s), &root); err != nil {
		// Unparseable non-empty data: assume it carries content.
		return true
	}
	switch provider {
	case ProtoAnthropic:
		switch strVal(root["type"]) {
		case "ping", "message_start", "message_delta", "message_stop", "content_block_stop":
			return false
		case "content_block_delta":
			delta, _ := root["delta"].(map[string]any)
			return nonEmptyValue(delta["text"]) || nonEmptyValue(delta["thinking"]) ||
				nonEmptyValue(delta["partial_json"]) || nonEmptyValue(delta["signature"])
		case "content_block_start":
			block, _ := root["content_block"].(map[string]any)
			if block == nil {
				return false
			}
			if strVal(block["type"]) == "tool_use" || strVal(block["type"]) == "server_tool_use" {
				return true
			}
			return nonEmptyValue(block["text"]) || nonEmptyValue(block["thinking"])
		}
		return true
	case ProtoResponses:
		switch strVal(root["type"]) {
		case "response.created", "response.in_progress", "response.completed", "response.failed",
			"response.output_text.done", "response.function_call_arguments.done",
			"response.reasoning_summary_text.done", "response.content_part.done",
			"response.output_item.done":
			return false
		case "response.output_text.delta", "response.function_call_arguments.delta",
			"response.reasoning_summary_text.delta":
			return nonEmptyValue(root["delta"])
		case "response.output_item.added":
			item, _ := root["item"].(map[string]any)
			if item == nil {
				return false
			}
			t := strVal(item["type"])
			return t == "function_call" || t == "message" || t == "reasoning"
		}
		return true
	default:
		// OpenAI-compatible chat streams.
		choices, ok := root["choices"].([]any)
		if !ok {
			// Usage-only / metadata frames carry no answer content.
			if _, hasUsage := root["usage"]; hasUsage {
				return false
			}
			return true
		}
		for _, c := range choices {
			choice, _ := c.(map[string]any)
			if choice == nil {
				continue
			}
			if nonEmptyValue(choice["text"]) || nonEmptyValue(choice["message"]) {
				return true
			}
			delta, _ := choice["delta"].(map[string]any)
			if delta == nil {
				continue
			}
			for k, v := range delta {
				if k == "role" {
					continue
				}
				if nonEmptyValue(v) {
					return true
				}
			}
		}
		return false
	}
}

// nonEmptyValue reports whether a JSON value from a stream delta represents
// actual content (non-empty string, non-empty array/object, or number/bool).
func nonEmptyValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(x) != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	default:
		return true
	}
}

// ExtractTextContentFromRawData mirrors SseHandler.extractTextContentFromRawData.
func ExtractTextContentFromRawData(rawData, provider string) string {
	var root map[string]any
	if err := json.Unmarshal([]byte(rawData), &root); err != nil {
		return ""
	}
	if provider == ProtoResponses {
		// Responses streams text via response.output_text.delta events.
		if strVal(root["type"]) == "response.output_text.delta" {
			return strVal(root["delta"])
		}
		return ""
	}
	if provider == ProtoAnthropic {
		if delta, ok := root["delta"].(map[string]any); ok {
			if t, ok := delta["text"]; ok {
				return strVal(t)
			}
		}
		if block, ok := root["content_block"].(map[string]any); ok {
			if t, ok := block["text"]; ok {
				return strVal(t)
			}
		}
		return ""
	}
	if choices, ok := root["choices"].([]any); ok && len(choices) > 0 {
		if choice, ok := choices[0].(map[string]any); ok {
			if delta, ok := choice["delta"].(map[string]any); ok {
				if c, ok := delta["content"]; ok && c != nil {
					return strVal(c)
				}
			}
		}
	}
	return ""
}

// ExtractUsageFromSseData mirrors SseHandler.extractUsageFromSseData.
func ExtractUsageFromSseData(data string) (pt, ct, tt int, ok bool) {
	if data == "" || data == "[DONE]" {
		return 0, 0, 0, false
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(data), &root); err != nil {
		return 0, 0, 0, false
	}
	usage, isObj := root["usage"].(map[string]any)
	if !isObj {
		// Responses nests usage under the terminal response object.
		if resp, ok := root["response"].(map[string]any); ok {
			usage, isObj = resp["usage"].(map[string]any)
		}
	}
	if !isObj {
		return 0, 0, 0, false
	}
	pt = intVal(usage["prompt_tokens"])
	if _, has := usage["prompt_tokens"]; !has {
		pt = intVal(usage["input_tokens"])
	}
	ct = intVal(usage["completion_tokens"])
	if _, has := usage["completion_tokens"]; !has {
		ct = intVal(usage["output_tokens"])
	}
	if v, has := usage["total_tokens"]; has {
		tt = intVal(v)
	} else {
		tt = pt + ct
	}
	return pt, ct, tt, true
}

// AddSseEventSplit mirrors SseHandler.addSseEventSplit: payloads containing
// newlines are split into separate events.
func AddSseEventSplit(events []SseEvent, event, data string) []SseEvent {
	if strings.Contains(data, "\n") {
		for _, part := range strings.Split(data, "\n") {
			if part != "" {
				events = append(events, SseEvent{Event: event, Data: part})
			}
		}
		return events
	}
	return append(events, SseEvent{Event: event, Data: data})
}

// StreamTranslateStates is the per-trace translator state registry
// (SseHandler.streamTranslateStates).
type StreamTranslateStates struct {
	mu     sync.Mutex
	states map[string]StreamTranslateState
}

func NewStreamTranslateStates() *StreamTranslateStates {
	return &StreamTranslateStates{states: map[string]StreamTranslateState{}}
}

func (r *StreamTranslateStates) GetOrCreate(traceID, provider, clientFormat string) StreamTranslateState {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.states[traceID]; ok {
		return s
	}
	s := NewTranslateState(provider, clientFormat)
	r.states[traceID] = s
	return s
}

func (r *StreamTranslateStates) Remove(traceID string) StreamTranslateState {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.states[traceID]
	delete(r.states, traceID)
	return s
}

func (r *StreamTranslateStates) Clear(traceID string) {
	r.mu.Lock()
	delete(r.states, traceID)
	r.mu.Unlock()
}

// ParseSseEventBlock mirrors SseHandler.parseSseEventBlock: one raw block may
// yield several events, and multi-line data: lines are joined with "\n".
func ParseSseEventBlock(block string) []SseEvent {
	var events []SseEvent
	var currentEvent string
	var dataBuilder strings.Builder
	flush := func() {
		if dataBuilder.Len() > 0 {
			events = append(events, SseEvent{Event: currentEvent, Data: dataBuilder.String()})
			dataBuilder.Reset()
		}
	}
	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, "event:"):
			flush()
			currentEvent = strings.TrimSpace(line[len("event:"):])
		case strings.HasPrefix(line, "data:"):
			if dataBuilder.Len() > 0 {
				dataBuilder.WriteString("\n")
			}
			dataBuilder.WriteString(strings.TrimSpace(line[len("data:"):]))
		}
	}
	flush()
	return events
}

var _ = slog.Info
