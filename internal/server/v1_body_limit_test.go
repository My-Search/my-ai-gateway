package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// oversizedBody builds a JSON body one byte over the cap. The payload is a
// single long string field so the request is valid JSON right up to the limit.
func oversizedBody() string {
	pad := strings.Repeat("a", maxRequestBodyBytes)
	return `{"model":"m","input":"` + pad + `"}`
}

// TestReadRequestBodyRejectsOversizedBody pins the helper contract: a body over
// maxRequestBodyBytes is reported as tooLarge and never returned, so callers
// cannot accidentally forward a truncated payload.
func TestReadRequestBodyRejectsOversizedBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	var gotLen int
	var gotTooLarge bool
	r.POST("/probe", func(c *gin.Context) {
		body, tooLarge := readRequestBody(c)
		gotLen, gotTooLarge = len(body), tooLarge
		c.Status(http.StatusNoContent)
	})

	req := httptest.NewRequest(http.MethodPost, "/probe", strings.NewReader(oversizedBody()))
	r.ServeHTTP(httptest.NewRecorder(), req)

	if !gotTooLarge {
		t.Fatalf("tooLarge = false, want true for a %d-byte body", maxRequestBodyBytes+1)
	}
	if gotLen != 0 {
		t.Errorf("body length = %d, want 0 (oversized bodies must not be returned)", gotLen)
	}
}

// TestReadRequestBodyAcceptsBodyAtLimit is the boundary check: exactly
// maxRequestBodyBytes must still pass through untouched.
func TestReadRequestBodyAcceptsBodyAtLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	var gotLen int
	var gotTooLarge bool
	r.POST("/probe", func(c *gin.Context) {
		body, tooLarge := readRequestBody(c)
		gotLen, gotTooLarge = len(body), tooLarge
		c.Status(http.StatusNoContent)
	})

	body := strings.Repeat("a", maxRequestBodyBytes)
	req := httptest.NewRequest(http.MethodPost, "/probe", strings.NewReader(body))
	r.ServeHTTP(httptest.NewRecorder(), req)

	if gotTooLarge {
		t.Fatal("tooLarge = true, want false for a body exactly at the limit")
	}
	if gotLen != maxRequestBodyBytes {
		t.Errorf("body length = %d, want %d", gotLen, maxRequestBodyBytes)
	}
}

// TestV1ChatCompletionsRejectsOversizedBody checks the OpenAI envelope and the
// 413 status on the main relay route.
func TestV1ChatCompletionsRejectsOversizedBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerV1Routes(r.Group("/v1"), Deps{})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(oversizedBody()))
	req.Header.Set("Authorization", "Bearer sk-myai-test")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 (body: %s)", w.Code, w.Body.String())
	}
	var env struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("invalid JSON error envelope: %v (%s)", err, w.Body.String())
	}
	if env.Error.Type != "invalid_request_error" {
		t.Errorf("error.type = %q, want invalid_request_error", env.Error.Type)
	}
	if !strings.Contains(env.Error.Message, "32MB") {
		t.Errorf("error.message = %q, want it to state the 32MB limit", env.Error.Message)
	}
}

// TestV1MessagesRejectsOversizedBody checks the Anthropic envelope, which uses
// a different error shape than the OpenAI routes.
func TestV1MessagesRejectsOversizedBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerV1Routes(r.Group("/v1"), Deps{})

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(oversizedBody()))
	req.Header.Set("x-api-key", "sk-ant-test")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 (body: %s)", w.Code, w.Body.String())
	}
	var env struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("invalid JSON error envelope: %v (%s)", err, w.Body.String())
	}
	if env.Type != "error" || env.Error.Type != "invalid_request_error" {
		t.Errorf("envelope = %+v, want type=error / error.type=invalid_request_error", env)
	}
}
