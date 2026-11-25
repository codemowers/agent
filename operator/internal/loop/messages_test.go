package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestToolArgumentsReachLiveViewBeforeResponseFinishes(t *testing.T) {
	r, w := io.Pipe()
	ready, release, finished := make(chan string, 2), make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := readStreamEvents(r, nil, nil, func(block Block, err error) {
			if err != nil {
				t.Error(err)
				return
			}
			if block["type"] == "tool_use" {
				ready <- block["input"].(map[string]any)["path"].(string)
			}
		})
		finished <- err
	}()
	go func() {
		fmt.Fprint(w, "data: "+`{"type":"message_start","message":{}}`+"\n\n")
		fmt.Fprint(w, "data: "+`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"read","name":"read_file","input":{}}}`+"\n\n")
		fmt.Fprint(w, "data: "+`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"src/menu.c\"}"}}`+"\n\n")
		<-release
		fmt.Fprint(w, "data: "+`{"type":"content_block_stop","index":0}`+"\n\n")
		fmt.Fprint(w, "data: "+`{"type":"message_stop"}`+"\n\n")
		w.Close()
	}()
	select {
	case path := <-ready:
		if path != "src/menu.c" {
			t.Error(path)
		}
	case <-time.After(5 * time.Second):
		t.Error("file path waited for the entire response")
	}
	select {
	case err := <-finished:
		t.Error("response finished before release", err)
	default:
	}
	close(release)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}

func TestInvalidStreamedArgumentsFailTheLiveRowWithoutExecuting(t *testing.T) {
	var stream strings.Builder
	for _, event := range []string{
		`{"type":"message_start","message":{}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"bad","name":"read_file","input":{}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_stop"}`,
	} {
		fmt.Fprint(&stream, "data: "+event+"\n\n")
	}
	failed := false
	response, err := readStreamEvents(strings.NewReader(stream.String()), nil, nil, func(block Block, err error) { failed = block["id"] == "bad" && err != nil })
	if err != nil || !failed || len(response.Content) != 0 || len(response.Cut) != 1 {
		t.Fatalf("malformed call was left queued: %+v %v", response, err)
	}
}

type messagesTransport func(*http.Request) (*http.Response, error)

