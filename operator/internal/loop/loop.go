package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

type ToolResult struct {
	Summary         string
	Content         string
	Failed, Blocked bool
}
type Executor func(context.Context, json.RawMessage) ToolResult
type Model interface {
	Complete(context.Context, Request) (Response, error)
}
type Event struct {
	Type      string `json:"type"`
	ID        string `json:"id,omitempty"`
	Text      string `json:"text,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments any    `json:"arguments,omitempty"`
	State     string `json:"state,omitempty"`
	// Before and After are context tokens around a compaction.
	Before int64 `json:"before,omitempty"`
	After  int64 `json:"after,omitempty"`
}
type Loop struct {
	Client              Model
	Session             *Session
	Request             Request
	Tools               map[string]Executor
	Emit                func(Event)
	Observe             func(Result)
	ObserveRequest      func(RequestUsage)
	ObserveContext      func(Request)
	ContextLimitChanged func(int64)
	// Pull returns newly queued steering between model calls.
	Pull          func(context.Context) ([]Block, error)
	ContextTokens int64
	MaxCalls      int
	// HostedAPI marks the Claude API, which takes effort rather than chat
	// template variables.
	HostedAPI           bool
	ContextWindow       int64
	Provider            string
	CompactBeforeRun    bool
	CompactionClient    Model
	CompactionRequest   *Request
	CompactionHostedAPI bool
	SummaryTokens       int
}
type Result struct {
	Text, Model   string
	Usage         Usage
	Calls         int
	Blocked       bool
	ContextTokens *int64
	ContextLimit  int64
	ModelContext  int64
	APIDurationMs int64
	Compactions   int
}

// RequestUsage measures one request, separate from cumulative turn usage.
type RequestUsage struct {
	Model    string
	Kind     string
	Usage    Usage
	Duration time.Duration
	Success  bool
}

// complete measures every model request, including private compaction requests.
func (l *Loop) complete(ctx context.Context, request Request, result *Result) (Response, error) {
	state := "working"
	if request.Silent {
		state = "compacting"
	}
	l.emit(Event{Type: "activity", State: state})
	if !request.Silent && l.ObserveContext != nil {
		l.ObserveContext(request)
	}
	start := time.Now()
	result.Calls++
	response, err := l.Client.Complete(ctx, request)
	elapsed := time.Since(start)
	result.APIDurationMs += elapsed.Milliseconds()
	if l.ObserveRequest != nil {
		model := response.Model
		if model == "" {
			model = request.Model
		}
		kind := "normal"
		if request.Silent {
			kind = "compaction"
		}
		l.ObserveRequest(RequestUsage{Model: model, Kind: kind, Usage: response.Usage, Duration: elapsed, Success: err == nil})
	}
	if response.Model != "" {
		result.Model = response.Model
	}
	if err == nil || response.Model != "" {
		contextTokens := response.Usage.Input + response.Usage.CacheRead + response.Usage.CacheWrite
		result.ContextTokens = &contextTokens
	}
	result.Usage.Input += response.Usage.Input
	result.Usage.Output += response.Usage.Output
	result.Usage.CacheRead += response.Usage.CacheRead
	result.Usage.CacheWrite += response.Usage.CacheWrite
	if l.Observe != nil {
		l.Observe(*result)
	}
	l.emit(Event{Type: "activity", State: "processing"})
	return response, err
}

func (l *Loop) emit(e Event) {
	if l.Emit != nil {
		l.Emit(e)
	}
}

// maxCutoffs bounds consecutive responses cut off by the output limit.
const maxCutoffs = 2

func (l *Loop) Run(ctx context.Context, inputs []Block) (Result, error) {
	result := Result{ContextLimit: l.ContextTokens, ModelContext: l.ContextWindow}
	var lastContext int64
	if l.Session == nil {
		return result, errors.New("session required")
	}
	if len(inputs) > 0 {
		if err := l.Session.Append(Message{Role: "user", Content: inputs}); err != nil {
			return result, err
		}
	}
	max := l.MaxCalls
	if max == 0 {
		max = 200
	}
	cutoffs := 0
	// limit is the turn's compaction threshold. A compaction that cannot get
	// the context back under it would otherwise repeat on every call.
	limit, compacted, before := l.ContextTokens, false, int64(0)
	setLimit := func(value int64) {
		limit, result.ContextLimit = value, value
		if l.ContextLimitChanged != nil {
			l.ContextLimitChanged(value)
		}
	}
	setLimit(limit)
	if l.CompactBeforeRun && len(l.Session.Messages) >= 4 {
		before = l.estimateContext()
		if err := l.compact(ctx, &result); err != nil {
			return result, err
		}
		result.Compactions++
		compacted = true
		l.CompactionClient, l.CompactionRequest = nil, nil
	}
	for result.Calls < max {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if compacted && lastContext >= limit {
			setLimit(lastContext + lastContext/4)
			l.emit(Event{Type: "system", Text: fmt.Sprintf("Compaction left %d context tokens; compacting again at %d this turn", lastContext, limit)})
		}
		estimate := int64(0)
		if l.ContextWindow > 0 {
			estimate = l.estimateContext()
		}
		if limit > 0 && !compacted && (lastContext >= limit || estimate >= limit) {
			if err := l.compact(ctx, &result); err != nil {
				return result, err
			}
			result.Compactions++
			lastContext, compacted, before = 0, true, lastContext
			if result.Calls >= max {
				break
			}
		}
		request := l.Request
		request.Messages = append([]Message(nil), l.Session.Messages...)
		if l.ContextWindow > 0 && l.estimateContext()+int64(request.MaxTokens) > l.ContextWindow {
			return result, fmt.Errorf("session does not fit model %s's %d-token context after compaction; reduce the prompt or select a larger model", request.Model, l.ContextWindow)
		}
		if l.HostedAPI {
			request.BlockBinding = l.Session.ThinkingBinding
		}
		response, err := l.complete(ctx, request, &result)
		var apiErr *APIError
		if err != nil && l.HostedAPI && request.BlockBinding == "" && errors.As(err, &apiErr) && apiErr.ThinkingBindingMismatch() {
			// Replayed thinking no longer matches its prefix, typically
			// because the attached MCP tools changed between turns. The
			// refusal streamed nothing; retry with unverifiable thinking
			// dropped and keep that for the rest of the session.
			if err := l.Session.SetThinkingBinding(DropMismatchedThinking); err != nil {
				return result, err
			}
			request.BlockBinding = DropMismatchedThinking
			response, err = l.complete(ctx, request, &result)
		}
		if err != nil {
			return result, err
		}
		lastContext = response.Usage.Input + response.Usage.CacheRead + response.Usage.CacheWrite + response.Usage.Output
		requestBytes, _ := json.Marshal(request.Messages)
		if err := l.Session.CheckpointModel(SessionModel{Provider: l.Provider, Name: request.Model, Context: l.ContextWindow, Tokens: lastContext, MessageBytes: int64(len(requestBytes))}); err != nil {
			return result, err
		}
		if compacted {
			// The first request after a summary shows how far the context shrank.
			l.emit(Event{Type: "compaction", Before: before, After: lastContext})
			if lastContext >= limit {
				nextLimit := lastContext + lastContext/4
				if l.ContextWindow > 0 {
					nextLimit = min(nextLimit, l.ContextWindow-int64(l.Request.MaxTokens))
				}
				setLimit(nextLimit)
				l.emit(Event{Type: "system", Text: fmt.Sprintf("Compaction left %d context tokens; compacting again at %d this turn", lastContext, limit)})
			}
		}
		compacted = false
		cut := response.StopReason == "max_tokens"
		malformed := !cut && len(response.Cut) > 0
		if len(response.CutReasons) > 0 {
			l.emit(Event{Type: "system", Text: "Discarded tool arguments: " + strings.Join(response.CutReasons, "; ")})
		}
		if cut || malformed {
			cutoffs++
			if cutoffs > maxCutoffs {
				if malformed {
					return result, fmt.Errorf("model sent invalid tool arguments %d times in a row", maxCutoffs+1)
				}
				return result, fmt.Errorf("model output exceeded max_tokens %d times in a row", maxCutoffs+1)
			}
			if len(response.Content) == 0 {
				response.Content = []Block{Text("[Response without runnable content.]")}
			}
		} else {
			cutoffs = 0
		}
		if len(response.Content) == 0 {
			return result, errors.New("model returned no content")
		}
		if err := l.Session.Append(Message{Role: "assistant", Content: response.Content}); err != nil {
			return result, err
		}
		var toolResults []Block
		for _, b := range response.Content {
			if b["type"] == "text" {
				s, _ := b["text"].(string)
				result.Text += s
				l.emit(Event{Type: "assistant", Text: s})
			}
			if b["type"] == "thinking" {
				text, _ := b["thinking"].(string)
				l.emit(Event{Type: "thinking", Text: text})
			}
			if b["type"] != "tool_use" {
				continue
			}
			name, _ := b["name"].(string)
			id, _ := b["id"].(string)
			if name == "" || id == "" {
				return result, errors.New("model returned invalid tool use")
			}
			args, err := json.Marshal(b["input"])
			if err != nil {
				return result, err
			}
			l.emit(Event{Type: "activity", State: "tools"})
			l.emit(Event{Type: "tool", ID: id, Name: name, Arguments: Mask(b["input"]), State: "running"})
			var out ToolResult
			if result.Blocked {
				out = ToolResult{Content: "Build infrastructure is blocked; no further tools may execute in this turn.", Failed: true}
			} else if fn, ok := l.Tools[name]; ok {
				out = fn(ctx, args)
			} else {
				out = ToolResult{Content: "Unknown tool: " + name, Failed: true}
			}
			state := "done"
			if out.Failed {
				state = "failed"
			}
			l.emit(Event{Type: "tool", ID: id, Name: name, State: state})
			toolResults = append(toolResults, Block{"type": "tool_result", "tool_use_id": id, "content": out.Content, "is_error": out.Failed})
			if out.Blocked {
				result.Blocked = true
				result.Text = out.Summary
				if result.Text == "" {
					result.Text = out.Content
				}
			}
		}
		if cut && !result.Blocked {
			// Continue instead of failing the turn: the model resumes with a
			// note, and cut-off tool calls never ran.
			note := fmt.Sprintf("Your previous response reached the output limit of %d tokens and was cut off.", l.Request.MaxTokens)
			if len(response.Cut) > 0 {
				note += fmt.Sprintf(" The unfinished call(s) to %s were discarded and did not run.", strings.Join(response.Cut, ", "))
			}
			note += " Continue from where you stopped. Write large files in several smaller write_file or edit_file calls and keep reasoning brief."
			toolResults = append(toolResults, Text(note))
		} else if malformed && !result.Blocked {
			toolResults = append(toolResults, Text(fmt.Sprintf("The arguments of your call(s) to %s were not valid JSON, so they did not run. Send them again with valid JSON arguments; write large files in several smaller calls.", strings.Join(response.Cut, ", "))))
		}
		if len(toolResults) > 0 {
			if err := l.Session.Append(Message{Role: "user", Content: toolResults}); err != nil {
				return result, err
			}
		}
		if result.Blocked {
			return result, nil
		}
		messagesBeforePull := len(l.Session.Messages)
		l.emit(Event{Type: "activity", State: "processing"})
		var steering []Block
		if l.Pull != nil {
			steering, err = l.Pull(ctx)
			if err != nil {
				return result, err
			}
			if len(steering) > 0 {
				if err := l.Session.Append(Message{Role: "user", Content: steering}); err != nil {
					return result, err
				}
			}
		}
		if len(toolResults) == 0 && len(steering) == 0 && len(l.Session.Messages) == messagesBeforePull {
			return result, nil
		}
	}
	return result, fmt.Errorf("turn exceeded %d model calls", max)
}
func Text(s string) Block { return Block{"type": "text", "text": s} }
func Mask(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := map[string]any{}
		for k, v := range x {
			lower := strings.ToLower(k)
			if strings.Contains(lower, "token") || strings.Contains(lower, "secret") || strings.Contains(lower, "password") || strings.Contains(lower, "authorization") || strings.Contains(lower, "api_key") {
				m[k] = "[masked]"
			} else {
				m[k] = Mask(v)
			}
		}
		return m
	case []any:
		r := make([]any, len(x))
		for i, v := range x {
			r[i] = Mask(v)
		}
		return r
	default:
		return v
	}
}
