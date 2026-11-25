package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/codemowers/agent/operator/internal/processes"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	"github.com/codemowers/agent/operator/internal/buildrun"
	"github.com/codemowers/agent/operator/internal/loop"
	"github.com/codemowers/agent/operator/internal/turnstream"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func main() {
	if len(os.Args) > 2 && os.Args[1] == "git-credential" {
		if err := gitCredential(os.Args[2]); err != nil {
			os.Exit(1)
		}
		return
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	go processes.Reap(ctx)
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func required(key string) (string, error) {
	value := os.Getenv(key)
	if value == "" {
		return "", fmt.Errorf("%s is required", key)
	}
	return value, nil
}
func run(ctx context.Context) error {
	for _, key := range []string{"TASK_NAME", "TASK_NAMESPACE", "TASK_UID", "AGENT_NAME", "AGENT_MODEL", "AGENT_MODEL_API_KEY", "AGENT_LIVE_TOKEN", "AGENT_OPERATOR_MCP_URL", "AGENT_OPERATOR_MCP_TOKEN_FILE"} {
		if _, err := required(key); err != nil {
			return err
		}
	}
	started := metav1.Now()
	stream := turnstream.New(os.Getenv("AGENT_LIVE_TOKEN"))
	contextView := newContextView(os.Getenv("AGENT_LIVE_TOKEN"))
	registry := prometheus.NewRegistry()
	tokens := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "agent_worker_tokens_total", Help: "Tokens used by this worker turn."}, []string{"model", "kind"})
	duration := prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "agent_worker_turn_duration_seconds", Help: "Duration of worker turns.", Buckets: prometheus.DefBuckets}, []string{"model", "outcome"})
	registry.MustRegister(tokens, duration)
	mux := http.NewServeMux()
	mux.Handle("GET /live", stream)
	mux.Handle("GET /context", contextView)
	mux.Handle("GET /metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	server := &http.Server{Addr: ":9464", Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := server.ListenAndServe(); err != http.ErrServerClosed {
			fmt.Fprintln(os.Stderr, err)
		}
	}()
	defer server.Close()
	var logMu sync.Mutex
	logEvent := func(event any) {
		data, _ := json.Marshal(event)
		var record map[string]any
		_ = json.Unmarshal(data, &record)
		record["task_uid"] = os.Getenv("TASK_UID")
		record["turn_id"] = os.Getenv("AGENT_WORKER_POD_UID")
		record["at"] = time.Now().UTC().Format(time.RFC3339Nano)
		logMu.Lock()
		defer logMu.Unlock()
		_ = json.NewEncoder(os.Stdout).Encode(record)
	}
	root := "/workspace"
	repo, err := workspace(ctx, root, os.Getenv("TASK_NAME"))
	if err != nil {
		return finish(ctx, started, loop.Result{}, nil, "failed", err, logEvent)
	}
	if err := buildrun.PrepareShellKube(os.Getenv("HOME")); err != nil {
		return finish(ctx, started, loop.Result{}, nil, "blocked", err, logEvent)
	}
	if err := writeSkaffoldEnv(repo); err != nil {
		return finish(ctx, started, loop.Result{}, nil, "blocked", err, logEvent)
	}
	session, err := loop.OpenSession(filepath.Join(root, "session.jsonl"))
	if err != nil {
		return finish(ctx, started, loop.Result{}, nil, "failed", err, logEvent)
	}
	if session.Truncated > 0 {
		logEvent(map[string]any{"type": "system", "text": fmt.Sprintf("Discarded a %d-byte partial session write left by an interrupted worker", session.Truncated)})
	}
	tools, execs := loop.LocalTools(repo)
	var endpoints []loop.Endpoint
	if err := json.Unmarshal([]byte(os.Getenv("AGENT_MCP_ENDPOINTS")), &endpoints); err != nil {
		return err
	}
	var states []agentsv1alpha1.MCPEndpointStatus
	var lastBuild *agentsv1alpha1.TaskBuild
	for _, e := range endpoints {
		timeout, cancel := context.WithTimeout(ctx, 30*time.Second)
		defs, funcs, state, close, err := loop.ConnectMCP(timeout, e)
		cancel()
		if err != nil {
			states = append(states, agentsv1alpha1.MCPEndpointStatus{Name: e.Name, State: "unavailable", Detail: "Connection failed"})
			if e.Name == "agent_operator" {
				return finish(ctx, started, loop.Result{}, nil, "blocked", fmt.Errorf("required MCP %s unavailable: %w", e.Name, err), logEvent)
			}
			continue
		}
		defer close()
		if len(state.Title) > 64 {
			state.Title = state.Title[:64]
		}
		if len(state.Tools) > 64 {
			state.Tools = state.Tools[:64]
		}
		states = append(states, agentsv1alpha1.MCPEndpointStatus{Name: e.Name, State: state.State, Title: state.Title, Tools: state.Tools})
		tools = append(tools, defs...)
		for name, fn := range funcs {
			if _, exists := execs[name]; exists {
				return fmt.Errorf("tool name collision: %s", name)
			}
			execs[name] = fn
		}
	}
	tools = append(tools, buildToolDef)
	execs[buildToolName] = buildTool(repo, stream, logEvent, func(b *agentsv1alpha1.TaskBuild) { lastBuild = b })
	pull := func(ctx context.Context) ([]loop.Block, error) {
		var response struct {
			Pending []agentsv1alpha1.TaskInput `json:"pending"`
			Wakes   []agentsv1alpha1.TaskWake  `json:"wakes"`
		}
		call := func(args any) error {
			return loop.RuntimeCall(ctx, os.Getenv("AGENT_OPERATOR_MCP_URL"), os.Getenv("AGENT_OPERATOR_MCP_TOKEN_FILE"), "take_inputs", args, &response)
		}
		if err := call(map[string]any{"mcpServers": states}); err != nil {
			return nil, err
		}
		var acks []string
		var wakes []agentsv1alpha1.TaskWake
		for _, p := range response.Pending {
			receipt := os.Getenv("TASK_UID") + ":" + p.ID
			if !session.Seen[receipt] {
				if err := session.Append(loop.Message{Role: "user", Content: []loop.Block{loop.Text(p.Actor + ":\n" + p.Text)}, Receipts: []string{receipt}}); err != nil {
					return nil, err
				}
				stream.Update(func(s *turnstream.Snapshot) {
					s.Items = append(s.Items, turnstream.Activity{ID: p.ID, Type: "user", Name: p.Actor, Text: p.Text})
				})
				logEvent(map[string]any{"type": "user", "actor": p.Actor, "text": p.Text, "input_id": p.ID})
			}
			acks = append(acks, p.ID)
		}
		for _, w := range response.Wakes {
			receipt := os.Getenv("TASK_UID") + ":" + w.Key + ":" + w.At.Format(time.RFC3339Nano)
			if !session.Seen[receipt] {
				text := fmt.Sprintf("%s changed at %s (source %s). Read the latest activity at its source and respond there.", w.Key, w.At.Format(time.RFC3339Nano), w.Source)
				if err := session.Append(loop.Message{Role: "user", Content: []loop.Block{loop.Text(text)}, Receipts: []string{receipt}}); err != nil {
					return nil, err
				}
				stream.Update(func(s *turnstream.Snapshot) { s.Items = append(s.Items, turnstream.Activity{Type: "wake", Text: text}) })
				logEvent(map[string]any{"type": "wake", "text": text})
			}
			wakes = append(wakes, w)
		}
		if len(acks) > 0 || len(wakes) > 0 {
			if err := call(map[string]any{"acknowledge": acks, "wakes": wakes}); err != nil {
				return nil, err
			}
		}
		// Messages are already durable in the session; Run reads the same session.
		return nil, nil
	}
	if _, err := pull(ctx); err != nil {
		return finish(ctx, started, loop.Result{}, lastBuild, "failed", err, logEvent)
	}
	stream.Update(func(s *turnstream.Snapshot) { s.Activity = "discovering" })
	platformCtx, cancelDiscovery := context.WithTimeout(ctx, 2*time.Minute)
	platform, err := platformReference(platformCtx, os.Getenv("SKAFFOLD_NAMESPACE"), endpoints, execs)
	cancelDiscovery()
	if err != nil {
		return finish(ctx, started, loop.Result{}, lastBuild, "blocked", err, logEvent)
	}
	client := &loop.MessagesClient{BaseURL: os.Getenv("AGENT_MODEL_BASE_URL"), APIKey: os.Getenv("AGENT_MODEL_API_KEY"), Delta: func(kind, text string) { stream.Delta(kind, text) }, BlockStart: func(b loop.Block) {
		if b["type"] == "tool_use" {
			id, _ := b["id"].(string)
			name, _ := b["name"].(string)
			args := ""
			if input, ok := b["input"].(map[string]any); ok && len(input) > 0 {
				masked := loop.Mask(input)
				if name == "bash" {
					masked = redactCommand(masked)
				}
				data, _ := json.Marshal(boundedArgs(masked))
				args = string(data)
			}
			stream.Tool(id, name, args, "queued")
		}
	}, BlockUpdate: func(b loop.Block, err error) {
		if b["type"] != "tool_use" {
			return
		}
		id, _ := b["id"].(string)
		name, _ := b["name"].(string)
		args, state := any(b["input"]), "queued"
		if err != nil {
			args, state = map[string]any{"error": err.Error()}, "failed"
		}
		args = loop.Mask(args)
		if name == "bash" && err == nil {
			args = redactCommand(args)
		}
		data, _ := json.Marshal(boundedArgs(args))
		stream.Tool(id, name, string(data), state)
	}}

	// Model metadata is the hard capacity; selections only tune the earlier
	// compaction threshold. Never let an override exceed available capacity.
	baseURL := os.Getenv("AGENT_MODEL_BASE_URL")
	maxContext := loop.ModelContext(ctx, baseURL, os.Getenv("AGENT_MODEL"), os.Getenv("AGENT_MODEL_API_KEY"))
	if maxContext <= 0 {
		logEvent(map[string]any{"type": "system", "text": "Model context capacity unavailable; using the configured or fallback compaction threshold"})
	}
	limit := int64(64000)
	if loop.HostedAPI(baseURL) {
		limit = 200000
	}
	if maxContext > 0 {
		limit = maxContext * 6 / 10
	}
	for _, key := range []string{"AGENT_CONTEXT_TOKENS", "AGENT_MODEL_CONTEXT_TOKENS"} {
		if n, err := strconv.ParseInt(os.Getenv(key), 10, 64); err == nil && n > 0 {
			limit = n
		}
	}
	outputConfig, templateKwargs, err := loop.ModelOptions(os.Getenv("AGENT_MODEL_EFFORT"), os.Getenv("AGENT_MODEL_TEMPLATE_KWARGS"))
	if err != nil {
		return finish(ctx, started, loop.Result{}, nil, "blocked", err, logEvent)
	}
	maxOutput := 32768
	if n, err := strconv.Atoi(os.Getenv("AGENT_MAX_OUTPUT_TOKENS")); err == nil && n > 0 {
		maxOutput = n
	}
	if maxContext > 0 {
		maxOutput = min(maxOutput, int(maxContext/4))
		limit = min(limit, maxContext-int64(maxOutput)-1024)
	}
	stream.Update(func(s *turnstream.Snapshot) {
		s.ContextLimit = limit
		s.ModelContext = maxContext
		s.Model = os.Getenv("AGENT_MODEL")
	})
	l := loop.Loop{Client: client, Session: session, ContextTokens: limit, Observe: func(result loop.Result) {
		metrics := turnMetrics(started, result)
		stream.Update(func(s *turnstream.Snapshot) { s.Metrics = metrics; s.Model = result.Model })
		logEvent(map[string]any{"type": "usage", "metrics": metrics, "model": result.Model})
	}, HostedAPI: loop.HostedAPI(os.Getenv("AGENT_MODEL_BASE_URL")), Request: loop.Request{Model: os.Getenv("AGENT_MODEL"), MaxTokens: maxOutput, OutputConfig: outputConfig, ChatTemplateKwargs: templateKwargs, Stream: true, System: []loop.Block{loop.Text(loop.SystemPrompt(loop.Identity{Agent: os.Getenv("AGENT_NAME"), Namespace: os.Getenv("TASK_NAMESPACE"), Task: os.Getenv("TASK_NAME"), Objective: os.Getenv("AGENT_TASK_OBJECTIVE"), Instructions: os.Getenv("AGENT_INSTRUCTIONS"), ResourcePrefix: os.Getenv("AGENT_RESOURCE_PREFIX")}))}, Tools: tools}, Tools: execs, Pull: pull, Emit: func(e loop.Event) {
		if e.Type == "activity" {
			stream.Update(func(s *turnstream.Snapshot) { s.Activity = e.State })
		}
		if e.Type == "compaction" {
			text := fmt.Sprintf("Session compacted · %d → %d context tokens", e.Before, e.After)
			stream.Update(func(s *turnstream.Snapshot) {
				s.Items = append(s.Items, turnstream.Activity{Type: "system", Text: text})
			})
		}
		if e.Type == "tool" {
			if e.Name == "bash" {
				e.Arguments = redactCommand(e.Arguments)
			}
			e.Arguments = boundedArgs(e.Arguments)
			args := ""
			if e.Arguments != nil {
				data, _ := json.Marshal(e.Arguments)
				args = string(data)
			}
			stream.Tool(e.ID, e.Name, args, e.State)
		}
		logEvent(e)
	}}
	l.Provider, l.ContextWindow = os.Getenv("AGENT_MODEL_PROVIDER"), maxContext
	l.ObserveContext = func(request loop.Request) {
		revision := contextView.capture(request)
		stream.Update(func(s *turnstream.Snapshot) { s.ContextRevision = revision })
	}
	l.ContextLimitChanged = func(value int64) {
		stream.Update(func(s *turnstream.Snapshot) { s.ContextLimit = value })
	}
	l.ObserveRequest = requestObserver(registry, tokens, logEvent)
	if err := prepareModelSwitch(ctx, &l); err != nil {
		return finish(ctx, started, loop.Result{}, lastBuild, "blocked", err, logEvent)
	}
	if platform != "" {
		l.Request.System = append(l.Request.System, loop.Text(platform))
	}
	result, err := l.Run(ctx, nil)
	failure := ""
	if result.Blocked {
		failure = "blocked"
	}
	if err != nil {
		failure = "failed"
		var apiErr *loop.APIError
		if errors.As(err, &apiErr) && apiErr.CreditsExhausted() {
			failure = "credits_exhausted"
		}
		if errors.Is(err, context.Canceled) {
			failure = "stopped"
		}
	}
	outcome := failure
	if outcome == "" {
		outcome = "succeeded"
	}
	duration.WithLabelValues(result.Model, outcome).Observe(time.Since(started.Time).Seconds())
	stream.Update(func(s *turnstream.Snapshot) {
		s.Done = true
		s.Activity = "finishing"
		s.Metrics = turnMetrics(started, result)
	})
	return finish(ctx, started, result, lastBuild, failure, err, logEvent)
}
func clip(s string, n int) string {
	if len(s) > n {
		s = s[:n]
	}
	return strings.ToValidUTF8(s, "")
}

