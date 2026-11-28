package masking

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func reset(t *testing.T) {
	t.Helper()
	Reset()
	t.Cleanup(Reset)
}

// Mask writes a placeholder of the value's shape back, and Restore puts the
// value in as it was.
func TestMaskRestoreRoundTrip(t *testing.T) {
	reset(t)
	// Slack token 形态的样例在运行时拼出：完整字面量会被 GitHub push
	// protection 当作真实密钥拦下。
	slackToken := "xox" + "b-123456789012-abcdefghijklmnop"
	for _, v := range []string{
		"sk-proj-aBcDeFgHiJkLmNoPqRsTuVwXyZ012345",
		"ghp_0123456789abcdefghijklmnopqrst",
		"AKIAIOSFODNN7EXAMPLE",
		slackToken,
		"AIzaSyA1234567890abcdefghijklmnopqrstuv",
		"user@example.com",
		"13800138000",
		"110101199003077770",
	} {
		m := Mask("请使用 " + v + " 完成")
		if m == "请使用 "+v+" 完成" {
			t.Fatalf("%q was not masked", v)
		}
		if strings.Contains(m, v) {
			t.Fatalf("%q survived masking: %q", v, m)
		}
		if got := Restore(m); got != "请使用 "+v+" 完成" {
			t.Fatalf("restore of %q gave %q", m, got)
		}
	}
}

func TestKindOfPlaceholder(t *testing.T) {
	reset(t)
	cases := map[string]string{
		"sk-proj-aBcDeFgHiJkLmNoPqRsTuVwXyZ012345":                                           "API_KEY",
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJVadQssw5c": "JWT",
		"user@example.com":   "EMAIL",
		"13800138000":        "PHONE",
		"110101199003077770": "ID_CARD",
	}
	for v, kind := range cases {
		m := Mask(v)
		if !strings.HasPrefix(m, "{{"+kind+"_") {
			t.Fatalf("value %q masked as %q, want kind %s", v, m, kind)
		}
	}
}

// The same value goes to the same placeholder every time, and one
// placeholder is never two values (magpie's placeholder contract).
func TestPlaceholderIsStablePerValue(t *testing.T) {
	reset(t)
	v := "sk-proj-aBcDeFgHiJkLmNoPqRsTuVwXyZ012345"
	m1 := Mask("first " + v)
	m2 := Mask("second " + v)
	if !strings.Contains(m2, placeholderOf(m1)) {
		t.Fatalf("same value masked to different placeholders: %q vs %q", m1, m2)
	}
	other := Mask("sk-proj-XXXXXXXXXXXXXXXXXXXXXXXXYYYYYYY")
	if strings.Contains(other, placeholderOf(m1)) {
		t.Fatalf("two values share one placeholder")
	}
}

func placeholderOf(masked string) string {
	i := strings.Index(masked, "{{")
	j := strings.Index(masked[i:], "}}")
	return masked[i : i+j+2]
}

// A private key block is masked whole, JSON-escaped form included, and what
// Restore puts back keeps the JSON payload valid.
func TestPrivateKeyJSONRoundTrip(t *testing.T) {
	reset(t)
	pem := "-----BEGIN PRIVATE KEY-----\nMIIabcDEFghiJKLmnoPQRstu\n-----END PRIVATE KEY-----"
	body, _ := json.Marshal(map[string]string{"text": pem})
	masked := MaskBody(string(body))
	if strings.Contains(masked, "MIIabcDEFghiJKLmnoPQRstu") {
		t.Fatalf("private key survived masking: %s", masked)
	}
	var probe map[string]string
	if err := json.Unmarshal([]byte(masked), &probe); err != nil {
		t.Fatalf("masked body is not valid JSON: %v\n%s", err, masked)
	}
	restored := RestoreBody(masked)
	var back map[string]string
	if err := json.Unmarshal([]byte(restored), &back); err != nil {
		t.Fatalf("restored body is not valid JSON: %v\n%s", err, restored)
	}
	if back["text"] != pem {
		t.Fatalf("restore lost the key:\n%s", restored)
	}
}

func TestPasswordAssignment(t *testing.T) {
	reset(t)
	m := Mask(`connect with password=hunter2222 or "secret": "s3cr3tvalue"`)
	for _, v := range []string{"hunter2222", "s3cr3tvalue"} {
		if strings.Contains(m, v) {
			t.Fatalf("%q survived masking: %s", v, m)
		}
	}
	if got := Restore(m); !strings.Contains(got, "password=hunter2222") || !strings.Contains(got, `"secret": "s3cr3tvalue"`) {
		t.Fatalf("restore lost a password: %s", got)
	}
}

// An ID card's middle digits look like a phone; the card wins, and the
// whole card comes back.
func TestIdCardKeepsItsPhoneDigits(t *testing.T) {
	reset(t)
	id := "110101199003077770"
	m := Mask("身份证 " + id)
	if !strings.Contains(m, "ID_CARD") || strings.Contains(m, "PHONE") {
		t.Fatalf("ID card masked as a phone or split: %s", m)
	}
	if got := Restore(m); got != "身份证 "+id {
		t.Fatalf("restore: %s", got)
	}
}

