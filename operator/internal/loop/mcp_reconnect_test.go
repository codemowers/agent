package loop

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPCallSurvivesServerRestart(t *testing.T) {
	newHandler := func() http.Handler {
		s := mcp.NewServer(&mcp.Implementation{Name: "probe", Version: "1"}, nil)
		mcp.AddTool(s, &mcp.Tool{Name: "ping"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "pong"}}}, nil, nil
		})
		return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil)
	}
	var current atomic.Value
	current.Store(newHandler())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { current.Load().(http.Handler).ServeHTTP(w, r) }))
	defer srv.Close()
	_, execs, _, closeFn, err := ConnectMCP(context.Background(), Endpoint{Name: "probe", URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	current.Store(newHandler()) // the restarted server knows no sessions
	for i := 0; i < 2; i++ {
		if res := execs["probe__ping"](context.Background(), []byte(`{}`)); res.Failed || res.Content != "pong" {
			t.Fatal(i, res)
		}
	}
}