// Keep live usage and the persisted turn result on the same definitions.
func turnMetrics(start metav1.Time, result loop.Result) *agentsv1alpha1.TurnMetrics {
	duration := time.Since(start.Time).Milliseconds()
	calls, compactions := int64(result.Calls), int64(result.Compactions)
	metrics := &agentsv1alpha1.TurnMetrics{Compactions: &compactions, ContextTokens: result.ContextTokens, DurationMs: &duration, APIDurationMs: &result.APIDurationMs, ModelCalls: &calls, InputTokens: &result.Usage.Input, OutputTokens: &result.Usage.Output, CacheReadTokens: &result.Usage.CacheRead, CacheWriteTokens: &result.Usage.CacheWrite}
	if value := result.ContextLimit; value > 0 {
		metrics.ContextLimit = &value
	}
	if value := result.ModelContext; value > 0 {
		metrics.ModelContext = &value
	}
	return metrics
}
func finish(ctx context.Context, start metav1.Time, result loop.Result, build *agentsv1alpha1.TaskBuild, failure string, turnErr error, logEvent func(any)) error {
	now := metav1.Now()
	if result.Model == "" {
		result.Model = os.Getenv("AGENT_MODEL")
	}
	summary := result.Text
	if turnErr != nil {
		summary += "\n" + turnErr.Error()
	}
	turn := agentsv1alpha1.TaskTurn{StartedAt: start, CompletedAt: &now, Model: result.Model, Summary: clip(summary, 8000), FailureReason: failure, Metrics: turnMetrics(start, result)}
	fallback := turn
	fallback.Summary = clip(turn.Summary, 2000)
	data, _ := json.Marshal(fallback)
	_ = os.WriteFile("/dev/termination-log", data, 0600)
	logEvent(map[string]any{"type": "result", "text": summary, "turn": turn, "build": build})
	reportCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	reportErr := loop.RuntimeCall(reportCtx, os.Getenv("AGENT_OPERATOR_MCP_URL"), os.Getenv("AGENT_OPERATOR_MCP_TOKEN_FILE"), "report_turn_result", map[string]any{"turn": turn, "build": build}, nil)
	if reportErr != nil {
		return fmt.Errorf("turn result not reported: %w", reportErr)
	}
	return turnErr
}

