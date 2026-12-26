package relay

import "testing"

// TestSSEHasPayloadClassification pins which upstream SSE frames count as
// body content. A 2xx stream that carries only inert frames must fail the
// candidate, so the known-inert shapes (comments, empty deltas, role-only
// deltas, finish/usage frames, [DONE]) must return false while anything that
// carries or might carry content returns true.
func TestSSEHasPayloadClassification(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		data     string
		want     bool
	}{
		// OpenAI-compatible chat streams.
		{"empty", ProtoOpenAI, "", false},
		{"done", ProtoOpenAI, "[DONE]", false},
		{"comment", ProtoOpenAI, ": keep-alive", false},
		{"whitespace", ProtoOpenAI, "   ", false},
		{"openai text delta", ProtoOpenAI,
			`{"choices":[{"index":0,"delta":{"content":"hi"}}]}`, true},
		{"openai role only", ProtoOpenAI,
			`{"choices":[{"index":0,"delta":{"role":"assistant"}}]}`, false},
		{"openai empty delta", ProtoOpenAI,
			`{"choices":[{"index":0,"delta":{}}]}`, false},
		{"openai empty content delta", ProtoOpenAI,
			`{"choices":[{"index":0,"delta":{"content":""}}]}`, false},
		{"openai finish only", ProtoOpenAI,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, false},
		{"openai reasoning delta", ProtoOpenAI,
			`{"choices":[{"index":0,"delta":{"reasoning_content":"think"}}]}`, true},
		{"openai tool call delta", ProtoOpenAI,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"f","arguments":""}}]}}]}`, true},
		{"openai usage only", ProtoOpenAI,
			`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`, false},
		{"openai legacy text", ProtoOpenAI,
			`{"choices":[{"index":0,"text":"hi"}]}`, true},
		{"openai message body", ProtoOpenAI,
			`{"choices":[{"index":0,"message":{"role":"assistant","content":"hi"}}]}`, true},
		{"openai unparseable", ProtoOpenAI, `not json at all`, true},

		// Anthropic streams.
		{"anthropic ping", ProtoAnthropic, `{"type":"ping"}`, false},
		{"anthropic message_start", ProtoAnthropic,
			`{"type":"message_start","message":{"id":"msg_1","role":"assistant"}}`, false},
		{"anthropic message_delta", ProtoAnthropic,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, false},
		{"anthropic message_stop", ProtoAnthropic, `{"type":"message_stop"}`, false},
		{"anthropic content_block_stop", ProtoAnthropic,
			`{"type":"content_block_stop","index":0}`, false},
		{"anthropic text delta", ProtoAnthropic,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`, true},
		{"anthropic empty text delta", ProtoAnthropic,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":""}}`, false},
		{"anthropic thinking delta", ProtoAnthropic,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}`, true},
		{"anthropic input_json delta", ProtoAnthropic,
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"a\":1}"}}`, true},
		{"anthropic tool_use block start", ProtoAnthropic,
			`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"tu_1","name":"f","input":{}}}`, true},
		{"anthropic empty text block start", ProtoAnthropic,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`, false},
		{"anthropic unknown event", ProtoAnthropic,
			`{"type":"something_new","payload":1}`, true},

		// Responses streams.
		{"responses created", ProtoResponses,
			`{"type":"response.created","response":{"id":"resp_1"}}`, false},
		{"responses in_progress", ProtoResponses,
			`{"type":"response.in_progress"}`, false},
		{"responses completed", ProtoResponses,
			`{"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":2}}}`, false},
		{"responses output_item.done", ProtoResponses,
			`{"type":"response.output_item.done","item":{"type":"message"}}`, false},
		{"responses text delta", ProtoResponses,
			`{"type":"response.output_text.delta","delta":"hi"}`, true},
		{"responses empty text delta", ProtoResponses,
			`{"type":"response.output_text.delta","delta":""}`, false},
		{"responses reasoning delta", ProtoResponses,
			`{"type":"response.reasoning_summary_text.delta","delta":"why"}`, true},
		{"responses function args delta", ProtoResponses,
			`{"type":"response.function_call_arguments.delta","delta":"{\"a\":"}`, true},
		{"responses function_call item added", ProtoResponses,
			`{"type":"response.output_item.added","item":{"type":"function_call","call_id":"c1","name":"f"}}`, true},
		{"responses unknown event", ProtoResponses,
			`{"type":"response.brand_new","x":1}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sseHasPayload(tc.data, tc.provider); got != tc.want {
				t.Errorf("sseHasPayload(%q, %s) = %v, want %v", tc.data, tc.provider, got, tc.want)
			}
		})
	}
}

// TestEmptyContentErrorIsNotTimeout pins the classification that keeps an
// empty 200 out of the timeout bucket: it is an upstream fault, but it must
// not be reported to the caller as "请求超时".
func TestEmptyContentErrorIsNotTimeout(t *testing.T) {
	err := &EmptyContentError{}
	if isTimeoutError(err) {
		t.Error("an empty 200 must not classify as a timeout")
	}
	if isCanceledError(err) {
		t.Error("an empty 200 must not classify as a cancellation")
	}
	if !isEmptyContentError(err) {
		t.Error("isEmptyContentError must recognize its own error type")
	}
	if got := buildFailMessage(err); got != EmptyUpstreamContentMessage {
		t.Errorf("buildFailMessage = %q, want %q", got, EmptyUpstreamContentMessage)
	}
}
