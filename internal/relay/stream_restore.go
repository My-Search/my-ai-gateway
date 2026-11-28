package relay

import (
	"encoding/json"

	"github.com/my-search/my-ai-gateway/internal/masking"
)

// 流式脱敏还原：占位符约 24 个字符，模型按 token 逐个输出时会被拆进多个
// SSE 事件，逐事件还原匹配不到。restorer 在事件进入分发/翻译前拦截：
// 单个事件内完整的占位符由 masking.RestoreBody 直接还原（原生 JSON 域）；
// 跨事件的占位符则把相关事件扣住，等占位符补齐后把还原文本并入最后一个
// 事件再统一放行。文本的读取与改写与 ExtractTextContentFromRawData 同
// 字段，因此翻译、内容累积与日志看到的都是还原后的文本。
//
// 扣住是有界的：超出文本/事件数预算，或形状发散（如模板文本 {{name}}），
// 即原样放行——代价只是几十字符的输出延迟，不会丢内容。刻意不查脱敏
// 开关：开关中途关闭，已发出的占位符也必须还原回来。

const (
	streamRestoreMaxBuf  = 128 // 扣住的占位符文本预算，超出视为发散
	streamRestoreMaxHeld = 64  // 扣住的事件数上限（无文本的事件也计入）
)

type streamRestorer struct {
	provider  string
	held      []SseEvent // 待放行的事件（data 已做过单事件还原）
	firstText string     // held[0] 提取出的文本
	trunc     int        // firstText 从此处起是待补齐的占位符
	buf       string     // 待补齐文本：firstText[trunc:] + held[1:] 的文本
}

func newStreamRestorer(provider string) *streamRestorer {
	return &streamRestorer{provider: provider}
}

// feedStreamEvent runs one event through the restorer and returns the
// events ready to dispatch, in order. A nil restorer passes everything
// through untouched.
func feedStreamEvent(r *streamRestorer, ev SseEvent) []SseEvent {
	if r == nil {
		return []SseEvent{ev}
	}
	return r.feed(ev)
}

func (r *streamRestorer) feed(ev SseEvent) []SseEvent {
	if ev.Data == "[DONE]" {
		out := r.flush()
		return append(out, ev)
	}
	// 单事件内完整的占位符在此还原：RestoreBody 把记忆的解码值按 JSON
	// 转义形态写回原生 JSON 文本，替换后载荷仍有效。
	if data := masking.RestoreBody(ev.Data); data != ev.Data {
		ev.Data = data
	}
	text := ExtractTextContentFromRawData(ev.Data, r.provider)
	if len(r.held) == 0 {
		i := masking.PendingPrefix(text)
		if i < 0 {
			return []SseEvent{ev}
		}
		r.held = []SseEvent{ev}
		r.firstText = text
		r.trunc = i
		r.buf = text[i:]
		return nil
	}
	r.held = append(r.held, ev)
	r.buf += text
	return r.tryResolve()
}

func (r *streamRestorer) tryResolve() []SseEvent {
	if out := masking.RestoreText(r.buf); out != r.buf {
		return r.emitResolved(out)
	}
	if len(r.buf) > streamRestoreMaxBuf || len(r.held) > streamRestoreMaxHeld ||
		masking.PendingPrefix(r.buf) < 0 {
		return r.emitAsIs()
	}
	return nil
}

// flush 在流结束（[DONE]/EOF）时放行剩余事件：能还原则还原，否则原样。
func (r *streamRestorer) flush() []SseEvent {
	if r == nil || len(r.held) == 0 {
		return nil
	}
	if out := masking.RestoreText(r.buf); out != r.buf {
		return r.emitResolved(out)
	}
	return r.emitAsIs()
}

// emitResolved 放行扣住的事件：还原文本全部并入最后一个事件的文本字段，
// 其余事件只保留占位符之前的内容（中间事件文本清空）。各事件拼接结果与
// 原文一致，事件边界略有挪动——增量消费方按顺序拼接即可。
func (r *streamRestorer) emitResolved(restored string) []SseEvent {
	out := make([]SseEvent, 0, len(r.held))
	head := r.firstText[:r.trunc]
	last := len(r.held) - 1
	for i, ev := range r.held {
		switch {
		case i == 0 && last == 0:
			ev = patchStreamText(ev, r.provider, head+restored)
		case i == 0:
			ev = patchStreamText(ev, r.provider, head)
		case i == last:
			ev = patchStreamText(ev, r.provider, restored)
		default:
			ev = patchStreamText(ev, r.provider, "")
		}
		out = append(out, ev)
	}
	r.held, r.firstText, r.buf = nil, "", ""
	r.trunc = 0
	return out
}

// emitAsIs 发散放行：占位符形状不再成立（模板文本等），扣住的事件原样
// 放行，一个字符都不动。
func (r *streamRestorer) emitAsIs() []SseEvent {
	out := r.held
	r.held, r.firstText, r.buf = nil, "", ""
	r.trunc = 0
	return out
}

// patchStreamText rewrites the streamed text field of one event (the same
// field ExtractTextContentFromRawData reads) and re-marshals the event.
// Events without that field, or that fail to re-marshal, go back untouched.
func patchStreamText(ev SseEvent, provider, text string) SseEvent {
	var root map[string]any
	if json.Unmarshal([]byte(ev.Data), &root) != nil {
		return ev
	}
	found := false
	switch provider {
	case ProtoResponses:
		if strVal(root["type"]) == "response.output_text.delta" {
			if _, ok := root["delta"].(string); ok {
				root["delta"] = text
				found = true
			}
		}
	case ProtoAnthropic:
		if delta, ok := root["delta"].(map[string]any); ok {
			if _, ok := delta["text"].(string); ok {
				delta["text"] = text
				found = true
			}
		}
		if block, ok := root["content_block"].(map[string]any); ok {
			if _, ok := block["text"].(string); ok {
				block["text"] = text
				found = true
			}
		}
	default: // OpenAI chat chunk
		if choices, ok := root["choices"].([]any); ok && len(choices) > 0 {
			if choice, ok := choices[0].(map[string]any); ok {
				if delta, ok := choice["delta"].(map[string]any); ok {
					if _, ok := delta["content"].(string); ok {
						delta["content"] = text
						found = true
					}
				}
			}
		}
	}
	if !found {
		return ev
	}
	out, err := json.Marshal(root)
	if err != nil {
		return ev
	}
	ev.Data = string(out)
	return ev
}
