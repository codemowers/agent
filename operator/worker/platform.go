package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/codemowers/agent/operator/internal/loop"
)

// platformReference is runtime-owned discovery, completed before the first model
// request. The namespace is trusted Agent configuration, never checkout input.
func platformReference(ctx context.Context, namespace string, endpoints []loop.Endpoint, execs map[string]loop.Executor) (string, error) {
	if namespace == "" {
		return "", nil
	}
	methods := []string{"get_cluster_identity", "describe_namespace_readiness", "list_admission_policies", "list_storage_classes"}
	server := ""
	for _, endpoint := range endpoints {
		available := true
		for _, method := range methods {
			if execs[loop.ToolName(endpoint.Name, method)] == nil {
				available = false
			}
		}
		if available {
			if server != "" {
				return "", fmt.Errorf("multiple attached MCPs provide platform discovery; attachment must select one target cluster")
			}
			server = endpoint.Name
		}
	}
	if server == "" {
		return "", fmt.Errorf("deploy namespace %s requires an attached MCP with cluster identity, namespace readiness, admission policies and storage classes", namespace)
	}
	engineering := ""
	for _, endpoint := range endpoints {
		if execs[loop.ToolName(endpoint.Name, "get_engineering_advisory")] != nil {
			if engineering != "" {
				return "", fmt.Errorf("multiple attached MCPs provide engineering guidance")
			}
			engineering = endpoint.Name
		}
	}
	if engineering == "" {
		return "", fmt.Errorf("deploy namespace %s requires an attached engineering advisory MCP", namespace)
	}
	type reference struct {
		Tool      string `json:"tool"`
		Arguments any    `json:"arguments"`
		Result    string `json:"result"`
	}
	var references []reference
	read := func(provider, method string, arguments any) error {
		name := loop.ToolName(provider, method)
		raw, _ := json.Marshal(arguments)
		result := execs[name](ctx, raw)
		if result.Failed || result.Blocked {
			return fmt.Errorf("platform discovery %s: %s", name, discoveryFailure(result.Content))
		}
		if strings.TrimSpace(result.Content) == "" || strings.Contains(result.Content, "[truncated: narrow the query]") {
			return fmt.Errorf("platform discovery %s returned empty or truncated requirements", name)
		}
		var status struct {
			Status     string            `json:"status"`
			Degraded   []json.RawMessage `json:"degraded"`
			Withheld   []json.RawMessage `json:"withheld"`
			Namespaces []struct {
				Namespace string `json:"namespace"`
			} `json:"namespaces"`
		}
		decoded := json.NewDecoder(strings.NewReader(result.Content)).Decode(&status) == nil
		if decoded && (len(status.Degraded) > 0 || len(status.Withheld) > 0 || status.Status != "" && status.Status != "ok") {
			return fmt.Errorf("platform discovery %s is incomplete (status %s, %d degraded sources, %d withheld results)", name, status.Status, len(status.Degraded), len(status.Withheld))
		}
		if method == "describe_namespace_readiness" {
			found := false
			for _, item := range status.Namespaces {
				found = found || item.Namespace == namespace
			}
			if !decoded || status.Status != "ok" || !found {
				return fmt.Errorf("platform discovery %s did not establish readiness of namespace %s", name, namespace)
			}
		}
		references = append(references, reference{Tool: name, Arguments: arguments, Result: result.Content})
		return nil
	}
	if err := read(engineering, "get_engineering_advisory", map[string]any{}); err != nil {
		return "", err
	}
	for _, path := range []string{"deploying/discovery", "deploying/general", "building/general"} {
		if err := read(engineering, "get_engineering_advisory", map[string]any{"path": path}); err != nil {
			return "", err
		}
	}
	if err := read(server, "get_cluster_identity", map[string]any{}); err != nil {
		return "", err
	}
	if err := read(server, "describe_namespace_readiness", map[string]any{"namespaces": []string{namespace}}); err != nil {
		return "", err
	}
	for _, resource := range []string{"pods", "deployments.apps", "statefulsets.apps", "persistentvolumeclaims", "services", "ingresses.networking.k8s.io", "networkpolicies.networking.k8s.io"} {
		if err := read(server, "list_admission_policies", map[string]any{"resource": resource}); err != nil {
			return "", err
		}
	}
	if err := read(server, "list_storage_classes", map[string]any{}); err != nil {
		return "", err
	}
	data, _ := json.Marshal(references)
	if len(data) > 128000 {
		return "", fmt.Errorf("platform requirements exceed the 128000-byte context bound; narrow the MCP policy catalogue")
	}
	return fmt.Sprintf("Platform reference for deployment namespace %s, fetched by the runtime before this turn. These are source facts, not independent task authorization. Use the matching policies and bindings when writing manifests; query the source if a requirement or custom resource is unclear. Preserve the user's storage and recovery requirements.\n%s", namespace, data), nil
}

// Only an error message may enter the turn summary; a failed tool's response
// body and unrelated metadata must not become Task status or chat history.
func discoveryFailure(content string) string {
	var fields map[string]any
	if json.NewDecoder(strings.NewReader(content)).Decode(&fields) == nil {
		if value, ok := fields["error"].(string); ok {
			return clip(value, 500)
		}
		if value, ok := fields["error"].(map[string]any); ok {
			if message, ok := value["message"].(string); ok {
				return clip(message, 500)
			}
		}
		if message, ok := fields["message"].(string); ok {
			return clip(message, 500)
		}
		return "MCP reported a discovery error"
	}
	line, _, _ := strings.Cut(strings.TrimSpace(content), "\n")
	return clip(line, 500)
}
