package loop

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestBlockBindingIsSentOnlyToClaudeAPI(t *testing.T) {
	check := func(t *testing.T, r *http.Request, want bool) {
		var body struct {
			Thinking map[string]any `json:"thinking"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		binding, _ := body.Thinking["block_binding"].(map[string]any)
		got := r.Header.Get("anthropic-beta") == thinkingBindingBeta && binding["prefix_mismatch_behavior"] == DropMismatchedThinking
		if got != want || (!want && (r.Header.Get("anthropic-beta") != "" || binding != nil)) {
			t.Fatalf("beta=%q thinking=%v want binding=%t", r.Header.Get("anthropic-beta"), body.Thinking, want)
		}
	}
	ok := `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`
	hosted := MessagesClient{HTTP: &http.Client{Transport: messagesTransport(func(r *http.Request) (*http.Response, error) {
		check(t, r, true)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(ok))}, nil
	})}}
	if _, err := hosted.Complete(context.Background(), Request{Model: "claude-sonnet-5-5", MaxTokens: 100, BlockBinding: DropMismatchedThinking}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		check(t, r, false)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, ok)
	}))
	defer server.Close()
	local := MessagesClient{BaseURL: server.URL}
	if _, err := local.Complete(context.Background(), Request{Model: "gemma", MaxTokens: 100, Thinking: map[string]any{"type": "adaptive"}, BlockBinding: DropMismatchedThinking}); err != nil {
		t.Fatal(err)
	}
}

// bindingModel refuses replayed thinking until the request drops it.
type bindingModel struct{ requests []Request }

func (m *bindingModel) Complete(_ context.Context, r Request) (Response, error) {
	m.requests = append(m.requests, r)
	if r.BlockBinding == "" {
		return Response{}, &APIError{400, "invalid_request_error", `messages.1.content.0: Invalid signature in thinking block. The block is bound to a different conversation. Remove the block, or set thinking.block_binding.prefix_mismatch_behavior to "drop_block".`}
	}
	return Response{Content: []Block{Text("done")}, StopReason: "end_turn"}, nil
}

func TestChangedToolsDropMismatchedThinkingForTheRestOfTheSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	session, err := OpenSession(path)
	if err != nil {
		t.Fatal(err)
	}
	model := &bindingModel{}
	l := Loop{Client: model, Session: session, HostedAPI: true}
	if _, err := l.Run(context.Background(), []Block{Text("Wake")}); err != nil {
		t.Fatal(err)
	}
	if len(model.requests) != 2 || model.requests[1].BlockBinding != DropMismatchedThinking {
		t.Fatalf("requests=%+v", model.requests)
	}
	// A later turn, after a restart, sends the binding from its first request.
	reopened, err := OpenSession(path)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.ThinkingBinding != DropMismatchedThinking || len(reopened.Messages) != 2 {
		t.Fatalf("binding=%q messages=%d", reopened.ThinkingBinding, len(reopened.Messages))
	}
	model.requests = nil
	l = Loop{Client: model, Session: reopened, HostedAPI: true}
	if _, err := l.Run(context.Background(), []Block{Text("Next wake")}); err != nil {
		t.Fatal(err)
	}
	if len(model.requests) != 1 || model.requests[0].BlockBinding != DropMismatchedThinking {
		t.Fatalf("requests=%+v", model.requests)
	}
	// Compaction's rewrite keeps the recorded binding.
	if err := reopened.Replace(reopened.Messages); err != nil {
		t.Fatal(err)
	}
	if again, err := OpenSession(path); err != nil || again.ThinkingBinding != DropMismatchedThinking {
		t.Fatalf("binding after rewrite=%q err=%v", again.ThinkingBinding, err)
	}
}
