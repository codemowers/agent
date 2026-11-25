package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/codemowers/agent/operator/internal/loop"
)

func discoveryFixture() ([]loop.Endpoint, map[string]loop.Executor) {
	endpoints := []loop.Endpoint{{Name: "cluster"}, {Name: "guidance"}}
	execs := map[string]loop.Executor{}
	for _, method := range []string{"get_cluster_identity", "describe_namespace_readiness", "list_storage_classes"} {
		execs[loop.ToolName("cluster", method)] = func(context.Context, json.RawMessage) loop.ToolResult {
			return loop.ToolResult{Content: `{"status":"ok"}`}
		}
	}
	execs[loop.ToolName("cluster", "describe_namespace_readiness")] = func(context.Context, json.RawMessage) loop.ToolResult {
		return loop.ToolResult{Content: `{"status":"ok","namespaces":[{"namespace":"demo"}]}`}
	}
	execs[loop.ToolName("cluster", "list_storage_classes")] = func(context.Context, json.RawMessage) loop.ToolResult {
		return loop.ToolResult{Content: `{"storageClasses":[{"name":"sqlite","description":"Retained persistent SQLite data"}]}`}
	}
	execs[loop.ToolName("cluster", "list_admission_policies")] = func(_ context.Context, raw json.RawMessage) loop.ToolResult {
		var args struct{ Resource string }
		_ = json.Unmarshal(raw, &args)
		return loop.ToolResult{Content: "Requirements for " + args.Resource + ": PVCs must set storageClassName; persistent SQLite uses a single-replica StatefulSet."}
	}
	execs[loop.ToolName("guidance", "get_engineering_advisory")] = func(context.Context, json.RawMessage) loop.ToolResult {
		return loop.ToolResult{Content: "Pin images. Do not install CA certificates; the platform mounts trust bundles."}
	}
	return endpoints, execs
}

func TestPlatformReferenceIncludesLiveRequirementsBeforeModelUse(t *testing.T) {
	endpoints, execs := discoveryFixture()
	var namespaces []string
	execs[loop.ToolName("cluster", "describe_namespace_readiness")] = func(_ context.Context, raw json.RawMessage) loop.ToolResult {
		var args struct{ Namespaces []string }
		if err := json.Unmarshal(raw, &args); err != nil {
			t.Fatal(err)
		}
		namespaces = args.Namespaces
		return loop.ToolResult{Content: `{"status":"ok","degraded":[],"withheld":[],"namespaces":[{"namespace":"demo"}]}`}
	}
	text, err := platformReference(context.Background(), "demo", endpoints, execs)
	if err != nil {
		t.Fatal(err)
	}
	if len(namespaces) != 1 || namespaces[0] != "demo" || !strings.Contains(text, "storageClassName") || !strings.Contains(text, "StatefulSet") || !strings.Contains(text, "Do not install CA certificates") || !strings.Contains(text, "not independent task authorization") {
		t.Fatalf("missing scoped requirements: %s", text)
	}
}

func TestPlatformDiscoveryFailsClosedOnUnavailableOrIncompleteRequirements(t *testing.T) {
	for _, content := range []loop.ToolResult{
		{Failed: true, Content: "Forbidden: cannot read namespace readiness"},
		{Content: `{"status":"degraded","degraded":[{"message":"inventory unavailable"}]}`},
		{Content: "{\"status\":\"degraded\",\"degraded\":[{\"message\":\"inventory unavailable\"}]}\nHuman-readable summary"},
		{Content: `{"status":"ok","withheld":["namespace policies"]}`},
		{Content: "partial catalogue\n[truncated: narrow the query]"},
		{Content: ""},
	} {
		endpoints, execs := discoveryFixture()
		execs[loop.ToolName("cluster", "describe_namespace_readiness")] = func(context.Context, json.RawMessage) loop.ToolResult { return content }
		if _, err := platformReference(context.Background(), "demo", endpoints, execs); err == nil {
			t.Fatalf("accepted incomplete discovery: %+v", content)
		}
	}
	if _, err := platformReference(context.Background(), "demo", nil, nil); err == nil {
		t.Fatal("deployment namespace accepted without platform MCP")
	}
	if text, err := platformReference(context.Background(), "", nil, nil); err != nil || text != "" {
		t.Fatalf("non-deploying Agent requires platform discovery: %q %v", text, err)
	}
}

func TestDiscoveryErrorDoesNotExposeToolResponseBody(t *testing.T) {
	endpoints, execs := discoveryFixture()
	execs[loop.ToolName("cluster", "describe_namespace_readiness")] = func(context.Context, json.RawMessage) loop.ToolResult {
		return loop.ToolResult{Failed: true, Content: `{"error":{"message":"Forbidden: namespace readiness denied"},"debug":"unrelated private response body"}`}
	}
	_, err := platformReference(context.Background(), "demo", endpoints, execs)
	if err == nil || !strings.Contains(err.Error(), "Forbidden: namespace readiness denied") || strings.Contains(err.Error(), "private response body") {
		t.Fatalf("unsafe discovery failure: %v", err)
	}
}
