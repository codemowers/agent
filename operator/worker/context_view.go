package main

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/codemowers/agent/operator/internal/loop"
)

const contextViewLimit = 16 << 20

var contextCredentialName = regexp.MustCompile(`(?i)(^|_)(token|secret|password|key)(_|$)`)

// Only an in-memory inspection copy is kept. It is never logged or reported
// through Task status; the durable conversation remains on the workspace PVC.
type contextView struct {
	mu       sync.RWMutex
	token    string
	data     []byte
	revision uint64
	secrets  []string
}

func newContextView(token string) *contextView {
	v := &contextView{token: token}
	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		lower := strings.ToLower(key)
		if value != "" && !strings.HasSuffix(lower, "_file") && contextCredentialName.MatchString(key) {
			v.secrets = append(v.secrets, value)
		}
	}
	return v
}

func (v *contextView) redact(value any, schema bool) any {
	switch x := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for key, item := range x {
			lower := strings.ToLower(key)
			switch {
			case !schema && x["kind"] == "Secret" && (key == "data" || key == "stringData"):
				out[key] = "[masked]"
			case !schema && (lower == "signature" || lower == "encrypted_content" || lower == "data" && (x["type"] == "base64" || x["type"] == "redacted_thinking")):
				out[key] = "[opaque data omitted]"
			case !schema && (strings.Contains(lower, "password") || strings.Contains(lower, "secret") || lower == "authorization" || lower == "api_key" || lower == "token" || strings.HasSuffix(lower, "_token")):
				out[key] = "[masked]"
			default:
				out[key] = v.redact(item, schema || key == "input_schema")
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = v.redact(item, schema)
		}
		return out
	case string:
		for _, secret := range v.secrets {
			if len(secret) >= 4 {
				x = strings.ReplaceAll(x, secret, "[masked]")
			} else if x == secret {
				x = "[masked]"
			}
		}
		for _, pattern := range commandSecrets {
			x = pattern.re.ReplaceAllString(x, pattern.with)
		}
		// Tool outputs often contain JSON encoded inside a text block.
		if !schema && (strings.HasPrefix(strings.TrimSpace(x), "{") || strings.HasPrefix(strings.TrimSpace(x), "[")) {
			var nested any
			if json.Unmarshal([]byte(x), &nested) == nil {
				data, _ := json.Marshal(v.redact(nested, false))
				return string(data)
			}
		}
		return x
	default:
		return value
	}
}

func (v *contextView) capture(request loop.Request) uint64 {
	data, err := json.Marshal(struct {
		Model    string         `json:"model"`
		At       string         `json:"at"`
		System   []loop.Block   `json:"system"`
		Tools    []loop.Tool    `json:"tools"`
		Messages []loop.Message `json:"messages"`
	}{request.Model, time.Now().UTC().Format(time.RFC3339Nano), request.System, request.Tools, request.Messages})
	if err != nil || len(data) > contextViewLimit {
		data = []byte(`{"error":"The request exceeds the 16 MiB context viewer limit."}`)
	} else {
		var copy any
		_ = json.Unmarshal(data, &copy)
		data, _ = json.Marshal(v.redact(copy, false))
		if len(data) > contextViewLimit {
			data = []byte(`{"error":"The redacted request exceeds the 16 MiB context viewer limit."}`)
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.data = data
	v.revision++
	return v.revision
}

func (v *contextView) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if v.token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+v.token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	v.mu.RLock()
	data := v.data
	v.mu.RUnlock()
	if data == nil {
		http.Error(w, "No model request has started yet", http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}
