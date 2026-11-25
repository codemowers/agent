package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	"github.com/codemowers/agent/operator/internal/buildrun"
	"github.com/codemowers/agent/operator/internal/loop"
	"github.com/codemowers/agent/operator/internal/turnstream"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const buildToolName = "builder__skaffold_run"

var buildToolDef = loop.Tool{Name: buildToolName,
	Description: "Build and deploy a Skaffold project in this checkout. The build service supplies the builder (cluster Kaniko), registry, credentials and deploy namespace: write only build.artifacts (image names, Dockerfiles), manifests and deploy. Compile, manifest and rollout errors come back to fix; infrastructure failures are terminal: stop and report the exact error.",
	InputSchema: map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
		"dir":     map[string]any{"type": "string", "description": "Directory containing skaffold.yaml, relative to the checkout; defaults to it."},
		"profile": map[string]any{"type": "string"}}}}

// buildTool sends the checkout to the build service and streams its output
// into the live Build view and the worker log.
func buildTool(repo string, stream *turnstream.Stream, logEvent func(any), recorded func(*agentsv1alpha1.TaskBuild)) loop.Executor {
	return func(ctx context.Context, raw json.RawMessage) loop.ToolResult {
		var args struct{ Dir, Profile string }
		if err := json.Unmarshal(raw, &args); err != nil {
			return loop.ToolResult{Content: err.Error(), Failed: true}
		}
		token, err := os.ReadFile(filepath.Join(agentsv1alpha1.WorkerTokenDir, agentsv1alpha1.BuilderTokenPath))
		if err != nil {
			return loop.ToolResult{Content: "build service token unavailable: " + err.Error(), Failed: true, Blocked: true}
		}
		body, writer := io.Pipe()
		go func() { writer.CloseWithError(buildrun.Pack(repo, writer)) }()
		query := url.Values{"dir": {args.Dir}, "profile": {args.Profile}}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, os.Getenv("AGENT_BUILDER_URL")+"/v1/builds?"+query.Encode(), body)
		if err != nil {
			return loop.ToolResult{Content: err.Error(), Failed: true}
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
		req.Header.Set("Content-Type", "application/gzip")
		stream.Update(func(s *turnstream.Snapshot) { s.Build, s.BuildState = nil, "running" })
		res, err := (&http.Client{Timeout: 50 * time.Minute}).Do(req)
		if err != nil {
			return loop.ToolResult{Content: "build service unavailable: " + err.Error(), Failed: true, Blocked: true}
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			text, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
			return loop.ToolResult{Content: fmt.Sprintf("build service returned HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(text))), Failed: true, Blocked: true}
		}
		var result *buildrun.Result
		scanner := bufio.NewScanner(res.Body)
		scanner.Buffer(make([]byte, 64<<10), 4<<20)
		for scanner.Scan() {
			var event struct {
				Type   string           `json:"type"`
				Text   string           `json:"text"`
				Result *buildrun.Result `json:"result"`
			}
			if json.Unmarshal(scanner.Bytes(), &event) != nil {
				continue
			}
			switch event.Type {
			case "build":
				stream.Update(func(s *turnstream.Snapshot) { s.Build = append(s.Build, event.Text) })
				logEvent(map[string]any{"type": "build", "text": event.Text})
			case "result":
				result = event.Result
			}
		}
		if result == nil {
			return loop.ToolResult{Content: "build service ended without a result", Failed: true, Blocked: true}
		}
		stream.Update(func(s *turnstream.Snapshot) { s.BuildState = result.State })
		build := &agentsv1alpha1.TaskBuild{State: result.State, Error: clip(result.Error, 2000), CompletedAt: metav1.NewTime(result.CompletedAt)}
		for _, image := range result.Images {
			build.Images = append(build.Images, agentsv1alpha1.BuiltImage{Name: image.Name, Tag: image.Tag})
		}
		recorded(build)
		content, _ := json.Marshal(result)
		return loop.ToolResult{Content: string(content), Summary: result.Error, Failed: result.State != "succeeded", Blocked: result.State == "blocked"}
	}
}
