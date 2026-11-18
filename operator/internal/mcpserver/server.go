// Package mcpserver serves MCP tools over stateless JSON-RPC POSTs and
// authenticates Kubernetes ServiceAccount callers for the harness's servers.
package mcpserver

import (
	"encoding/json"
	"net/http"
	"strings"
)

type Server struct {
	Name, Title  string
	Instructions string
	MaxBody      int64
	Tools        []map[string]any
	// Call returns a tool result; an error becomes a JSON-RPC error.
	Call func(name string, args json.RawMessage) (any, error)
}

func (s Server) Serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var request struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, s.MaxBody)).Decode(&request) != nil || request.JSONRPC != "2.0" {
		http.Error(w, "invalid JSON-RPC request", http.StatusBadRequest)
		return
	}
	if len(request.ID) == 0 || strings.HasPrefix(request.Method, "notifications/") {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	response := map[string]any{"jsonrpc": "2.0", "id": request.ID}
	switch request.Method {
	case "initialize":
		response["result"] = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": s.Name, "title": s.Title, "version": "1"}, "instructions": s.Instructions}
	case "ping":
		response["result"] = map[string]any{}
	case "tools/list":
		response["result"] = map[string]any{"tools": s.Tools}
	case "tools/call":
		var call struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(request.Params, &call) != nil {
			response["error"] = map[string]any{"code": -32602, "message": "invalid tool call"}
		} else if result, err := s.Call(call.Name, call.Arguments); err != nil {
			response["error"] = map[string]any{"code": -32602, "message": err.Error()}
		} else {
			response["result"] = result
		}
	default:
		response["error"] = map[string]any{"code": -32601, "message": "method not found"}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func Tool(name, description string, properties map[string]any, required ...string) map[string]any {
	schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	return map[string]any{"name": name, "description": description, "inputSchema": schema}
}

// Text is a tool result: a string as is, anything else as JSON.
func Text(value any, failed bool) map[string]any {
	text, ok := value.(string)
	if !ok {
		data, _ := json.Marshal(value)
		text = string(data)
	}
	return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": failed}
}