// writeSkaffoldEnv tells the model and local tooling which namespace builds
// deploy to; the build service ignores this file and decides everything else.
func writeSkaffoldEnv(repo string) error {
	path := filepath.Join(repo, "skaffold.env")
	if b, err := os.ReadFile(path); err == nil && !strings.HasPrefix(string(b), "# Written by the agent worker") {
		return nil
	}
	text := "# Written by the agent worker. builder__skaffold_run supplies the builder,\n# registry, credentials and namespaces; it does not read this file.\n"
	if namespace := os.Getenv("SKAFFOLD_NAMESPACE"); namespace != "" {
		text += "SKAFFOLD_NAMESPACE=" + namespace + "\n"
	}
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		return err
	}
	exclude := filepath.Join(repo, ".git", "info", "exclude")
	b, _ := os.ReadFile(exclude)
	if !strings.Contains(string(b), "/skaffold.env") {
		os.MkdirAll(filepath.Dir(exclude), 0755)
		return os.WriteFile(exclude, append(b, []byte("\n/skaffold.env\n")...), 0644)
	}
	return nil
}

// Shell commands are shown in the transcript without credential-shaped values.
var commandSecrets = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`(?i)(https?://)[^/\s@]+@`), "${1}[masked]@"},
	{regexp.MustCompile(`\b(gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|sk-[A-Za-z0-9_-]{20,})`), "[masked]"},
	{regexp.MustCompile(`(?i)(bearer\s+)[^\s'"]+`), "${1}[masked]"},
	// A value starting with $ is a reference or command substitution, not a secret.
	{regexp.MustCompile(`(?i)\b([A-Z0-9_]*(TOKEN|SECRET|PASSWORD|KEY)=)[^\s'"$][^\s'"]*`), "${1}[masked]"},
}

