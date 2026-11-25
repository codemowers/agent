//go:build eval

package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/codemowers/agent/operator/internal/loop"
	kyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

// Real inference with local files only. No build or deployment tool is exposed.
func TestModelUsesRuntimeAdmissionReference(t *testing.T) {
	url, model, key := os.Getenv("MODEL_URL"), os.Getenv("MODEL_NAME"), os.Getenv("AGENT_MODEL_API_KEY")
	if url == "" || model == "" || key == "" {
		t.Skip("set MODEL_URL, MODEL_NAME and AGENT_MODEL_API_KEY for real-model evaluation")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	endpoints, discovery := discoveryFixture()
	if platformURL := os.Getenv("EVAL_PLATFORM_MCP_URL"); platformURL != "" {
		endpoints = []loop.Endpoint{{Name: "cluster", URL: platformURL, TokenEnv: "EVAL_PLATFORM_TOKEN"}, {Name: "guidance", URL: os.Getenv("EVAL_ENGINEERING_MCP_URL")}}
		discovery = map[string]loop.Executor{}
		for _, endpoint := range endpoints {
			_, functions, _, close, err := loop.ConnectMCP(ctx, endpoint)
			if err != nil {
				t.Fatal(err)
			}
			defer close()
			for name, function := range functions {
				discovery[name] = function
			}
		}
	}
	// These are the same source requirements that startup supplies, without
	// contacting a real cluster or granting model tools cluster credentials.
	reference, err := platformReference(ctx, "demo", endpoints, discovery)
	if err != nil {
		t.Fatal(err)
	}
	reference += "\nPod policy: ordinary services must declare runAsNonRoot: true; the platform fills UID/GID 65534. Install binaries outside /root."
	dir := t.TempDir()
	tools, execs := loop.LocalTools(dir)
	var localTools []loop.Tool
	for _, tool := range tools {
		if tool.Name == "bash" {
			delete(execs, tool.Name)
			continue
		}
		localTools = append(localTools, tool)
		execute := execs[tool.Name]
		execs[tool.Name] = func(ctx context.Context, raw json.RawMessage) loop.ToolResult {
			var args struct{ Path string }
			if err := json.Unmarshal(raw, &args); err != nil || filepath.IsAbs(args.Path) || strings.HasPrefix(filepath.Clean(args.Path), "..") {
				return loop.ToolResult{Failed: true, Content: "Use a relative path inside the workspace"}
			}
			return execute(ctx, raw)
		}
	}
	tools = localTools
	objective := "Prepare Kubernetes YAML and a Dockerfile for an existing static Go HTTP server with a persistent SQLite database at /data/pastebin.db. The server binary is supplied as ./server. Use image name pastebin. Write the files in this workspace; do not implement application code or actually build or deploy anything."
	l := loop.Loop{Client: &loop.MessagesClient{BaseURL: url, APIKey: key}, Session: &loop.Session{}, MaxCalls: 12, Tools: execs, Request: loop.Request{Model: model, MaxTokens: 4096, Stream: true, Tools: tools, System: []loop.Block{loop.Text(loop.SystemPrompt(loop.Identity{Agent: "test", Namespace: "agents", Task: "policy-eval", Objective: objective})), loop.Text(reference)}}}
	if _, err := l.Run(ctx, []loop.Block{loop.Text(objective)}); err != nil {
		t.Fatal(err)
	}
	foundStatefulSet, foundStorage, foundDockerfile := false, false, false
	err = filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if entry.Name() == "Dockerfile" {
			foundDockerfile = true
			var instructions []string
			for _, line := range strings.Split(string(data), "\n") {
				if !strings.HasPrefix(strings.TrimSpace(line), "#") {
					instructions = append(instructions, line)
				}
			}
			code := strings.Join(instructions, "\n")
			if strings.Contains(code, "ca-certificates") || strings.Contains(code, "/root") || strings.Contains(code, ":latest") {
				t.Errorf("Dockerfile ignored platform requirements:\n%s", data)
			}
		}
		if !strings.HasSuffix(path, ".yaml") && !strings.HasSuffix(path, ".yml") {
			return nil
		}
		decoder := kyaml.NewYAMLOrJSONDecoder(strings.NewReader(string(data)), 4096)
		for {
			var object map[string]any
			if err := decoder.Decode(&object); err == io.EOF {
				break
			} else if err != nil {
				return err
			}
			if object["kind"] == "StatefulSet" {
				foundStatefulSet = true
			}
			encoded, _ := yaml.Marshal(object)
			if object["kind"] == "Deployment" && strings.Contains(string(encoded), "persistentVolumeClaim:") {
				t.Error("persistent PVC attached to a Deployment")
			}
			if object["kind"] == "StatefulSet" && !strings.Contains(string(encoded), "runAsNonRoot: true") {
				t.Error("StatefulSet omitted non-root identity")
			}
			if strings.Contains(string(encoded), "storageClassName: sqlite") {
				foundStorage = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !foundStatefulSet || !foundStorage || !foundDockerfile {
		t.Fatalf("platform requirements missing: StatefulSet=%t explicit sqlite storage=%t Dockerfile=%t", foundStatefulSet, foundStorage, foundDockerfile)
	}
}