func (f messagesTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestClaudeRequestsReadableThinkingExceptDuringCompaction(t *testing.T) {
	for _, silent := range []bool{false, true} {
		t.Run(fmt.Sprintf("silent=%t", silent), func(t *testing.T) {
			client := MessagesClient{HTTP: &http.Client{Transport: messagesTransport(func(r *http.Request) (*http.Response, error) {
				var request Request
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Fatal(err)
				}
				if silent {
					if request.Thinking != nil {
						t.Fatal("compaction enabled thinking", request.Thinking)
					}
				} else if request.Thinking["type"] != "adaptive" || request.Thinking["display"] != "summarized" {
					t.Fatal("readable thinking not requested", request.Thinking)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`))}, nil
			})}}
			if _, err := client.Complete(context.Background(), Request{Model: "claude-opus-5-5", MaxTokens: 100, Silent: silent}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStreamPreservesThinkingAndToolArguments(t *testing.T) {
	events := []string{
		`{"type":"message_start","message":{"model":"test","usage":{"input_tokens":12,"cache_read_input_tokens":8}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Checking"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"signed"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"t1","name":"read_file","input":{}}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"a.txt\"}"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":4}}`,
		`{"type":"message_stop"}`,
	}
	var stream strings.Builder
	for _, e := range events {
		fmt.Fprintf(&stream, "data: %s\n\n", e)
	}
	var thinking string
	res, err := readStreamEvents(strings.NewReader(stream.String()), func(kind, s string) {
		if kind == "thinking" {
			thinking += s
		}
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if thinking != "Checking" || res.Content[0]["signature"] != "signed" || res.Content[1]["input"].(map[string]any)["path"] != "a.txt" {
		t.Fatalf("lost blocks: %+v", res)
	}
	if res.Usage.Input != 12 || res.Usage.CacheRead != 8 || res.Usage.Output != 4 {
		t.Fatalf("usage %+v", res.Usage)
	}
	_, err = readStreamEvents(strings.NewReader("data: "+events[0]+"\n\n"), nil, nil, nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
}
func TestMessagesRetriesHTTPButNeverPartialStream(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("x-api-key") != "key" || r.URL.Path != "/v1/messages" {
			t.Error("invalid request")
		}
		if calls == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{\"model\":\"test\"}}\n\n")
		if calls == 2 {
			// Headers but no output, as from a server killed while reading
			// the prompt: safe to retry.
			return
		}
		// Output already streamed: never replayed.
		fmt.Fprint(w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"par\"}}\n\n")
	}))
	defer server.Close()
	client := MessagesClient{BaseURL: server.URL, APIKey: "key"}
	_, err := client.Complete(context.Background(), Request{Model: "test", MaxTokens: 100, Stream: true})
	if !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, errNoOutput) || calls != 3 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

type fakeModel struct {
	requests  []Request
	responses []Response
}

func (f *fakeModel) Complete(_ context.Context, r Request) (Response, error) {
	f.requests = append(f.requests, r)
	if len(f.responses) == 0 {
		return Response{}, errors.New("unexpected model call")
	}
	v := f.responses[0]
	f.responses = f.responses[1:]
	return v, nil
}
func toolBlock(id, name string) Block {
	return Block{"type": "tool_use", "id": id, "name": name, "input": map[string]any{}}
}
func TestBlockedBuildPreventsWorkaroundAndPersistsToolResults(t *testing.T) {
	session, err := OpenSession(filepath.Join(t.TempDir(), "session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	model := &fakeModel{responses: []Response{{Content: []Block{toolBlock("b", "builder__skaffold_run"), toolBlock("s", "bash")}, StopReason: "tool_use"}}}
	shellCalls := 0
	l := Loop{Client: model, Session: session, Tools: map[string]Executor{
		"builder__skaffold_run": func(context.Context, json.RawMessage) ToolResult {
			return ToolResult{Content: "registry is full", Failed: true, Blocked: true}
		},
		"bash": func(context.Context, json.RawMessage) ToolResult { shellCalls++; return ToolResult{} },
	}}
	res, err := l.Run(context.Background(), []Block{Text("deploy")})
	if err != nil || !res.Blocked || shellCalls != 0 || res.Text != "registry is full" {
		t.Fatalf("res=%+v shell=%d err=%v", res, shellCalls, err)
	}
	reopened, err := OpenSession(session.Path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reopened.Messages) != 3 || len(reopened.Messages[2].Content) != 2 {
		t.Fatalf("session %+v", reopened.Messages)
	}
}
func TestTornSessionWriteIsTruncatedToLastFullLine(t *testing.T) {
	p := filepath.Join(t.TempDir(), "session.jsonl")
	s, err := OpenSession(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Append(Message{Role: "user", Content: []Block{Text("hello")}}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	torn := `{"role":"assistant","content":[{"type":"te`
	if _, err := f.WriteString(torn); err != nil {
		t.Fatal(err)
	}
	f.Close()
	s, err = OpenSession(p)
	if err != nil {
		t.Fatal(err)
	}
	if s.Truncated != int64(len(torn)) || len(s.Messages) != 1 {
		t.Fatalf("truncated %d, messages %+v", s.Truncated, s.Messages)
	}
	if err := s.Append(Message{Role: "assistant", Content: []Block{Text("hi")}}); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSession(p)
	if err != nil || s.Truncated != 0 || len(s.Messages) != 2 {
		t.Fatalf("reopen: %v %d %+v", err, s.Truncated, s)
	}
}

func TestCorruptCompleteSessionLineFails(t *testing.T) {
	p := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(p, []byte("{\"role\":\"user\"\n{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSession(p); err == nil {
		t.Fatal("corrupt complete line accepted")
	}
}

func TestInterruptedToolIsResolvedWithoutReexecution(t *testing.T) {
	p := filepath.Join(t.TempDir(), "session.jsonl")
	s, err := OpenSession(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Append(Message{Role: "assistant", Content: []Block{toolBlock("a", "bash")}}); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSession(p)
	if err != nil {
		t.Fatal(err)
	}
	last := s.Messages[len(s.Messages)-1]
	if last.Role != "user" || last.Content[0]["tool_use_id"] != "a" || last.Content[0]["is_error"] != true {
		t.Fatal(last)
	}
}
func TestSteeringIsPulledBetweenModelCalls(t *testing.T) {
	model := &fakeModel{responses: []Response{{Content: []Block{Text("First answer")}, StopReason: "end_turn"}, {Content: []Block{Text("Updated answer")}, StopReason: "end_turn"}}}
	pulls := 0
	l := Loop{Client: model, Session: &Session{}, Pull: func(context.Context) ([]Block, error) {
		pulls++
		if pulls == 1 {
			return []Block{Text("New steering")}, nil
		}
		return nil, nil
	}}
	_, err := l.Run(context.Background(), []Block{Text("Initial request")})
	if err != nil {
		t.Fatal(err)
	}
	if len(model.requests) != 2 || model.requests[1].Messages[2].Content[0]["text"] != "New steering" {
		t.Fatal(model.requests)
	}
}

func TestOutputLimitDropsCutToolCallAndContinues(t *testing.T) {
	events := []string{
		`{"type":"message_start","message":{"model":"test"}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Writing"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"w","name":"write_file","input":{}}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"a.go\",\"content\":\"pack"}}`,
		`{"type":"message_delta","delta":{"stop_reason":"max_tokens"}}`,
		`{"type":"message_stop"}`,
	}
	var stream strings.Builder
	for _, e := range events {
		fmt.Fprintf(&stream, "data: %s\n\n", e)
	}
	cut, err := readStreamEvents(strings.NewReader(stream.String()), nil, nil, nil)
	if err != nil || len(cut.Content) != 1 || len(cut.Cut) != 1 || cut.Cut[0] != "write_file" {
		t.Fatalf("cut stream: %+v %v", cut, err)
	}
	// Invalid arguments without the output limit are dropped too, with a reason.
	broken := strings.Replace(stream.String(), "max_tokens", "tool_use", 1)
	malformed, err := readStreamEvents(strings.NewReader(broken), nil, nil, nil)
	if err != nil || len(malformed.Cut) != 1 || !strings.Contains(malformed.CutReasons[0], "write_file: ") {
		t.Fatalf("malformed stream: %+v %v", malformed, err)
	}

	session, err := OpenSession(filepath.Join(t.TempDir(), "session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	writes := 0
	model := &fakeModel{responses: []Response{cut, {Content: []Block{Text("Done in parts.")}, StopReason: "end_turn"}}}
	l := Loop{Client: model, Session: session, Request: Request{MaxTokens: 100}, Tools: map[string]Executor{
		"write_file": func(context.Context, json.RawMessage) ToolResult { writes++; return ToolResult{} },
	}}
	if _, err := l.Run(context.Background(), []Block{Text("write")}); err != nil || writes != 0 || len(model.requests) != 2 {
		t.Fatalf("err=%v writes=%d calls=%d", err, writes, len(model.requests))
	}
	note := session.Messages[2].Content[0]["text"].(string)
	if !strings.Contains(note, "output limit of 100") || !strings.Contains(note, "write_file") {
		t.Fatal(note)
	}

	model = &fakeModel{responses: []Response{cut, cut, cut}}
	l.Client = model
	if _, err := l.Run(context.Background(), []Block{Text("again")}); err == nil || !strings.Contains(err.Error(), "3 times") {
		t.Fatalf("repeated cut-offs: %v", err)
	}
}

func TestMessagesRetryDroppedConnectionBeforeAnyStream(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			// A model server killed mid-request closes without a response.
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"model":"test","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)
	}))
	defer server.Close()
	client := MessagesClient{BaseURL: server.URL, APIKey: "key"}
	res, err := client.Complete(context.Background(), Request{Model: "test", MaxTokens: 100})
	if err != nil || calls != 2 || res.Content[0]["text"] != "ok" {
		t.Fatalf("calls=%d err=%v res=%+v", calls, err, res)
	}
}

func TestMalformedToolArgumentsAreRetriedNotFatal(t *testing.T) {
	session, err := OpenSession(filepath.Join(t.TempDir(), "session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	bad := Response{Content: []Block{Text("Writing")}, StopReason: "tool_use", Cut: []string{"bash"}, CutReasons: []string{"bash: 12 bytes: unexpected end of JSON input"}}
	model := &fakeModel{responses: []Response{bad, {Content: []Block{Text("Done.")}, StopReason: "end_turn"}}}
	l := Loop{Client: model, Session: session, Request: Request{MaxTokens: 100}}
	if _, err := l.Run(context.Background(), []Block{Text("go")}); err != nil || len(model.requests) != 2 {
		t.Fatalf("err=%v calls=%d", err, len(model.requests))
	}
	if note := session.Messages[2].Content[0]["text"].(string); !strings.Contains(note, "bash were not valid JSON") {
		t.Fatal(note)
	}
	// An empty argument string is a call without arguments.
	events := []string{
		`{"type":"message_start","message":{"model":"test"}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"g","name":"get_task","input":{}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":""}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
		`{"type":"message_stop"}`,
	}
	var stream strings.Builder
	for _, e := range events {
		fmt.Fprintf(&stream, "data: %s\n\n", e)
	}
	res, err := readStreamEvents(strings.NewReader(stream.String()), nil, nil, nil)
	if err != nil || len(res.Cut) != 0 || res.Content[0]["input"] == nil {
		t.Fatalf("empty arguments: %+v %v", res, err)
	}
}
