// Package loop runs a model turn using the Anthropic Messages protocol.
package loop

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Block retains unknown fields, including signed and redacted thinking, verbatim.
type Block map[string]any

type Message struct {
	Receipts []string `json:"-"`
	Role     string   `json:"role"`
	Content  []Block  `json:"content"`
}

type Tool struct {
	Name         string            `json:"name"`
	Description  string            `json:"description"`
	InputSchema  map[string]any    `json:"input_schema"`
	CacheControl map[string]string `json:"cache_control,omitempty"`
}

type Request struct {
	Silent bool `json:"-"`
	// BlockBinding is the Claude API's thinking.block_binding
	// prefix_mismatch_behavior; set, the client sends it with its beta header.
	BlockBinding string         `json:"-"`
	Model        string         `json:"model"`
	MaxTokens    int            `json:"max_tokens"`
	System       []Block        `json:"system,omitempty"`
	Messages     []Message      `json:"messages"`
	Tools        []Tool         `json:"tools,omitempty"`
	Thinking     map[string]any `json:"thinking,omitempty"`
	// OutputConfig carries the Messages API effort.
	OutputConfig *OutputConfig `json:"output_config,omitempty"`
	// ChatTemplateKwargs are llama.cpp chat template variables.
	ChatTemplateKwargs map[string]any `json:"chat_template_kwargs,omitempty"`
	Stream             bool           `json:"stream"`
}

type OutputConfig struct {
	Effort string `json:"effort,omitempty"`
}

// ModelOptions decodes the Task's effort and chat template variables;
// "true" and "false" become booleans, which templates compare with "is".
func ModelOptions(effort, kwargs string) (*OutputConfig, map[string]any, error) {
	var config *OutputConfig
	if effort != "" {
		config = &OutputConfig{Effort: effort}
	}
	if kwargs == "" {
		return config, nil, nil
	}
	var raw map[string]string
	if err := json.Unmarshal([]byte(kwargs), &raw); err != nil {
		return nil, nil, fmt.Errorf("chat template variables: %w", err)
	}
	values := map[string]any{}
	for k, v := range raw {
		switch v {
		case "true":
			values[k] = true
		case "false":
			values[k] = false
		default:
			values[k] = v
		}
	}
	return config, values, nil
}

type Usage struct {
	Input      int64 `json:"input_tokens"`
	Output     int64 `json:"output_tokens"`
	CacheRead  int64 `json:"cache_read_input_tokens"`
	CacheWrite int64 `json:"cache_creation_input_tokens"`
}

type Response struct {
	Model      string  `json:"model"`
	Content    []Block `json:"content"`
	StopReason string  `json:"stop_reason"`
	Usage      Usage   `json:"usage"`
	// Cut names tool calls whose arguments were cut off by the output limit
	// or were not valid JSON; they are removed from Content and never run.
	Cut []string `json:"-"`
	// CutReasons explains each Cut entry for the worker log.
	CutReasons []string `json:"-"`
}

// errNoOutput marks a stream that ended before any content block.
var errNoOutput = errors.New("model stream ended before any output")

// retryBudget bounds retries of model requests that produced no stream.
var retryBudget = 5 * time.Minute

type APIError struct {
	Status        int
	Kind, Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("model API HTTP %d (%s): %s", e.Status, e.Kind, e.Message)
}

// ThinkingBindingMismatch reports the Claude API refusing replayed thinking
// whose request prefix changed, such as an MCP server attached or removed
// since the block was written. The refusal names the drop_block setting.
func (e *APIError) ThinkingBindingMismatch() bool {
	return e.Status == 400 && strings.Contains(e.Message, "prefix_mismatch_behavior")
}

// DropMismatchedThinking is the block binding that drops replayed thinking
// the API cannot verify instead of failing the request.
const DropMismatchedThinking = "drop_block"

// thinkingBindingBeta is required with thinking.block_binding.
const thinkingBindingBeta = "thinking-binding-controls-2026-08-01"

func (e *APIError) CreditsExhausted() bool {
	s := strings.ToLower(e.Message)
	return (e.Status == 400 || e.Status == 402) && (strings.Contains(s, "credit balance") || strings.Contains(s, "insufficient credit") || strings.Contains(s, "quota exhausted"))
}

