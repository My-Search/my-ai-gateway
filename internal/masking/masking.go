// Package masking implements the gateway's data masking (脱敏), modeled on
// magpie's Settings → Privacy masking: secrets and personal data in what a
// request sends upstream are swapped for stable placeholders like
// {{API_KEY_k3v9x2mq}}, and the vendor's answer has them swapped back
// (streams included), so the client and the logs see the real thing while
// the upstream never does.
//
// A placeholder is the same for the same value every time (a keyed HMAC of
// it), so a conversation's history reads the same turn after turn — what an
// upstream cached of it stays good — and one placeholder is never two
// values. The values are held in memory only, by placeholder; a restart
// loses nothing, since the next request brings them again.
//
// The feature is toggled by the system configuration key masking_enabled
// (default off); the relay reads the switch per request via the callback
// wired in main.go and calls MaskBody / RestoreBody only while it is on.
//
// Masking runs on decoded string values, never on the JSON text itself: a
// request body is parsed and every string value masked, so the rules can
// neither corrupt JSON syntax nor miss a value hiding behind \uXXXX escapes.
// Values are remembered decoded; responses take them back JSON-escaped
// (RestoreBody, raw JSON text) or as-is (RestoreText, decoded text).
package masking

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"io"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// placeholderMaxValues bounds the in-memory value store. Past it, the half
// used longest ago is let go: only after a very long idle gap could a value
// be gone by the time its placeholder comes back.
const placeholderMaxValues = 65536

// minSecretLen is the shortest secret-like value a rule masks, so short
// words that merely sit next to a keyword are not masked.
const minSecretLen = 8

// rule is one sensitive-value finder: re finds candidates, group names the
// capture holding the value (0 = the whole match), and minLen bounds how
// short a value it masks.
type rule struct {
	kind   string
	re     *regexp.Regexp
	group  int
	minLen int
	// noDigits is for number-shaped values (PHONE, ID_CARD): the match must
	// not sit inside a longer digit run, so timestamps in milliseconds, id
	// sequences and the like keep their digits.
	noDigits bool
}