// A millisecond timestamp is a longer digit run, not a phone number.
func TestTimestampDigitsAreNotAPhone(t *testing.T) {
	reset(t)
	m := Mask("at 1730000000000 exactly")
	if strings.Contains(m, "PHONE") {
		t.Fatalf("timestamp masked as phone: %s", m)
	}
}

// A model may write a placeholder back with other braces' spacing and case;
// Restore takes it anyway (magpie's tolerance).
func TestRestoreToleratesCaseAndSpaces(t *testing.T) {
	reset(t)
	v := "sk-proj-aBcDeFgHiJkLmNoPqRsTuVwXyZ012345"
	m := Mask(v)
	p := placeholderOf(m)
	loose := "{{ " + strings.ToLower(p[2:len(p)-2]) + " }}"
	if got := Restore(loose); got != v {
		t.Fatalf("restore of %q gave %q, want the value", loose, got)
	}
}

// Text with no sensitive values goes through unchanged, and Restore of text
// without placeholders is the text.
func TestPlainTextUnchanged(t *testing.T) {
	reset(t)
	plain := "帮我写一个 Go 的 HTTP 服务器，监听 8080 端口。"
	if got := Mask(plain); got != plain {
		t.Fatalf("plain text changed: %s", got)
	}
	if got := Restore(plain); got != plain {
		t.Fatalf("plain text changed on restore: %s", got)
	}
}

// A placeholder Restore has no value for (a restart dropped the store) is
// left as it is.
func TestRestoreLeavesUnknownPlaceholder(t *testing.T) {
	reset(t)
	m := Mask("sk-proj-aBcDeFgHiJkLmNoPqRsTuVwXyZ012345")
	Reset()
	if got := Restore(m); got != m {
		t.Fatalf("unknown placeholder was touched: %s", got)
	}
}

// Bearer tokens in tool-call style JSON are masked and put back. MaskBody
// re-marshals a masked body, so key order is normalized (Go sorts map
// keys): the restored body is compared by value, not byte for byte.
func TestBearerInJSON(t *testing.T) {
	reset(t)
	body := `{"messages":[{"role":"user","content":"Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJVadQssw5c"}]}`
	masked := MaskBody(body)
	if strings.Contains(masked, "eyJhbGciOiJIUzI1NiJ9") {
		t.Fatalf("JWT survived masking: %s", masked)
	}
	var probe map[string]any
	if err := json.Unmarshal([]byte(masked), &probe); err != nil {
		t.Fatalf("masked body is not valid JSON: %v", err)
	}
	restored := RestoreBody(masked)
	var got, want any
	if err := json.Unmarshal([]byte(restored), &got); err != nil {
		t.Fatalf("restored body is not valid JSON: %v\n%s", err, restored)
	}
	if err := json.Unmarshal([]byte(body), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("restore changed the body:\n%s", restored)
	}
}

// RestoreText works on already-decoded text: the remembered (JSON-escaped)
// value is unescaped before it goes back, so a private key spanning \n
// escapes comes back with real newlines.
func TestRestoreTextUnescapesJSONEscapes(t *testing.T) {
	reset(t)
	pem := "-----BEGIN PRIVATE KEY-----\nMIIabcDEFghiJKLmnoPQRstu\n-----END PRIVATE KEY-----"
	body, _ := json.Marshal(map[string]string{"text": pem})
	masked := MaskBody(string(body))
	var probe map[string]string
	if err := json.Unmarshal([]byte(masked), &probe); err != nil {
		t.Fatalf("masked body is not valid JSON: %v", err)
	}
	if got := RestoreText(probe["text"]); got != pem {
		t.Fatalf("RestoreText gave %q, want the decoded value", got)
	}
}