type MessagesClient struct {
	BaseURL, APIKey string
	HTTP            *http.Client
	// Delta receives text and thinking as they arrive. Failed streams are never retried.
	Delta       func(kind, text string)
	BlockStart  func(Block)
	BlockUpdate func(Block, error)
}

// HostedAPI reports whether baseURL is the Claude API.
func HostedAPI(baseURL string) bool {
	parsed, _ := url.Parse(baseURL)
	return baseURL == "" || parsed != nil && parsed.Hostname() == "api.anthropic.com"
}

func (c *MessagesClient) Complete(ctx context.Context, request Request) (Response, error) {
	if !HostedAPI(c.BaseURL) {
		// Block binding is a Claude API control; other servers do not take it.
		request.BlockBinding = ""
	} else {
		// Newer Claude models omit readable thinking unless requested.
		// Silent compaction requests keep their low-effort configuration.
		if !request.Silent && request.Thinking == nil {
			request.Thinking = map[string]any{"type": "adaptive", "display": "summarized"}
		}
		// The binding is accepted only with adaptive thinking.
		if request.BlockBinding != "" && request.Thinking["type"] == "adaptive" {
			request.Thinking = maps.Clone(request.Thinking)
			request.Thinking["block_binding"] = map[string]any{"prefix_mismatch_behavior": request.BlockBinding}
		} else {
			request.BlockBinding = ""
		}
		cached := func(b Block) Block {
			v := maps.Clone(b)
			v["cache_control"] = map[string]string{"type": "ephemeral"}
			return v
		}
		request.System = append([]Block(nil), request.System...)
		if n := len(request.System); n > 0 {
			request.System[n-1] = cached(request.System[n-1])
		}
		request.Tools = append([]Tool(nil), request.Tools...)
		if n := len(request.Tools); n > 0 {
			request.Tools[n-1].CacheControl = map[string]string{"type": "ephemeral"}
		}
		request.Messages = append([]Message(nil), request.Messages...)
		if n := len(request.Messages); n > 0 {
			last := request.Messages[n-1]
			last.Content = append([]Block(nil), last.Content...)
			if m := len(last.Content); m > 0 && last.Content[m-1]["type"] != "thinking" {
				last.Content[m-1] = cached(last.Content[m-1])
			}
			request.Messages[n-1] = last
		}
	}
	body, err := json.Marshal(request)
	if err != nil {
		return Response{}, err
	}
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Hour}
	}
	url := strings.TrimRight(c.BaseURL, "/") + "/v1/messages"
	if c.BaseURL == "" {
		url = "https://api.anthropic.com/v1/messages"
	}
	// A restarting model server refuses connections or answers 503 while it
	// loads; nothing streamed yet, so the request is retried within a budget.
	// A partial stream is never replayed.
	deadline := time.Now().Add(retryBudget)
	wait := func(attempt int, retryAfter string) error {
		delay := min(time.Second*time.Duration(1<<min(attempt, 5)), 30*time.Second)
		if n, err := strconv.Atoi(retryAfter); err == nil && n >= 0 && n <= 120 {
			delay = time.Duration(n) * time.Second
		}
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return Response{}, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept-Encoding", "identity")
		if request.Stream {
			req.Close = true
			req.Header.Set("Accept", "text/event-stream")
		} else {
			req.Header.Set("Accept", "application/json")
		}
		req.Header.Set("x-api-key", c.APIKey)
		req.Header.Set("anthropic-version", "2023-06-01")
		if request.BlockBinding != "" {
			req.Header.Set("anthropic-beta", thinkingBindingBeta)
		}
		req.Header.Set("User-Agent", "codemowers-agent (+https://github.com/codemowers/agent)")
		res, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil || time.Now().After(deadline) {
				return Response{}, err
			}
			if err := wait(attempt, ""); err != nil {
				return Response{}, err
			}
			continue
		}
		if res.StatusCode >= 200 && res.StatusCode < 300 {
			var response Response
			if strings.Contains(res.Header.Get("Content-Type"), "text/event-stream") {
				delta, blockStart, blockUpdate := c.Delta, c.BlockStart, c.BlockUpdate
				if request.Silent {
					delta = nil
					blockStart = nil
					blockUpdate = nil
				}
				response, err = readStreamEvents(res.Body, delta, blockStart, blockUpdate)
			} else {
				err = json.NewDecoder(io.LimitReader(res.Body, 32<<20)).Decode(&response)
				if err == nil && c.Delta != nil && !request.Silent {
					for _, b := range response.Content {
						if s, ok := b["text"].(string); ok {
							c.Delta("text", s)
						}
					}
				}
			}
			res.Body.Close()
			if errors.Is(err, errNoOutput) && ctx.Err() == nil && time.Now().Before(deadline) {
				if err := wait(attempt, ""); err != nil {
					return Response{}, err
				}
				continue
			}
			return response, err
		}
		var payload struct {
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		data, _ := io.ReadAll(io.LimitReader(res.Body, 8192))
		res.Body.Close()
		_ = json.Unmarshal(data, &payload)
		if payload.Error.Message == "" {
			payload.Error.Message = http.StatusText(res.StatusCode)
		}
		apiErr := &APIError{res.StatusCode, payload.Error.Type, payload.Error.Message}
		if time.Now().After(deadline) || (res.StatusCode != 429 && res.StatusCode < 500) {
			return Response{}, apiErr
		}
		if err := wait(attempt, res.Header.Get("Retry-After")); err != nil {
			return Response{}, err
		}
	}
}

