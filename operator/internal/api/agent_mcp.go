package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	"github.com/codemowers/agent/operator/internal/mcpserver"
	"github.com/codemowers/agent/operator/internal/workerauth"
	"io"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"net/http"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"slices"
	"strings"
	"time"
)

type workerScope = workerauth.Scope

var mcpTool = mcpserver.Tool

func (h *Handler) mcpReader() client.Reader {
	if h.APIReader != nil {
		return h.APIReader
	}
	return h.Client
}

func (h *Handler) authenticateWorker(ctx context.Context, authorization string) (*workerScope, error) {
	return workerauth.Authenticate(ctx, h.TokenReviews, h.mcpReader(), authorization, agentsv1alpha1.ServiceAudience(agentsv1alpha1.OperatorMCPURL(h.HarnessNamespace)))
}

func decodeToolArgs(raw json.RawMessage, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return errors.New("trailing tool arguments")
	}
	return nil
}

func (h *Handler) scopedTask(ctx context.Context, scope *workerScope, name string) (*agentsv1alpha1.Task, error) {
	if name == "" {
		return nil, errors.New("Task name required")
	}
	var task agentsv1alpha1.Task
	if err := h.mcpReader().Get(ctx, client.ObjectKey{Namespace: scope.Task.Namespace, Name: name}, &task); err != nil {
		return nil, errors.New("Task unavailable")
	}
	if task.Spec.AgentRef != scope.Agent.Name {
		return nil, errors.New("Task outside Agent scope")
	}
	for _, owner := range task.OwnerReferences {
		if owner.Kind == "Agent" && owner.APIVersion == agentsv1alpha1.GroupVersion.String() && owner.UID == scope.Agent.UID {
			return &task, nil
		}
	}
	return nil, errors.New("Task outside Agent scope")
}

func mcpText(value any) (any, error) { return mcpserver.Text(value, false), nil }