// Rules follow magpie's default coverage: the secrets a coding agent's
// traffic carries (API keys by their well-known prefixes, JWTs, Bearer
// tokens, private-key blocks, password assignments) plus the personal data
// classes (emails, CN phone numbers, CN ID cards). Order matters: a more
// specific rule at the same span wins (sort.SliceStable keeps this order on
// ties), so a JWT is masked as JWT, not as the PASSWORD assignment it may
// sit in.
var rules = []rule{
	// OpenAI-style keys (sk-..., sk-proj-..., sk-ant-...).
	{kind: "API_KEY", re: regexp.MustCompile(`sk-[A-Za-z0-9_-]{20,}`), group: 0, minLen: minSecretLen},
	// GitHub tokens: classic ghp_/gho_/ghu_/ghs_/ghr_ and fine-grained pat.
	{kind: "API_KEY", re: regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`), group: 0, minLen: minSecretLen},
	{kind: "API_KEY", re: regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`), group: 0, minLen: minSecretLen},
	// AWS access key id.
	{kind: "API_KEY", re: regexp.MustCompile(`AKIA[0-9A-Z]{16}`), group: 0, minLen: minSecretLen},
	// Slack tokens.
	{kind: "API_KEY", re: regexp.MustCompile(`xox[bpars]-[A-Za-z0-9-]{10,}`), group: 0, minLen: minSecretLen},
	// Google API key.
	{kind: "API_KEY", re: regexp.MustCompile(`AIza[0-9A-Za-z_-]{30,}`), group: 0, minLen: minSecretLen},
	// JWT: header.payload.signature.
	{kind: "JWT", re: regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`), group: 0, minLen: minSecretLen},
	// Bearer credentials.
	{kind: "TOKEN", re: regexp.MustCompile(`(?i)bearer[ \t]+[A-Za-z0-9._~+/=-]{16,}`), group: 0, minLen: minSecretLen},
	// Private key blocks, PEM as written or JSON-escaped (\n inside).
	{kind: "PRIVATE_KEY", re: regexp.MustCompile(`(?i)-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`), group: 0, minLen: minSecretLen},
	// Passwords / secrets in JSON fields ("password": "x") — the quoted form
	// first, so the JSON punctuation is not part of the value.
	{kind: "PASSWORD", re: regexp.MustCompile(`(?i)(?:password|passwd|pwd|secret|access[_-]?token)"?\s*[:=]\s*"([A-Za-z0-9._~+/=-]{8,})"`), group: 1, minLen: minSecretLen},
	{kind: "PASSWORD", re: regexp.MustCompile(`(?i)(?:password|passwd|pwd|secret|access[_-]?token)\s*[=:]\s*([A-Za-z0-9._~+/=-]{8,})`), group: 1, minLen: minSecretLen},
	// Personal data: emails, CN mobile numbers, CN ID cards.
	{kind: "EMAIL", re: regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`), group: 0, minLen: 6},
	{kind: "PHONE", re: regexp.MustCompile(`1[3-9][0-9]{9}`), group: 0, minLen: 11, noDigits: true},
	{kind: "ID_CARD", re: regexp.MustCompile(`[1-9][0-9]{5}(?:19|20)[0-9]{2}(?:0[1-9]|1[0-2])(?:[0-2][0-9]|3[01])[0-9]{3}[0-9Xx]`), group: 0, minLen: 18, noDigits: true},
}

// placeholderBody finds what a model may have written back as a
// placeholder, whatever its case and whatever spaces it put inside the
// braces: {{ API_KEY_k3v9x2mq }}, {{api_key_K3V9X2MQ}}.
var placeholderBody = regexp.MustCompile(`(?i)\{\{\s*([A-Z][A-Z0-9_]*)[\s_]*([a-z0-9]{8})\s*\}\}`)

// PendingPrefixMax bounds how far a still-incomplete placeholder may grow
// before a stream gives up holding it back: the longest kind, the 8-char
// hash, and room for the tolerated spaces and braces.
const PendingPrefixMax = 64

// pendingStartRe matches text that could still be growing into a
// placeholder: from `{{` through kind, hash and braces, with nothing
// beyond them yet.
var pendingStartRe = regexp.MustCompile(`(?i)\{\{\s*[A-Z]?[A-Z0-9_]{0,24}[\s_]*[a-z0-9]{0,8}\s*\}{0,2}$`)

var (
	mu     sync.Mutex
	values = map[string]string{} // placeholder → original value
	used   = map[string]uint64{} // placeholder → last-use clock
	clock  uint64
	keyOf  []byte
)

// key returns the HMAC key masking placeholders are made with, created once
// per process. Values are memory-only, so a per-process key keeps
// placeholders for the same value stable within a run.
func key() []byte {
	mu.Lock()
	defer mu.Unlock()
	if keyOf != nil {
		return keyOf
	}
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	keyOf = b
	return keyOf
}

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// tag is the placeholder v of kind goes as, made and not remembered.
func tag(kind, v string) string {
	h := hmac.New(sha256.New, key())
	h.Write([]byte(kind + "\x00" + v))
	return "{{" + kind + "_" + strings.ToLower(b32.EncodeToString(h.Sum(nil))[:8]) + "}}"
}

// placeholder returns the placeholder v of kind goes as, remembering the
// value so Restore can put it back.
func placeholder(kind, v string) string {
	p := tag(kind, v)
	mu.Lock()
	if _, ok := values[p]; !ok {
		makeRoom()
		values[p] = v
	}
	clock++
	used[p] = clock
	mu.Unlock()
	return p
}

// makeRoom lets the half of values used longest ago go when the store is
// full; called with mu held.
func makeRoom() {
	if len(values) < placeholderMaxValues {
		return
	}
	type pv struct {
		p string
		u uint64
	}
	ps := make([]pv, 0, len(values))
	for p, u := range used {
		ps = append(ps, pv{p, u})
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].u < ps[j].u })
	for _, x := range ps[:len(ps)/2] {
		delete(values, x.p)
		delete(used, x.p)
	}
}

// found is one value a rule located in s, with its placeholder ready.
type found struct {
	a, z int
	p    string
}

// Mask masks every value the rules find in s, replacing each with its
// placeholder. Matches are collected from s as it was, ordered by position
// (the longer one first at a tie, then the earlier rule), and applied in
// one pass: a placeholder written for an earlier match is never masked
// again, an ID card keeps the phone-looking digits inside it, and an email
// keeps its digit local part.
func Mask(s string) string {
	if s == "" {
		return s
	}
	var all []found
	for _, r := range rules {
		for _, m := range r.re.FindAllStringSubmatchIndex(s, -1) {
			ga, gz := m[2*r.group], m[2*r.group+1]
			if ga < 0 || gz < 0 {
				continue
			}
			v := s[ga:gz]
			if len(v) < r.minLen {
				continue
			}
			if r.noDigits && insideDigitRun(s, ga, gz) {
				continue
			}
			all = append(all, found{ga, gz, placeholder(r.kind, v)})
		}
	}
	if len(all) == 0 {
		return s
	}
	// Position order, the longer match first where two start together (an
	// email over the phone its local part looks like, the ID card over the
	// phone inside it); ties beyond that keep rule order (stable sort).
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].a != all[j].a {
			return all[i].a < all[j].a
		}
		return all[i].z-all[i].a > all[j].z-all[j].a
	})
	var b strings.Builder
	last := 0
	for _, f := range all {
		if f.a < last {
			continue // an overlap already claimed by the longer match
		}
		b.WriteString(s[last:f.a])
		b.WriteString(f.p)
		last = f.z
	}
	b.WriteString(s[last:])
	return b.String()
}

// insideDigitRun says s[ga:gz] has a digit glued to either side, so the
// match sits inside a longer number rather than standing alone.
func insideDigitRun(s string, ga, gz int) bool {
	if ga > 0 && s[ga-1] >= '0' && s[ga-1] <= '9' {
		return true
	}
	if gz < len(s) && s[gz] >= '0' && s[gz] <= '9' {
		return true
	}
	return false
}

// Restore puts the values back in s, whatever a model may have done to a
// placeholder's braces and case along the way.
func Restore(s string) string { return restore(s, false) }

// RestoreText is Restore for already-decoded text — a parsed SSE event's
// text field rather than raw JSON. Values are remembered decoded, so they
// go back exactly as they were masked.
func RestoreText(s string) string { return restore(s, false) }

// restore swaps remembered values back into s. jsonMode is for raw JSON
// text, where a value must go back in its JSON-escaped form to keep the
// payload valid; decoded text takes the value as it was.
func restore(s string, jsonMode bool) string {
	mu.Lock()
	n := len(values)
	mu.Unlock()
	if n == 0 || !strings.Contains(s, "{{") {
		return s
	}
	var b strings.Builder
	last := 0
	for _, m := range placeholderBody.FindAllStringSubmatchIndex(s, -1) {
		// The kind class ends in an optional run of underscores, so the
		// greedy kind swallows the separator: trim it back off before the
		// canonical form is built (API_KEY__hash → API_KEY_hash).
		kind := strings.TrimRight(strings.ToUpper(s[m[2]:m[3]]), "_")
		p := "{{" + kind + "_" + strings.ToLower(s[m[4]:m[5]]) + "}}"
		mu.Lock()
		v, ok := values[p]
		mu.Unlock()
		if !ok {
			continue
		}
		if jsonMode {
			v = escapeJSONValue(v)
		}
		b.WriteString(s[last:m[0]])
		b.WriteString(v)
		last = m[1]
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// escapeJSONValue renders v as the inside of a JSON string (Marshal minus
// the surrounding quotes), so a value remembered from a decoded string can
// go back into raw JSON text keeping the payload valid.
func escapeJSONValue(v string) string {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	return string(b[1 : len(b)-1])
}

// Active says the store holds values, so a response may still carry
// placeholders to restore even after the switch is off.
func Active() bool {
	mu.Lock()
	defer mu.Unlock()
	return len(values) > 0
}

// PendingPrefix reports where s ends in something that could still grow
// into a placeholder: the index of the first viable incomplete `{{...`
// tail, or -1. A tail that already has a placeholder's full shape (even
// one Restore has no value for) is not viable — it cannot grow into a
// different one. This is what a stream holds back while the rest of a
// split placeholder is still arriving.
func PendingPrefix(s string) int {
	for i := 0; i < len(s)-1; {
		j := strings.Index(s[i:], "{{")
		if j < 0 {
			return -1
		}
		i += j
		tail := s[i:]
		if len(tail) <= PendingPrefixMax &&
			pendingStartRe.MatchString(tail) &&
			!placeholderBody.MatchString(tail) {
			return i
		}
		i += 2
	}
	return -1
}

// MaskBody masks a whole upstream request body (the gateway's rendered JSON,
// or a passthrough body such as embeddings').
//
// The rules run on decoded string values only, never on the JSON text:
// a value is found after the JSON escapes are resolved, so a match can no
// longer start inside a \uXXXX sequence and leave a bare backslash behind
// (the 2026-11 incident: Go renders <mail@host> as \u003c...\u003e and the
// EMAIL rule ate the u003c, sending the upstream invalid JSON). A body with
// nothing to mask goes back byte for byte; only a masked one is re-marshaled.
func MaskBody(body string) string {
	if out, ok := maskJSONValues(body); ok {
		return out
	}
	// Not one JSON value (never expected of the gateway's own render, kept
	// for odd passthrough): text masking as before, syntax risk and all.
	return Mask(body)
}

// maskJSONValues parses body, masks every string value and re-marshals.
// ok is false when body is not exactly one JSON value, telling the caller
// to fall back to text masking. An unaffected body keeps its exact bytes —
// a re-marshal would only reorder keys and re-escape characters — and
// numbers ride along as json.Number so a masked body keeps their digits.
func maskJSONValues(body string) (string, bool) {
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return "", false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return "", false
	}
	masked, changed := maskStrings(root)
	if !changed {
		return body, true
	}
	out, err := json.Marshal(masked)
	if err != nil {
		return "", false
	}
	return string(out), true
}

// maskStrings walks a decoded JSON tree and masks every string value,
// reporting whether anything changed. Object keys are left alone: masking
// a key would rename the field.
func maskStrings(v any) (any, bool) {
	switch t := v.(type) {
	case string:
		m := Mask(t)
		return m, m != t
	case map[string]any:
		changed := false
		for k, sv := range t {
			nv, c := maskStrings(sv)
			if c {
				t[k] = nv
				changed = true
			}
		}
		return t, changed
	case []any:
		changed := false
		for i, sv := range t {
			nv, c := maskStrings(sv)
			if c {
				t[i] = nv
				changed = true
			}
		}
		return t, changed
	default:
		return v, false
	}
}

// RestoreBody puts the values back in an upstream response body (raw JSON
// text): each remembered value goes back in its JSON-escaped form, so the
// payload it lands in stays valid.
func RestoreBody(body string) string { return restore(body, true) }

// Reset drops every remembered value and the key; for tests.
func Reset() {
	mu.Lock()
	values = map[string]string{}
	used = map[string]uint64{}
	clock = 0
	keyOf = nil
	mu.Unlock()
}