func readStreamEvents(r io.Reader, delta func(string, string), blockStart func(Block), blockUpdate func(Block, error)) (Response, error) {
	var response Response
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 8<<20)
	var data []string
	partial := map[int]string{}
	invalid := map[int]string{}
	finish := func() (Response, error) {
		if blockUpdate != nil {
			for index := range partial {
				blockUpdate(response.Content[index], errors.New("tool arguments were cut off before completion"))
			}
		}
		return finishStream(response, partial, invalid)
	}
	stopped := false
	consume := func() error {
		if len(data) == 0 {
			return nil
		}
		var event struct {
			Type         string   `json:"type"`
			Index        int      `json:"index"`
			Message      Response `json:"message"`
			ContentBlock Block    `json:"content_block"`
			Delta        struct {
				Type, Text, Thinking, Signature string
				PartialJSON                     string `json:"partial_json"`
				StopReason                      string `json:"stop_reason"`
			} `json:"delta"`
			Usage json.RawMessage                `json:"usage"`
			Error struct{ Type, Message string } `json:"error"`
		}
		raw := strings.Join(data, "\n")
		data = nil
		if err := json.Unmarshal([]byte(raw), &event); err != nil {
			return fmt.Errorf("invalid model stream event: %w", err)
		}
		switch event.Type {
		case "message_start":
			response = event.Message
		case "content_block_start":
			if event.Index != len(response.Content) || event.ContentBlock == nil {
				return errors.New("invalid content block index")
			}
			response.Content = append(response.Content, event.ContentBlock)
			if blockStart != nil {
				blockStart(event.ContentBlock)
			}
		case "content_block_delta":
			if event.Index < 0 || event.Index >= len(response.Content) {
				return errors.New("invalid content delta index")
			}
			b := response.Content[event.Index]
			add := func(key, value string) { old, _ := b[key].(string); b[key] = old + value }
			switch event.Delta.Type {
			case "text_delta":
				add("text", event.Delta.Text)
				if delta != nil {
					delta("text", event.Delta.Text)
				}
			case "thinking_delta":
				add("thinking", event.Delta.Thinking)
				if delta != nil {
					delta("thinking", event.Delta.Thinking)
				}
			case "signature_delta":
				add("signature", event.Delta.Signature)
			case "input_json_delta":
				partial[event.Index] += event.Delta.PartialJSON
				// Publish complete JSON objects while the rest of the response
				// is still streaming. Never expose unparsed partial credentials.
				if strings.HasSuffix(strings.TrimSpace(partial[event.Index]), "}") {
					var input map[string]any
					if json.Unmarshal([]byte(partial[event.Index]), &input) == nil {
						b["input"] = input
						if blockUpdate != nil {
							blockUpdate(b, nil)
						}
					}
				}
			}
		case "content_block_stop":
			if event.Index < 0 || event.Index >= len(response.Content) {
				return errors.New("invalid content stop index")
			}
			if s, ok := partial[event.Index]; ok {
				var input map[string]any
				if strings.TrimSpace(s) == "" {
					// A call without arguments may stream an empty string.
					response.Content[event.Index]["input"] = map[string]any{}
				} else if err := json.Unmarshal([]byte(s), &input); err != nil {
					invalid[event.Index] = fmt.Sprintf("%d bytes: %v", len(s), err)
				} else {
					response.Content[event.Index]["input"] = input
				}
				delete(partial, event.Index)
			}
			if blockUpdate != nil {
				var err error
				if reason := invalid[event.Index]; reason != "" {
					err = errors.New(reason)
				}
				blockUpdate(response.Content[event.Index], err)
			}
		case "message_delta":
			if event.Delta.StopReason != "" {
				response.StopReason = event.Delta.StopReason
			}
			// Unmarshal into the current value: absent fields keep the message_start counts.
			if len(event.Usage) > 0 {
				if err := json.Unmarshal(event.Usage, &response.Usage); err != nil {
					return err
				}
			}
		case "message_stop":
			stopped = true
		case "error":
			return &APIError{Status: 502, Kind: event.Error.Type, Message: event.Error.Message}
		}
		return nil
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := consume(); err != nil {
				return Response{}, err
			}
			if stopped {
				return finish()
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	// A server killed while reading the prompt has sent headers but no
	// output; such a stream may be retried, unlike one with content.
	silent := func(err error) error {
		if len(response.Content) == 0 {
			return fmt.Errorf("%w: %w", errNoOutput, err)
		}
		return err
	}
	if err := scanner.Err(); err != nil {
		return Response{}, silent(err)
	}
	if err := consume(); err != nil {
		return Response{}, err
	}
	if !stopped {
		return Response{}, silent(io.ErrUnexpectedEOF)
	}
	return finish()
}

// finishStream removes tool calls the output limit cut off. Incomplete
// arguments for any other reason remain a protocol error.
// finishStream removes tool calls whose arguments did not arrive as valid
// JSON, whether the output limit cut them or the model produced them; the
// loop tells the model they did not run instead of failing the turn.
func finishStream(response Response, partial map[int]string, invalid map[int]string) (Response, error) {
	for i, s := range partial {
		invalid[i] = fmt.Sprintf("%d bytes: unfinished", len(s))
	}
	if len(invalid) == 0 {
		return response, nil
	}
	content := response.Content[:0:0]
	for i, b := range response.Content {
		if reason, ok := invalid[i]; ok {
			name, _ := b["name"].(string)
			response.Cut = append(response.Cut, name)
			response.CutReasons = append(response.CutReasons, name+": "+reason)
			continue
		}
		content = append(content, b)
	}
	response.Content = content
	return response, nil
}

// ModelContext asks the model server for the model's maximum context: the
// Claude API's max_input_tokens, or llama.cpp's live per-slot capacity exposed
// by LiteLLM. Model-group metadata also works when a backend is stopped.
// Zero when the server does not say.
func ModelContext(ctx context.Context, baseURL, model, apiKey string) int64 {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	base := strings.TrimRight(baseURL, "/")
	if base == "" {
		base = "https://api.anthropic.com"
	}
	get := func(url string, out any) bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return false
		}
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("User-Agent", "codemowers-agent (+https://github.com/codemowers/agent)")
		res, err := (&http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
		if err != nil {
			return false
		}
		defer res.Body.Close()
		return res.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(out) == nil
	}
	if HostedAPI(baseURL) {
		var info struct {
			MaxInputTokens int64 `json:"max_input_tokens"`
		}
		if get(base+"/v1/models/"+url.PathEscape(model), &info) {
			return info.MaxInputTokens
		}
		return 0
	}
	var props struct {
		Defaults struct {
			Context int64 `json:"n_ctx"`
		} `json:"default_generation_settings"`
	}
	if get(base+"/model-props/"+url.PathEscape(model), &props) && props.Defaults.Context > 0 {
		return props.Defaults.Context
	}
	var groups struct {
		Data []struct {
			Name           string `json:"model_group"`
			MaxInputTokens int64  `json:"max_input_tokens"`
		} `json:"data"`
	}
	if get(base+"/model_group/info?model_group="+url.QueryEscape(model), &groups) {
		for _, group := range groups.Data {
			if group.Name == model {
				return group.MaxInputTokens
			}
		}
	}
	return 0
}
