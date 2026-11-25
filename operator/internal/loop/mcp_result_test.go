package loop

import (
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestResultContentDropsRepeatedTextAndBoundsSize(t *testing.T) {
	res := &mcp.CallToolResult{StructuredContent: map[string]any{"ready": true}, Content: []mcp.Content{&mcp.TextContent{Text: `{"ready": true}`}, &mcp.TextContent{Text: "warning: no ingress domain"}}}
	if got := resultContent(res); got != "{\"ready\":true}\nwarning: no ingress domain" {
		t.Fatal(got)
	}
	big := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("x", toolOutputLimit+10)}}}
	if got := resultContent(big); len(got) > toolOutputLimit+64 || !strings.Contains(got, "[truncated") {
		t.Fatal(len(got))
	}
}