// PendingPrefix marks where a text ends in something that could still grow
// into a placeholder, and leaves complete-shaped or diverged tails alone.
func TestPendingPrefix(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"", -1},
		{"hello {", -1},
		{"text {{", 5},
		{"text {{API_KEY_k3v9", 5},
		{"text {{api_key_k3v9", 5},               // 大小写无关
		{"text {{  PRIVATE_KEY_  k3v9  ", 5},     // 容忍空格
		{"text {{API_KEY_k3v9x2mq}}", -1},        // 已是完整形状（哪怕是未知值）不会再长成别的
		{"text {{API_KEY_k3v9x2mq}} tail", -1},   // 完整形状之后还有内容
		{"text {{API_KEY_k3v9x2mq}} t{{API", 27}, // 跳过完整形状，取后面可生长的
		{"text {{ name }} done", -1},             // 模板文本发散
	}
	for _, tc := range cases {
		if got := PendingPrefix(tc.in); got != tc.want {
			t.Errorf("PendingPrefix(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// Active reports whether any value is remembered.
func TestActive(t *testing.T) {
	reset(t)
	if Active() {
		t.Fatal("store should be empty after reset")
	}
	Mask("sk-proj-aBcDeFgHiJkLmNoPqRsTuVwXyZ012345")
	if !Active() {
		t.Fatal("store should be active after masking")
	}
}

// 2026-11 事故回归：Go 的 json.Marshal 把 content 里的 <mail@host> 渲染成
// \u003cmail@host\u003e，旧实现的文本级正则会从 u003c 开始吃掉转义序列，
// 留下孤悬反斜杠，上游收到非法 JSON（"请求体不是合法 JSON"）。现在的
// MaskBody 只对解码后的字符串值脱敏，掩码后必须仍是合法 JSON，还原后
// 原文完整回来。
func TestMaskBodyKeepsEscapeSequencesValid(t *testing.T) {
	reset(t)
	content := "联系 zhuangjie <2119299531@qq.com> 确认，<test@example.com> 也行"
	body, _ := json.Marshal(map[string]any{
		"messages": []map[string]any{
			{"role": "tool", "tool_call_id": "call_1", "content": content},
		},
	})
	masked := MaskBody(string(body))
	var probe struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(masked), &probe); err != nil {
		t.Fatalf("masked body is not valid JSON: %v\n%s", err, masked)
	}
	if strings.Contains(masked, "2119299531@qq.com") || strings.Contains(masked, "test@example.com") {
		t.Fatalf("email survived masking: %s", masked)
	}
	if !strings.Contains(masked, "{{EMAIL_") {
		t.Fatalf("no email placeholder in masked body: %s", masked)
	}
	if strings.Contains(masked, `\{{`) {
		t.Fatalf("bare backslash before placeholder — escape eaten: %s", masked)
	}
	restored := RestoreBody(masked)
	var back struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(restored), &back); err != nil {
		t.Fatalf("restored body is not valid JSON: %v\n%s", err, restored)
	}
	if back.Messages[0].Content != content {
		t.Fatalf("restore lost the original content:\n%s", restored)
	}
}

// A body with nothing to mask goes back byte for byte — no re-marshal, so
// key order, spacing and escapes are untouched.
func TestMaskBodyLeavesCleanBodyByteIdentical(t *testing.T) {
	reset(t)
	body, _ := json.Marshal(map[string]any{
		"role": "user",
		"text": "模板 {{name}} 和 <qq.com>，13 位时间戳 1730000000000，普通中文。",
	})
	if got := MaskBody(string(body)); got != string(body) {
		t.Fatalf("clean body was rewritten:\n got %s\nwant %s", got, body)
	}
}

// Numbers must survive a masked body's re-marshal digit for digit:
// UseNumber carries them as json.Number, not float64.
func TestMaskBodyPreservesLargeNumbers(t *testing.T) {
	reset(t)
	body := `{"snowflake_id":9007199254740993,"ratio":0.1,"content":"mail user@example.com"}`
	masked := MaskBody(body)
	if !strings.Contains(masked, "9007199254740993") {
		t.Fatalf("large integer was rewritten by the re-marshal: %s", masked)
	}
	if !strings.Contains(masked, "0.1") {
		t.Fatalf("float was rewritten by the re-marshal: %s", masked)
	}
	var probe map[string]any
	if err := json.Unmarshal([]byte(masked), &probe); err != nil {
		t.Fatalf("masked body is not valid JSON: %v", err)
	}
	if strings.Contains(masked, "user@example.com") {
		t.Fatalf("email survived masking: %s", masked)
	}
}

// A decoded string value that itself carries JSON text (a tool result
// echoing `"password":"..."`) gets masked too — the old text-level pass
// missed these behind the \" escapes.
func TestMaskBodyMasksJSONInStrings(t *testing.T) {
	reset(t)
	inner := `{"password":"s3cr3tvalue","mail":"ops@example.com"}`
	body, _ := json.Marshal(map[string]any{
		"messages": []map[string]any{{"role": "tool", "content": inner}},
	})
	masked := MaskBody(string(body))
	if strings.Contains(masked, "s3cr3tvalue") || strings.Contains(masked, "ops@example.com") {
		t.Fatalf("secret inside a JSON-bearing string survived: %s", masked)
	}
	var probe map[string]any
	if err := json.Unmarshal([]byte(masked), &probe); err != nil {
		t.Fatalf("masked body is not valid JSON: %v", err)
	}
	restored := RestoreBody(masked)
	var back map[string]any
	if err := json.Unmarshal([]byte(restored), &back); err != nil {
		t.Fatalf("restored body is not valid JSON: %v\n%s", err, restored)
	}
	msgs := back["messages"].([]any)
	if msgs[0].(map[string]any)["content"].(string) != inner {
		t.Fatalf("restore lost the inner JSON:\n%s", restored)
	}
}

// A body that is not one JSON value falls back to text masking, which for
// plain text is the value itself masked.
func TestMaskBodyFallsBackToTextMasking(t *testing.T) {
	reset(t)
	v := "sk-proj-aBcDeFgHiJkLmNoPqRsTuVwXyZ012345"
	masked := MaskBody("授权头是 Bearer " + v + " 之类")
	if strings.Contains(masked, v) {
		t.Fatalf("non-JSON body was not masked: %s", masked)
	}
	if got := RestoreBody(masked); got != "授权头是 Bearer "+v+" 之类" {
		t.Fatalf("restore lost the token: %s", got)
	}
}
