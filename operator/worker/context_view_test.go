package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codemowers/agent/operator/internal/loop"
)

type blockedContextWriter struct {
	http.ResponseWriter
	entered, release chan struct{}
}

func (w blockedContextWriter) Write(data []byte) (int, error) {
	close(w.entered)
	<-w.release
	return w.ResponseWriter.Write(data)
}

func TestSlowContextReaderDoesNotBlockNextModelRequest(t *testing.T) {
	v := newContextView("token")
	v.capture(loop.Request{Model: "first"})
	r := httptest.NewRequest("GET", "/context", nil)
	r.Header.Set("Authorization", "Bearer token")
	entered, release, served := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() { v.ServeHTTP(blockedContextWriter{httptest.NewRecorder(), entered, release}, r); close(served) }()
	<-entered
	defer func() { close(release); <-served }()
	captured := make(chan struct{})
	go func() { v.capture(loop.Request{Model: "next"}); close(captured) }()
	select {
	case <-captured:
	case <-time.After(5 * time.Second):
		t.Fatal("context download held up the next model request")
	}
}

func TestContextViewIsAuthenticatedRedactedAndDoesNotMutateRequest(t *testing.T) {
	t.Setenv("TEST_API_KEY", "context-secret-987654")
	t.Setenv("AGENT_MODEL_PROVIDER_KEY_1", "alternate-provider-value")
	t.Setenv("AGENT_CONTEXT_TOKENS", "64000")
	v := newContextView("viewer-token")
	request := loop.Request{Model: "test", System: []loop.Block{loop.Text("System context-secret-987654")}, Tools: []loop.Tool{{Name: "example", InputSchema: map[string]any{"properties": map[string]any{"token": map[string]any{"type": "string"}}}}}, Messages: []loop.Message{{Role: "user", Receipts: []string{"private-receipt"}, Content: []loop.Block{
		loop.Text("Previous execution summary:\nRemember the objective alternate-provider-value 64000"),
		{"type": "tool_result", "tool_use_id": "id", "content": `{"password":"unknown-password","data":{"hello":"world"}}`},
		{"type": "thinking", "thinking": "Visible reasoning", "signature": "opaque-signature"},
		{"type": "image", "source": map[string]any{"type": "base64", "data": "opaque-image"}},
	}}}}
	if v.capture(request) != 1 {
		t.Fatal("missing snapshot revision")
	}
	for _, token := range []string{"", "wrong", "viewer-token"} {
		r := httptest.NewRequest("GET", "/context", nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		v.ServeHTTP(w, r)
		if token != "viewer-token" {
			if w.Code != 401 {
				t.Fatal(w.Code)
			}
			continue
		}
		body := w.Body.String()
		if w.Code != 200 || !json.Valid(w.Body.Bytes()) || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(w.Code, body)
		}
		for _, secret := range []string{"context-secret-987654", "alternate-provider-value", "unknown-password", "opaque-signature", "opaque-image", "private-receipt"} {
			if strings.Contains(body, secret) {
				t.Fatalf("context leaked %s", secret)
			}
		}
		for _, visible := range []string{"Previous execution summary", "Visible reasoning", "hello", "world", "64000", `"token":{"type":"string"}`} {
			if !strings.Contains(body, visible) {
				t.Fatalf("missing context %s: %s", visible, body)
			}
		}
	}
	if request.System[0]["text"] != "System context-secret-987654" || request.Messages[0].Content[2]["signature"] != "opaque-signature" {
		t.Fatal("inspection changed model input")
	}
}

func TestContextViewReportsNoRequestYet(t *testing.T) {
	v := newContextView("token")
	r := httptest.NewRequest("GET", "/context", nil)
	r.Header.Set("Authorization", "Bearer token")
	w := httptest.NewRecorder()
	v.ServeHTTP(w, r)
	if w.Code != 409 {
		t.Fatal(w.Code)
	}
}