func redactCommand(args any) any {
	m, ok := args.(map[string]any)
	if !ok {
		return nil
	}
	cmd, _ := m["command"].(string)
	for _, s := range commandSecrets {
		cmd = s.re.ReplaceAllString(cmd, s.with)
	}
	return map[string]any{"command": cmd}
}

// File bodies are kept up to argBodyBytes for the dashboard's file viewer;
// commands, paths and other fields up to argFieldBytes.
const (
	argFieldBytes = 8 << 10
	argBodyBytes  = 32 << 10
)

var bodyFields = map[string]bool{"content": true, "old_str": true, "new_str": true, "old_string": true, "new_string": true}

// boundedArgs keeps tool arguments structured, bounding each string field,
// so logs and the live view carry valid JSON instead of a cut-off string.
func boundedArgs(args any) any {
	m, ok := args.(map[string]any)
	if !ok {
		return args
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		text, ok := v.(string)
		if !ok {
			out[k] = v
			continue
		}
		limit := argFieldBytes
		if bodyFields[k] {
			limit = argBodyBytes
		}
		if len(text) > limit {
			text = fmt.Sprintf("%s… [%d more bytes]", strings.ToValidUTF8(text[:limit], ""), len(text)-limit)
		}
		out[k] = text
	}
	return out
}
