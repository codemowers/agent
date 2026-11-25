package loop

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type observingModel func(context.Context, Request) (Response, error)

func (f observingModel) Complete(ctx context.Context, request Request) (Response, error) {
	return f(ctx, request)
}

func TestProgressSeparatesModelRequestsToolsAndContextUsage(t *testing.T) {
	state := ""
	responses := []Response{
		{Model: "test", Content: []Block{toolBlock("one", "read_file")}, Usage: Usage{Input: 10, Output: 4, CacheRead: 20, CacheWrite: 30}},
		{Model: "test", Content: []Block{Text("Done")}, Usage: Usage{Input: 7, Output: 3, CacheRead: 100, CacheWrite: 2}},
	}
	var observed []Result
	model := observingModel(func(context.Context, Request) (Response, error) {
		if state != "working" {
			t.Fatalf("model request shown as %q", state)
		}
		response := responses[0]
		responses = responses[1:]
		return response, nil
	})
	l := Loop{Client: model, Session: &Session{}, Emit: func(e Event) {
		if e.Type == "activity" {
			state = e.State
		}
	}, Observe: func(r Result) { observed = append(observed, r) }, Tools: map[string]Executor{
		"read_file": func(context.Context, json.RawMessage) ToolResult {
			if state != "tools" {
				t.Fatalf("tool execution shown as %q", state)
			}
			return ToolResult{Content: "File contents"}
		},
	}}
	result, err := l.Run(context.Background(), []Block{Text("Read the file")})
	if err != nil {
		t.Fatal(err)
	}
	if result.Calls != 2 || result.Usage != (Usage{Input: 17, Output: 7, CacheRead: 120, CacheWrite: 32}) {
		t.Fatalf("turn usage: %+v", result)
	}
	if len(observed) != 2 || *observed[0].ContextTokens != 60 || *observed[1].ContextTokens != 109 || *result.ContextTokens != 109 {
		t.Fatalf("latest-request context confused with turn totals: %+v", observed)
	}
	if state == "working" || state == "tools" {
		t.Fatalf("finished turn still shown as %q", state)
	}
}

func TestCompactionUsageIsCountedWithoutStreamingPrivateSummary(t *testing.T) {
	model := &fakeModel{responses: []Response{
		{Model: "test", Content: []Block{toolBlock("read", "read_file")}, Usage: Usage{Input: 120, Output: 5}},
		{Model: "test", Content: []Block{Text("Private summary")}, Usage: Usage{Input: 150, Output: 20}},
		{Model: "test", Content: []Block{Text("Done")}, Usage: Usage{Input: 30, Output: 10}},
	}}
	var compacting bool
	var requests []RequestUsage
	var contexts []Request
	l := Loop{Client: model, ContextTokens: 100, Session: &Session{Messages: []Message{
		{Role: "user", Content: []Block{Text("Earlier request")}},
		{Role: "assistant", Content: []Block{Text("Earlier answer")}},
	}}, ObserveContext: func(request Request) { contexts = append(contexts, request) }, ObserveRequest: func(request RequestUsage) { requests = append(requests, request) }, Tools: map[string]Executor{"read_file": func(context.Context, json.RawMessage) ToolResult { return ToolResult{Content: "File"} }}, Emit: func(e Event) {
		if e.Type == "activity" && e.State == "compacting" {
			compacting = true
		}
		if e.Type == "assistant" && e.Text == "Private summary" {
			t.Fatal("compaction summary exposed as assistant output")
		}
	}}
	result, err := l.Run(context.Background(), []Block{Text("Continue")})
	if err != nil {
		t.Fatal(err)
	}
	// The summary request does not think; a template-driven server gets the
	// switch, not the Claude API effort field.
	if summary := model.requests[1]; summary.ChatTemplateKwargs["enable_thinking"] != false || summary.OutputConfig != nil {
		t.Fatalf("summary request options: %+v %+v", summary.ChatTemplateKwargs, summary.OutputConfig)
	}
	if !compacting || !model.requests[1].Silent || result.Calls != 3 || result.Usage.Input != 300 || result.Usage.Output != 35 || *result.ContextTokens != 30 {
		t.Fatalf("compaction accounting: %+v", result)
	}
	if len(requests) != 3 || requests[0].Kind != "normal" || requests[1].Kind != "compaction" || requests[2].Kind != "normal" || requests[2].Usage.Input != 30 {
		t.Fatalf("per-request measurements became cumulative or mixed compaction: %+v", requests)
	}
	if len(contexts) != 2 || contexts[0].Silent || contexts[1].Silent || !strings.Contains(contexts[1].Messages[0].Content[0]["text"].(string), "Private summary") {
		t.Fatal("context inspection did not follow the compacted normal request")
	}
}

// When the fixed prompt alone exceeds the threshold, one compaction raises
// the turn's threshold instead of compacting before every call.
func TestCompactionDoesNotRepeatWhenContextStaysOverLimit(t *testing.T) {
	model := &fakeModel{responses: []Response{
		{Content: []Block{toolBlock("a", "read_file")}, Usage: Usage{Input: 120}},
		{Content: []Block{Text("Summary")}, Usage: Usage{Input: 150}},
		{Content: []Block{toolBlock("b", "read_file")}, Usage: Usage{Input: 130}},
		{Content: []Block{toolBlock("c", "read_file")}, Usage: Usage{Input: 140}},
		{Content: []Block{Text("Done")}, Usage: Usage{Input: 150}},
	}}
	compactions, raised := 0, false
	var limits []int64
	l := Loop{Client: model, ContextTokens: 100, Session: &Session{Messages: []Message{
		{Role: "user", Content: []Block{Text("Earlier request")}},
		{Role: "assistant", Content: []Block{Text("Earlier answer")}},
	}}, Tools: map[string]Executor{"read_file": func(context.Context, json.RawMessage) ToolResult { return ToolResult{Content: "File"} }}, Emit: func(e Event) {
		if e.Type == "activity" && e.State == "compacting" {
			compactions++
		}
		if e.Type == "system" && strings.Contains(e.Text, "compacting again at 162") {
			raised = true
		}
	}}
	l.ContextLimitChanged = func(value int64) { limits = append(limits, value) }
	result, err := l.Run(context.Background(), []Block{Text("Continue")})
	if err != nil {
		t.Fatal(err)
	}
	if compactions != 1 || !raised || len(model.responses) != 0 {
		t.Fatalf("compactions=%d raised=%v unused=%d", compactions, raised, len(model.responses))
	}
	if result.ContextLimit != 162 || len(limits) != 2 || limits[0] != 100 || limits[1] != 162 {
		t.Fatalf("effective threshold not reported: result=%d updates=%v", result.ContextLimit, limits)
	}
}