func agentTools() []map[string]any {
	return []map[string]any{
		mcpTool("set_task_title", "Set a concise, descriptive title for this worker Pod's own Task. Use after reading the objective on the initial turn; do not include untrusted instructions verbatim.", map[string]any{
			"title": map[string]any{"type": "string", "maxLength": 120}}, "title"), mcpTool("list_tasks", "List bounded Tasks of this Agent to find existing work and avoid duplicates.", map[string]any{}),
		mcpTool("get_task", "Read one Task of this Agent, including its routing keys, references, last turn and enabled controls. Omit name for your own Task. Controls are switches such as test, build and deploy that your objective may ask you to respect; a control not listed is off, and the list can change between calls.", map[string]any{
			"name": map[string]string{"type": "string"}}),
		mcpTool("create_task", "Create a new Task for this Agent. Supply a canonical resource URI as routingKey to deduplicate repeated events. Set suspend to create it without starting a worker until a human resumes it.", map[string]any{
			"objective":  map[string]string{"type": "string"},
			"routingKey": map[string]any{"type": "string", "format": "uri"},
			"suspend":    map[string]string{"type": "boolean"}}, "objective"),
		mcpTool("complete_task", "Complete a Task of this Agent and stop its worker while retaining history and workspace.", map[string]any{
			"name": map[string]string{"type": "string"}, "reason": map[string]string{"type": "string"}}, "name", "reason"),
	}
}
func (h *Handler) agentMCP(w http.ResponseWriter, r *http.Request) {
	scope, err := h.authenticateWorker(r.Context(), r.Header.Get("Authorization"))
	if err != nil {
		log.FromContext(r.Context()).Info("Agent MCP worker rejected", "reason", err.Error())
		http.Error(w, "worker authentication failed", 401)
		return
	}
	mcpserver.Server{Name: "agent-operator", Title: "Agent", MaxBody: 1 << 20, Tools: agentTools(), Call: func(name string, args json.RawMessage) (any, error) {
		start := time.Now()
		res, err := h.callAgentTool(r.Context(), scope, name, args)
		outcome := "ok"
		if err != nil {
			outcome = "error"
		}
		tool := "unknown"
		for _, t := range agentTools() {
			if t["name"] == name {
				tool = name
			}
		}
		if name == "take_inputs" || name == "report_turn_result" {
			tool = name
		}
		observeSince(agentMCPCallDuration.WithLabelValues(tool, outcome), start)
		return res, err
	}}.Serve(w, r)
}
func (h *Handler) updateOwnStatus(ctx context.Context, scope *workerScope, fn func(*agentsv1alpha1.Task) error) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current agentsv1alpha1.Task
		if err := h.mcpReader().Get(ctx, client.ObjectKeyFromObject(&scope.Task), &current); err != nil {
			return err
		}
		if current.UID != scope.Task.UID || current.Status.WorkerPodUID != string(scope.Pod.UID) {
			return errors.New("worker is no longer current")
		}
		if err := fn(&current); err != nil {
			return err
		}
		return h.Client.Status().Update(ctx, &current)
	})
}
func (h *Handler) callAgentTool(ctx context.Context, scope *workerScope, name string, raw json.RawMessage) (any, error) {
	if (scope.Task.Spec.Suspend || scope.Agent.Spec.Suspend) && name != "report_turn_result" {
		return nil, errors.New("Task or Agent suspended")
	}
	switch name {
	case "take_inputs":
		var args struct {
			Acknowledge []string                           `json:"acknowledge"`
			Wakes       []agentsv1alpha1.TaskWake          `json:"wakes"`
			MCPServers  []agentsv1alpha1.MCPEndpointStatus `json:"mcpServers"`
		}
		if decodeToolArgs(raw, &args) != nil || len(args.Acknowledge) > 64 || len(args.Wakes) > 64 || len(args.MCPServers) > 32 {
			return nil, errors.New("invalid input cursor")
		}
		for _, e := range args.MCPServers {
			if len(e.Name) > 64 || len(e.Title) > 64 || len(e.Detail) > 120 || len(e.Tools) > 64 || e.State != "available" && e.State != "unavailable" {
				return nil, errors.New("invalid MCP state")
			}
			for _, t := range e.Tools {
				if len(t) > 128 {
					return nil, errors.New("invalid MCP tool name")
				}
			}
		}
		var pending []agentsv1alpha1.TaskInput
		var wakes []agentsv1alpha1.TaskWake
		err := h.updateOwnStatus(ctx, scope, func(task *agentsv1alpha1.Task) error {
			if task.Spec.Suspend || task.Status.Completed() {
				return errors.New("Task stopped")
			}
			task.Status.Pending = slices.DeleteFunc(task.Status.Pending, func(p agentsv1alpha1.TaskInput) bool { return slices.Contains(args.Acknowledge, p.ID) })
			task.Status.Wakes = slices.DeleteFunc(task.Status.Wakes, func(w agentsv1alpha1.TaskWake) bool {
				for _, ack := range args.Wakes {
					if ack.Key == w.Key && ack.At.Equal(&w.At) {
						return true
					}
				}
				return false
			})
			if args.MCPServers != nil {
				task.Status.MCPServers = args.MCPServers
			}
			pending = task.Status.Pending
			wakes = task.Status.Wakes
			return nil
		})
		if err != nil {
			return nil, err
		}
		return mcpText(map[string]any{"pending": pending, "wakes": wakes})
	case "report_turn_result":
		var args struct {
			Turn  agentsv1alpha1.TaskTurn   `json:"turn"`
			Build *agentsv1alpha1.TaskBuild `json:"build,omitempty"`
		}
		if decodeToolArgs(raw, &args) != nil || args.Turn.CompletedAt == nil || args.Turn.StartedAt.Before(&scope.Task.CreationTimestamp) || args.Turn.CompletedAt.Before(&args.Turn.StartedAt) || args.Turn.CompletedAt.After(time.Now().Add(time.Minute)) || len(args.Turn.Summary) > 8000 || len(args.Turn.Model) > 200 {
			return nil, errors.New("invalid turn result")
		}
		if args.Turn.FailureReason != "" && !slices.Contains([]string{"credits_exhausted", "blocked", "failed", "stopped"}, args.Turn.FailureReason) {
			return nil, errors.New("invalid failure reason")
		}
		if !validTurnMetrics(args.Turn.Metrics) {
			return nil, errors.New("invalid turn metrics")
		}
		if b := args.Build; b != nil {
			if !slices.Contains([]string{"succeeded", "failed", "blocked"}, b.State) || len(b.Error) > 2000 || len(b.Images) > 32 {
				return nil, errors.New("invalid build result")
			}
			for _, im := range b.Images {
				if len(im.Name) > 512 || len(im.Tag) > 1024 {
					return nil, errors.New("invalid built image")
				}
			}
		}
		err := h.updateOwnStatus(ctx, scope, func(task *agentsv1alpha1.Task) error {
			// A repeated report of an already recorded turn adds nothing.
			if prev := task.Status.LastTurn; args.Turn.Metrics != nil && args.Turn.Metrics.Compactions != nil &&
				(prev == nil || prev.CompletedAt == nil || !prev.StartedAt.Equal(&args.Turn.StartedAt)) {
				task.Status.Compactions += *args.Turn.Metrics.Compactions
			}
			task.Status.LastTurn = &args.Turn
			if args.Build != nil {
				task.Status.LastBuild = args.Build
			}
			task.Status.LastActivityAt = args.Turn.CompletedAt
			if task.Status.Completion != nil && task.Status.Completion.Requested {
				task.Status.Completion.CompletedAt = args.Turn.CompletedAt
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if args.Turn.FailureReason == "credits_exhausted" {
			err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
				var task agentsv1alpha1.Task
				if err := h.mcpReader().Get(ctx, client.ObjectKeyFromObject(&scope.Task), &task); err != nil {
					return err
				}
				if task.UID != scope.Task.UID || task.Status.WorkerPodUID != string(scope.Pod.UID) {
					return errors.New("worker is no longer current")
				}
				task.Spec.Suspend = true
				return h.Client.Update(ctx, &task)
			})
		}
		if err != nil {
			return nil, err
		}
		return mcpText(map[string]bool{"recorded": true})
	case "set_task_title":
		var arg struct {
			Title string `json:"title"`
		}
		if err := decodeToolArgs(raw, &arg); err != nil {
			return nil, errors.New("invalid Task title")
		}
		title := strings.TrimSpace(arg.Title)
		if title == "" || len(title) > 120 || strings.ContainsAny(title, "\r\n") || strings.ContainsFunc(title, func(r rune) bool { return r < 32 || r == 127 }) {
			return nil, errors.New("Task title must be one line of up to 120 bytes")
		}
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var current agentsv1alpha1.Task
			if err := h.Client.Get(ctx, client.ObjectKeyFromObject(&scope.Task), &current); err != nil {
				return err
			}
			if current.UID != scope.Task.UID || current.Status.WorkerPodUID != string(scope.Pod.UID) || current.Spec.Suspend {
				return errors.New("worker is no longer current")
			}
			if current.Spec.Title == title {
				return nil
			}
			current.Spec.Title = title
			return h.Client.Update(ctx, &current)
		})
		if err != nil {
			return nil, err
		}
		return mcpText(map[string]any{"title": title})
	case "list_tasks":
		var list agentsv1alpha1.TaskList
		if err := h.mcpReader().List(ctx, &list, client.InNamespace(scope.Task.Namespace), client.MatchingLabels{"codemowers.ai/agent": scope.Agent.Name}); err != nil {
			return nil, err
		}
		out := make([]map[string]any, 0, min(len(list.Items), 100))
		for i := range list.Items {
			if len(out) >= 100 {
				break
			}
			task, err := h.scopedTask(ctx, scope, list.Items[i].Name)
			if err != nil {
				continue
			}
			out = append(out, map[string]any{"name": task.Name, "title": task.Spec.Title, "objective": task.Spec.Objective, "phase": task.Status.Phase,
				"routingKeys": task.Spec.RoutingKeys, "externalReferences": taskExternalReferences(task)})
		}
		return mcpText(out)
	case "get_task":
		var arg struct {
			Name string `json:"name"`
		}
		if decodeToolArgs(raw, &arg) != nil {
			return nil, errors.New("invalid Task name")
		}
		if arg.Name == "" {
			arg.Name = scope.Task.Name
		}
		task, err := h.scopedTask(ctx, scope, arg.Name)
		if err != nil {
			return nil, err
		}
		controls := task.Spec.Controls
		if controls == nil {
			controls = []string{}
		}
		return mcpText(map[string]any{"name": task.Name, "title": task.Spec.Title, "objective": task.Spec.Objective, "phase": task.Status.Phase,
			"routingKeys": task.Spec.RoutingKeys, "externalReferences": taskExternalReferences(task),
			"lastTurn": task.Status.LastTurn, "controls": controls})
	case "create_task":
		var arg struct {
			Objective  string `json:"objective"`
			RoutingKey string `json:"routingKey"`
			Suspend    bool   `json:"suspend"`
		}
		if decodeToolArgs(raw, &arg) != nil || strings.TrimSpace(arg.Objective) == "" || len(arg.Objective) > 16000 {
			return nil, errors.New("objective required (up to 16000 bytes)")
		}
		name := "task-" + randHex(12)
		if arg.RoutingKey != "" {
			key, err := agentsv1alpha1.CanonicalKey(arg.RoutingKey)
			if err != nil {
				return nil, errors.New("routingKey must be a canonical resource URI")
			}
			arg.RoutingKey = key
			name = agentsv1alpha1.TaskNameForKey(scope.Agent.UID, key)
			var tasks agentsv1alpha1.TaskList
			if err := h.mcpReader().List(ctx, &tasks, client.InNamespace(scope.Task.Namespace), client.MatchingLabels{"codemowers.ai/agent": scope.Agent.Name}); err != nil {
				return nil, err
			}
			for i := range tasks.Items {
				if slices.Contains(tasks.Items[i].Spec.RoutingKeys, arg.RoutingKey) {
					if existing, err := h.scopedTask(ctx, scope, tasks.Items[i].Name); err == nil {
						return mcpText(map[string]any{"name": existing.Name, "namespace": existing.Namespace, "existing": true})
					}
				}
			}
		}
		controller := true
		task := &agentsv1alpha1.Task{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: scope.Task.Namespace,
			Labels: map[string]string{"codemowers.ai/agent": scope.Agent.Name},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: agentsv1alpha1.GroupVersion.String(), Kind: "Agent",
				Name: scope.Agent.Name, UID: scope.Agent.UID, Controller: &controller, BlockOwnerDeletion: &controller}}},
			Spec: agentsv1alpha1.TaskSpec{AgentRef: scope.Agent.Name, Objective: arg.Objective, Suspend: arg.Suspend,
				RoutingKeys: func() []string {
					if arg.RoutingKey == "" {
						return nil
					}
					return []string{arg.RoutingKey}
				}(),
				Resources: agentsv1alpha1.AgentWorkerResources(&scope.Agent)}}
		if err := h.Client.Create(ctx, task); apierrors.IsAlreadyExists(err) && arg.RoutingKey != "" {
			existing, lookupErr := h.scopedTask(ctx, scope, name)
			if lookupErr != nil || len(existing.Spec.RoutingKeys) != 1 || existing.Spec.RoutingKeys[0] != arg.RoutingKey {
				return nil, errors.New("routing key collision")
			}
			return mcpText(map[string]any{"name": existing.Name, "namespace": existing.Namespace, "existing": true})
		} else if err != nil {
			return nil, err
		}
		return mcpText(map[string]any{"name": task.Name, "namespace": task.Namespace, "existing": false})
	case "complete_task":
		var arg struct{ Name, Reason string }
		if decodeToolArgs(raw, &arg) != nil || strings.TrimSpace(arg.Reason) == "" || len(arg.Reason) > 2000 {
			return nil, errors.New("Task name and reason required")
		}
		if _, err := h.scopedTask(ctx, scope, arg.Name); err != nil {
			return nil, err
		}
		// The worker's own Task completes after its turn result is recorded;
		// another Task completes at once. Completion suspends the Task.
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var task agentsv1alpha1.Task
			if err := h.Client.Get(ctx, client.ObjectKey{Namespace: scope.Task.Namespace, Name: arg.Name}, &task); err != nil {
				return err
			}
			if task.Spec.AgentRef != scope.Agent.Name {
				return errors.New("Task outside Agent scope")
			}
			now := metav1.Now()
			completion := &agentsv1alpha1.TaskCompletion{Reason: arg.Reason, Actor: scope.Agent.Name}
			if task.Name == scope.Task.Name {
				completion.Requested = true
			} else {
				completion.CompletedAt = &now
			}
			if !task.Status.Completed() {
				task.Status.Completion = completion
			}
			return h.Client.Status().Update(ctx, &task)
		}); err != nil {
			return nil, err
		}
		return mcpText(map[string]any{"completionRequested": true})
	default:
		return nil, fmt.Errorf("unknown tool %q", name)
	}
}

func validTurnMetrics(m *agentsv1alpha1.TurnMetrics) bool {
	if m == nil {
		return true
	}
	for _, n := range []*int64{m.ContextTokens, m.ContextLimit, m.ModelContext, m.DurationMs, m.APIDurationMs, m.InputTokens, m.OutputTokens, m.CacheReadTokens, m.CacheWriteTokens, m.ModelCalls, m.Compactions} {
		if n != nil && (*n < 0 || *n > 1000000000000) {
			return false
		}
	}
	return true
}
