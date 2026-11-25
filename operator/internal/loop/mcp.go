package loop

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Endpoint struct{ Name, URL, Description, TokenFile, TokenEnv string }
type EndpointState struct {
	Name   string   `json:"name"`
	Title  string   `json:"title,omitempty"`
	State  string   `json:"state"`
	Detail string   `json:"detail,omitempty"`
	Tools  []string `json:"tools,omitempty"`
}
type tokenTransport struct {
	Endpoint Endpoint
	Base     http.RoundTripper
}

func (t tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header = r.Header.Clone()
	token := ""
	if t.Endpoint.TokenFile != "" {
		b, err := os.ReadFile(t.Endpoint.TokenFile)
		if err != nil {
			return nil, err
		}
		token = strings.TrimSpace(string(b))
	} else if t.Endpoint.TokenEnv != "" {
		token = os.Getenv(t.Endpoint.TokenEnv)
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	r.Header.Set("User-Agent", "codemowers-agent (+https://github.com/codemowers/agent)")
	return t.Base.RoundTrip(r)
}

var toolChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

func ToolName(server, name string) string {
	s := toolChars.ReplaceAllString(server+"__"+name, "_")
	if len(s) > 64 {
		s = fmt.Sprintf("%s_%x", s[:47], sha256.Sum256([]byte(s)))[:64]
	}
	return s
}
func ConnectMCP(ctx context.Context, e Endpoint) ([]Tool, map[string]Executor, EndpointState, func(), error) {
	state := EndpointState{Name: e.Name, State: "unavailable"}
	c := mcp.NewClient(&mcp.Implementation{Name: "codemowers-agent", Version: "1"}, nil)
	httpClient := &http.Client{Transport: tokenTransport{e, http.DefaultTransport}, Timeout: 10 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	connect := func(ctx context.Context) (*mcp.ClientSession, error) {
		return c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: e.URL, HTTPClient: httpClient}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-03-26"})
	}
	session, err := connect(ctx)
	if err != nil {
		state.Detail = "Connection failed"
		return nil, nil, state, func() {}, err
	}
	var mu sync.Mutex
	current := func() *mcp.ClientSession { mu.Lock(); defer mu.Unlock(); return session }
	close := func() { _ = current().Close() }
	// A restarted server forgets the session. Requests that it rejected for an
	// unknown session, or that were never sent, did not run and are retried
	// once on a new session; any other failure is never repeated.
	call := func(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		used := current()
		res, err := used.CallTool(ctx, params)
		if err == nil || !errors.Is(err, mcp.ErrSessionMissing) && !errors.Is(err, mcp.ErrConnectionClosed) {
			return res, err
		}
		mu.Lock()
		if session == used {
			fresh, cerr := connect(ctx)
			if cerr != nil {
				mu.Unlock()
				return nil, fmt.Errorf("%w; reconnect failed: %v", err, cerr)
			}
			_ = used.Close()
			session = fresh
		}
		retry := session
		mu.Unlock()
		return retry.CallTool(ctx, params)
	}
	state.Title = session.InitializeResult().ServerInfo.Title
	if state.Title == "" {
		state.Title = session.InitializeResult().ServerInfo.Name
	}
	tools := []Tool{}
	execs := map[string]Executor{}
	for tool, err := range session.Tools(ctx, nil) {
		if err != nil {
			close()
			return nil, nil, state, func() {}, err
		}
		name := ToolName(e.Name, tool.Name)
		if _, exists := execs[name]; exists {
			close()
			return nil, nil, state, func() {}, fmt.Errorf("duplicate MCP tool %s", name)
		}
		schemaData, err := json.Marshal(tool.InputSchema)
		if err != nil {
			close()
			return nil, nil, state, func() {}, err
		}
		var schema map[string]any
		if err := json.Unmarshal(schemaData, &schema); err != nil {
			close()
			return nil, nil, state, func() {}, err
		}
		tools = append(tools, Tool{Name: name, Description: tool.Description, InputSchema: schema})
		state.Tools = append(state.Tools, tool.Name)
		original := tool.Name
		execs[name] = func(ctx context.Context, args json.RawMessage) ToolResult {
			var input map[string]any
			if err := json.Unmarshal(args, &input); err != nil {
				return ToolResult{Content: err.Error(), Failed: true}
			}
			res, err := call(ctx, &mcp.CallToolParams{Name: original, Arguments: input})
			if err != nil {
				return ToolResult{Content: err.Error(), Failed: true}
			}
			return ToolResult{Content: resultContent(res), Failed: res.IsError}
		}
	}
	state.State = "available"
	return tools, execs, state, close, nil
}

// resultContent gives the model the structured result once, with text blocks
// that do not merely repeat it, bounded like shell output.
func resultContent(res *mcp.CallToolResult) string {
	parts := []string{}
	var structured any
	if res.StructuredContent != nil {
		data, _ := json.Marshal(res.StructuredContent)
		_ = json.Unmarshal(data, &structured)
		parts = append(parts, string(data))
	}
	for _, c := range res.Content {
		switch b := c.(type) {
		case *mcp.TextContent:
			var parsed any
			if structured != nil && json.Unmarshal([]byte(b.Text), &parsed) == nil && reflect.DeepEqual(parsed, structured) {
				continue
			}
			parts = append(parts, b.Text)
		default:
			data, _ := json.Marshal(c)
			parts = append(parts, string(data))
		}
	}
	out := strings.Join(parts, "\n")
	if len(out) > toolOutputLimit {
		out = out[:toolOutputLimit] + "\n[truncated: narrow the query]"
	}
	return out
}
