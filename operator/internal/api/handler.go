// Package api provides a minimal HTTP UI for creating Tasks and sending prompts.
package api

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/codemowers/agent/operator/internal/controller"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	authenticationclient "k8s.io/client-go/kubernetes/typed/authentication/v1"
	authclient "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
)

type Handler struct {
	Client                    client.Client
	APIReader                 client.Reader
	Events                    *Events
	HistoryURL, HistoryTenant string
	HistoryHTTPClient         *http.Client
	WorkerHTTPClient          *http.Client
	Addr                      string
	MCPAddr                   string
	// HarnessNamespace names the operator's Services, which are the
	// audiences of the tokens its callers present.
	HarnessNamespace string
	// WakeAddr serves the wake endpoint to in-cluster callers.
	WakeAddr               string
	Intake                 *controller.Intake
	AccessReviews          authclient.AuthorizationV1Interface
	Verifier               tokenVerifier
	Reviewer               accessReviewer
	Issuer                 string
	ClientID               string
	Origin                 string
	RedirectURI            string
	ModelHTTPClient        *http.Client
	TokenReviews           authenticationclient.AuthenticationV1Interface
	WebhookOrigin          string
	WebhookEnabled         bool
	DevicesEnabled         bool
	PodIP                  string
	MCPClientID            string
	PublicBrowserNamespace string
	PublicBrowserName      string
	PublicFeedsEnabled     bool
	publicMCPVerifiers     sync.Map
	browserSessions        sync.Map
}

func (h *Handler) NeedLeaderElection() bool { return false }

func (h *Handler) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("api")
	srv := &http.Server{Addr: h.Addr, Handler: h.routes()}
	mcpMux := http.NewServeMux()
	mcpMux.HandleFunc("POST /mcp", h.agentMCP)
	mcpSrv := &http.Server{Addr: h.MCPAddr, Handler: mcpMux}
	wakeMux := http.NewServeMux()
	wakeMux.HandleFunc("POST /internal/v1/events", h.intakeWebhook)
	wakeMux.HandleFunc("POST /internal/v1/namespaces/{namespace}/mailboxes/{name}/events", h.intakeMail)
	wakeMux.HandleFunc("POST /internal/v1/namespaces/{namespace}/tasks/{name}/wake", h.wakeTask)
	wakeSrv := &http.Server{Addr: h.WakeAddr, Handler: wakeMux}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if srv.Shutdown(shutdownCtx) != nil {
			srv.Close() //nolint:errcheck
		}
		if mcpSrv.Shutdown(shutdownCtx) != nil {
			mcpSrv.Close() //nolint:errcheck
		}
		if wakeSrv.Shutdown(shutdownCtx) != nil {
			wakeSrv.Close() //nolint:errcheck
		}
	}()
	logger.Info("API server listening", "addr", h.Addr)
	logger.Info("Agent MCP server listening", "addr", h.MCPAddr)
	logger.Info("wake server listening", "addr", h.WakeAddr)
	errors := make(chan error, 3)
	go func() { errors <- srv.ListenAndServe() }()
	go func() { errors <- mcpSrv.ListenAndServe() }()
	go func() { errors <- wakeSrv.ListenAndServe() }()
	if err := <-errors; err != http.ErrServerClosed {
		_ = srv.Close()
		_ = mcpSrv.Close()
		_ = wakeSrv.Close()
		return err
	}
	return nil
}

func (h *Handler) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /config", h.config)
	mux.HandleFunc("GET /mcp/client-config", h.publicMCPClientConfig)
	for _, method := range []string{"GET", "POST", "DELETE"} {
		mux.HandleFunc(method+" /mcp/{server}", h.publicMCP)
	}
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp/{server}", h.publicMCPMetadata)
	mux.HandleFunc("GET /api/agents", h.listAgents)
	mux.HandleFunc("GET /api/agents/{namespace}/{name}/models", h.listAgentModels)
	mux.HandleFunc("POST /api/agents/{namespace}/{name}/suspend", h.setAgentSuspend)
	mux.HandleFunc("GET /api/me", h.me)
	mux.HandleFunc("GET /api/tasks", h.listTasks)
	mux.HandleFunc("GET /api/tasks/{namespace}/{name}", h.getTask)
	mux.HandleFunc("GET /api/tasks/{namespace}/{name}/history", h.taskHistory)
	mux.HandleFunc("GET /api/tasks/{namespace}/{name}/live", h.taskLive)
	mux.HandleFunc("GET /api/tasks/{namespace}/{name}/context", h.taskContext)
	mux.HandleFunc("POST /api/events", h.streamEvents)
	mux.HandleFunc("POST /api/tasks", h.createTask)
	mux.HandleFunc("POST /api/tasks/{namespace}/{name}/prompts", h.sendPrompt)
	mux.HandleFunc("POST /api/tasks/{namespace}/{name}/suspend", h.setTaskSuspend)
	mux.HandleFunc("POST /api/tasks/{namespace}/{name}/stop", h.stopTurn)
	mux.HandleFunc("POST /api/tasks/{namespace}/{name}/mcps", h.setMCPDisabled)
	mux.HandleFunc("POST /api/tasks/{namespace}/{name}/controls", h.setControl)
	mux.HandleFunc("POST /api/tasks/{namespace}/{name}/schedule", h.setSchedule)
	mux.HandleFunc("DELETE /api/tasks/{namespace}/{name}", h.deleteTask)
	root, _ := fs.Sub(publicAssets, "public")
	static := http.FileServer(http.FS(root))
	mux.Handle("GET /", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/callback" {
			http.ServeFileFS(w, r, root, "index.html")
			return
		}
		static.ServeHTTP(w, r)
	}))
	return mux
}

//go:embed public/*
var publicAssets embed.FS

type agentItem struct {
	Name      string                        `json:"name"`
	Namespace string                        `json:"namespace"`
	Title     string                        `json:"title,omitempty"`
	Model     agentsv1alpha1.ModelSelection `json:"model"`
	// Pricing is every provider's per-model prices, keyed by model name.
	Pricing         map[string]agentsv1alpha1.ModelPrice `json:"pricing,omitempty"`
	GitHubUsername  string                               `json:"githubUsername,omitempty"`
	Suspend         bool                                 `json:"suspend"`
	CanPrompt       bool                                 `json:"canPrompt"`
	CanSuspend      bool                                 `json:"canSuspend"`
	Resources       *corev1.ResourceRequirements         `json:"resources,omitempty"`
	Forges          []agentsv1alpha1.ForgeCapability     `json:"forges,omitempty"`
	ForgesCheckedAt string                               `json:"forgesCheckedAt,omitempty"`
}

type taskItem struct {
	Pending      int      `json:"pending"`
	Wakes        int      `json:"wakes"`
	Name         string   `json:"name"`
	Title        string   `json:"title,omitempty"`
	Namespace    string   `json:"namespace"`
	AgentName    string   `json:"agentName"`
	Phase        string   `json:"phase"`
	Reason       string   `json:"reason"`
	Objective    string   `json:"objective"`
	Activity     string   `json:"activity,omitempty"`
	Suspended    bool     `json:"suspended,omitempty"`
	Completed    bool     `json:"completed,omitempty"`
	DisabledMCPs []string `json:"disabledMcps,omitempty"`
	Controls     []string `json:"controls"`
	// Schedule wakes the Task; NextRunAt is its next time and ScheduleError
	// says why an expression applied outside the dashboard does not run.
	Schedule      *agentsv1alpha1.TaskSchedule `json:"schedule,omitempty"`
	NextRunAt     string                       `json:"nextRunAt,omitempty"`
	ScheduleError string                       `json:"scheduleError,omitempty"`
	// Compactions totals the Task's session summaries across turns.
	Compactions int64 `json:"compactions,omitempty"`
	// Model is the Task's selection; nil follows the Agent default.
	Model               *agentsv1alpha1.ModelSelection `json:"model,omitempty"`
	TurnStartedAt       string                         `json:"turnStartedAt,omitempty"`
	TurnID              string                         `json:"turnId,omitempty"`
	LastResultAt        string                         `json:"lastResultAt,omitempty"`
	CreatedAt           string                         `json:"createdAt,omitempty"`
	WorkerPod           string                         `json:"workerPod,omitempty"`
	WorkerPodUID        string                         `json:"workerPodUid,omitempty"`
	Summary             string                         `json:"summary,omitempty"`
	SummaryAt           string                         `json:"summaryAt,omitempty"`
	LastMessageAt       string                         `json:"lastMessageAt,omitempty"`
	AgentGitHubUsername string                         `json:"agentGitHubUsername,omitempty"`
}

type taskDetail struct {
	PendingInputs []agentsv1alpha1.TaskInput `json:"pendingInputs"`
	taskItem
	CanDelete          bool                               `json:"canDelete"`
	ExternalReferences []agentsv1alpha1.ExternalReference `json:"externalReferences"`
	MCPServers         []agentsv1alpha1.MCPEndpointStatus `json:"mcpServers"`
	LastTurn           *agentsv1alpha1.TaskTurn           `json:"lastTurn,omitempty"`
	LastBuild          *agentsv1alpha1.TaskBuild          `json:"lastBuild,omitempty"`
}
type createTaskReq struct {
	AgentName      string                         `json:"agentName"`
	AgentNamespace string                         `json:"agentNamespace"`
	Objective      string                         `json:"objective"`
	Model          *agentsv1alpha1.ModelSelection `json:"model,omitempty"`
	Controls       []string                       `json:"controls,omitempty"`
	Schedule       *agentsv1alpha1.TaskSchedule   `json:"schedule,omitempty"`
}

type sendPromptReq struct {
	Body string `json:"body"`
	// Model, when set, is used from the next turn on.
	Model *agentsv1alpha1.ModelSelection `json:"model,omitempty"`
}

type mcpToggleReq struct {
	Name     string `json:"name"`
	Disabled bool   `json:"disabled"`
}

var mcpNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

type suspendReq struct {
	Suspend bool `json:"suspend"`
}

const (
	verbRead    = "get"
	verbPrompt  = "prompt"
	verbSuspend = "suspend"
)

type agentVerbSet struct {
	read, prompt, suspend bool
	err                   error
}

func (h *Handler) config(w http.ResponseWriter, r *http.Request) {
	jsonOK(w, map[string]any{"issuer": h.Issuer, "clientId": h.ClientID, "origin": h.Origin,
		"redirectURI": h.RedirectURI, "audience": strings.TrimRight(h.Origin, "/") + "/api",
		"webhookOrigin": h.WebhookOrigin, "webhookEnabled": h.WebhookEnabled,
		"devicesEnabled": h.DevicesEnabled})
}

func (h *Handler) authenticatedCaller(w http.ResponseWriter, r *http.Request) (caller, bool) {
	parts := strings.SplitN(r.Header.Get("Authorization"), " ", 2)
	if len(parts) != 2 || parts[0] != "Bearer" || parts[1] == "" {
		jsonError(w, fmt.Errorf("sign in to continue"), http.StatusUnauthorized)
		return caller{}, false
	}
	if h.Verifier == nil {
		jsonError(w, fmt.Errorf("OIDC unavailable"), 503)
		return caller{}, false
	}
	identity, err := h.Verifier.Verify(r.Context(), parts[1])
	if err != nil {
		jsonError(w, fmt.Errorf("invalid or expired access token"), http.StatusUnauthorized)
		return caller{}, false
	}
	return identity, true
}

// Dashboard operations map to verbs on the Agent: get reads its Tasks and
// conversations, the custom verb prompt creates, prompts, interrupts and
// configures Tasks, and the custom verb suspend suspends and resumes the Agent
// and its Tasks.
func (h *Handler) canAccessAgent(r *http.Request, identity caller, agent *agentsv1alpha1.Agent, verb string) (bool, error) {
	if agent.Spec.Access != nil {
		return agent.Spec.Access.Admits(identity.subject, identity.groups), nil
	}
	if h.Reviewer == nil {
		return false, fmt.Errorf("Kubernetes authorization unavailable")
	}
	return h.Reviewer.Allowed(r.Context(), identity, "agents", verb, agent.Namespace, agent.Name)
}

// taskAgent returns the Agent owning the Task, or nil when the Task has no
// Agent owner or the owner was recreated.
func (h *Handler) taskAgent(ctx context.Context, task *agentsv1alpha1.Task) (*agentsv1alpha1.Agent, error) {
	for _, owner := range task.OwnerReferences {
		if owner.APIVersion != agentsv1alpha1.GroupVersion.String() || owner.Kind != "Agent" {
			continue
		}
		var agent agentsv1alpha1.Agent
		if err := h.Client.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: owner.Name}, &agent); err != nil {
			return nil, err
		}
		if owner.UID != agent.UID {
			return nil, nil
		}
		return &agent, nil
	}
	return nil, nil
}

// canAccessTask reports whether the caller holds verb on the Task's Agent and
// returns that Agent when it does.
func (h *Handler) canAccessTask(r *http.Request, identity caller, task *agentsv1alpha1.Task, verb string) (*agentsv1alpha1.Agent, bool, error) {
	agent, err := h.taskAgent(r.Context(), task)
	if err != nil || agent == nil {
		return nil, false, err
	}
	allowed, err := h.canAccessAgent(r, identity, agent, verb)
	if err != nil || !allowed {
		return nil, false, err
	}
	return agent, true, nil
}

func (h *Handler) agentVerbs(r *http.Request, identity caller, agents []agentsv1alpha1.Agent) []agentVerbSet {
	out := make([]agentVerbSet, len(agents))
	limit := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i := range agents {
		wg.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()
			set := &out[i]
			if set.read, set.err = h.canAccessAgent(r, identity, &agents[i], verbRead); set.err != nil || !set.read {
				return
			}
			if set.prompt, set.err = h.canAccessAgent(r, identity, &agents[i], verbPrompt); set.err != nil {
				return
			}
			set.suspend, set.err = h.canAccessAgent(r, identity, &agents[i], verbSuspend)
		})
	}
	wg.Wait()
	return out
}

func (h *Handler) listAgents(w http.ResponseWriter, r *http.Request) {
	identity, ok := h.authenticatedCaller(w, r)
	if !ok {
		return
	}
	var list agentsv1alpha1.AgentList
	if err := h.Client.List(r.Context(), &list); err != nil {
		jsonError(w, err, 500)
		return
	}
	verbs := h.agentVerbs(r, identity, list.Items)
	out := make([]agentItem, 0, len(list.Items))
	for i, a := range list.Items {
		if verbs[i].err != nil {
			jsonError(w, verbs[i].err, 503)
			return
		}
		if !verbs[i].read {
			continue
		}
		canPrompt, canSuspend := verbs[i].prompt, verbs[i].suspend
		forges := a.Status.Forges
		forgeStatusCurrent := agentsv1alpha1.ForgesCurrent(&a)
		if !forgeStatusCurrent {
			forges = make([]agentsv1alpha1.ForgeCapability, 0, len(a.Spec.GitProviders))
			for _, provider := range a.Spec.GitProviders {
				forges = append(forges, agentsv1alpha1.ForgeCapability{Type: provider.Type, ServerURL: provider.ServerURL, Status: "pending"})
			}
		}
		out = append(out, agentItem{
			Name:           a.Name,
			Namespace:      a.Namespace,
			Title:          a.Spec.Title,
			Model:          a.Spec.Model,
			Pricing:        agentPricing(&a),
			GitHubUsername: agentGitHubUsername(&a),
			Suspend:        a.Spec.Suspend,
			CanPrompt:      canPrompt,
			CanSuspend:     canSuspend,
			Resources:      agentsv1alpha1.AgentWorkerResources(&a),
			Forges:         forges,
		})
		if forgeStatusCurrent {
			out[len(out)-1].ForgesCheckedAt = a.Status.ForgesCheckedAt.Format(time.RFC3339)
		}
	}
	jsonOK(w, out)
}

func (h *Handler) listTasks(w http.ResponseWriter, r *http.Request) {
	identity, ok := h.authenticatedCaller(w, r)
	if !ok {
		return
	}
	var list agentsv1alpha1.TaskList
	if err := h.Client.List(r.Context(), &list); err != nil {
		jsonError(w, err, 500)
		return
	}
	var agents agentsv1alpha1.AgentList
	if err := h.Client.List(r.Context(), &agents); err != nil {
		jsonError(w, err, 500)
		return
	}
	type agentKey struct{ namespace, name, uid string }
	allowed := make(map[agentKey]bool)
	for i := range agents.Items {
		a := &agents.Items[i]
		ok, err := h.canAccessAgent(r, identity, a, verbRead)
		if err != nil {
			jsonError(w, err, 503)
			return
		}
		if ok {
			allowed[agentKey{a.Namespace, a.Name, string(a.UID)}] = true
		}
	}
	out := make([]taskItem, 0, len(list.Items))
	for _, t := range list.Items {
		agentName := ""
		for _, ref := range t.OwnerReferences {
			if ref.APIVersion == agentsv1alpha1.GroupVersion.String() && ref.Kind == "Agent" &&
				allowed[agentKey{t.Namespace, ref.Name, string(ref.UID)}] {
				agentName = ref.Name
				break
			}
		}
		if agentName == "" {
			continue
		}
		item := taskDisplay(&t)
		item.AgentName = agentName
		for i := range agents.Items {
			if agents.Items[i].Namespace == t.Namespace && agents.Items[i].Name == agentName {
				item.AgentGitHubUsername = agentGitHubUsername(&agents.Items[i])
				break
			}
		}
		out = append(out, item)
	}
	jsonOK(w, out)
}

func taskExternalReferences(task *agentsv1alpha1.Task) []agentsv1alpha1.ExternalReference {
	references := make([]agentsv1alpha1.ExternalReference, 0, len(task.Spec.ExternalReferences)+len(task.Status.ExternalReferences))
	references = append(references, task.Spec.ExternalReferences...)
	for _, observed := range task.Status.ExternalReferences {
		found := false
		for _, existing := range references {
			if existing.Source == observed.Source && existing.Kind == observed.Kind && existing.ID == observed.ID &&
				existing.ServerURL == observed.ServerURL && existing.MailboxUID == observed.MailboxUID && existing.Folder == observed.Folder {
				found = true
				break
			}
		}
		if !found {
			references = append(references, observed)
		}
	}
	return references
}

func (h *Handler) createTask(w http.ResponseWriter, r *http.Request) {
	identity, ok := h.authenticatedCaller(w, r)
	if !ok {
		return
	}
	var req createTaskReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 192<<10)).Decode(&req); err != nil {
		jsonError(w, err, 400)
		return
	}
	if len(req.Objective) > 16384 || strings.TrimSpace(req.Objective) == "" || req.AgentName == "" || req.AgentNamespace == "" {
		jsonError(w, fmt.Errorf("agentName, agentNamespace and objective are required"), 400)
		return
	}

	var agent agentsv1alpha1.Agent
	if err := h.Client.Get(r.Context(), client.ObjectKey{Namespace: req.AgentNamespace, Name: req.AgentName}, &agent); err != nil {
		jsonError(w, err, 404)
		return
	}
	allowed, err := h.canAccessAgent(r, identity, &agent, verbPrompt)
	if err != nil {
		jsonError(w, err, 503)
		return
	}
	if !allowed {
		jsonError(w, fmt.Errorf("access to Agent denied"), http.StatusForbidden)
		return
	}

	taskName := fmt.Sprintf("%s-%s", slugify(strings.TrimSpace(req.Objective)), randHex(4))
	task := &agentsv1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      taskName,
			Namespace: agent.Namespace,
			Labels: map[string]string{
				"codemowers.ai/agent": agent.Name,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         agentsv1alpha1.GroupVersion.String(),
				Kind:               "Agent",
				Name:               agent.Name,
				UID:                agent.UID,
				BlockOwnerDeletion: boolPtr(true),
				Controller:         boolPtr(true),
			}},
		},
		Spec: agentsv1alpha1.TaskSpec{
			AgentRef:  agent.Name,
			Objective: req.Objective,
			Resources: agentsv1alpha1.AgentWorkerResources(&agent),
		},
	}
	if err := validModelSelection(&agent, req.Model); err != nil {
		jsonError(w, err, 400)
		return
	}
	task.Spec.Model = req.Model
	if err := validControls(req.Controls); err != nil {
		jsonError(w, err, 400)
		return
	}
	task.Spec.Controls = req.Controls
	if err := validSchedule(req.Schedule); err != nil {
		jsonError(w, err, 400)
		return
	}
	task.Spec.Schedule = req.Schedule
	if err := h.Client.Create(r.Context(), task); err != nil {
		jsonError(w, err, 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]string{"name": task.Name, "namespace": task.Namespace}) //nolint:errcheck
}

func (h *Handler) authorizedTask(w http.ResponseWriter, r *http.Request, verb string) (caller, *agentsv1alpha1.Task, bool) {
	identity, ok := h.authenticatedCaller(w, r)
	if !ok {
		return caller{}, nil, false
	}
	var task agentsv1alpha1.Task
	if err := h.Client.Get(r.Context(), client.ObjectKey{Namespace: r.PathValue("namespace"), Name: r.PathValue("name")}, &task); err != nil {
		jsonError(w, err, http.StatusNotFound)
		return caller{}, nil, false
	}
	_, allowed, err := h.canAccessTask(r, identity, &task, verb)
	if err != nil {
		jsonError(w, err, http.StatusServiceUnavailable)
		return caller{}, nil, false
	}
	if !allowed {
		jsonError(w, fmt.Errorf("access to Task denied"), http.StatusForbidden)
		return caller{}, nil, false
	}
	return identity, &task, true
}

// setTaskSuspend pauses or resumes a Task. Pausing stops its worker while
// retaining the PVC, native session and queued messages.
func (h *Handler) setTaskSuspend(w http.ResponseWriter, r *http.Request) {
	identity, task, ok := h.authorizedTask(w, r, verbSuspend)
	if !ok {
		return
	}
	var req suspendReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&req); err != nil {
		jsonError(w, err, 400)
		return
	}
	if !req.Suspend && task.Status.Completed() {
		jsonError(w, fmt.Errorf("completed Task cannot be resumed"), http.StatusConflict)
		return
	}
	if task.Spec.Suspend == req.Suspend {
		jsonOK(w, map[string]bool{"suspend": req.Suspend})
		return
	}
	patch := client.MergeFrom(task.DeepCopy())
	task.Spec.Suspend = req.Suspend
	if err := h.Client.Patch(r.Context(), task, patch); err != nil {
		jsonError(w, err, http.StatusServiceUnavailable)
		return
	}
	action := "Suspended"
	if !req.Suspend {
		action = "Resumed"
	}
	h.recordUserAction(r, task, identity, action)
	jsonOK(w, map[string]bool{"suspend": req.Suspend})
}

// setAgentSuspend suspends or resumes every Task of an Agent through
// Agent.spec.suspend; each Task keeps its own spec.suspend. The operator may
// change no other Agent field.
func (h *Handler) setAgentSuspend(w http.ResponseWriter, r *http.Request) {
	identity, ok := h.authenticatedCaller(w, r)
	if !ok {
		return
	}
	var req suspendReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&req); err != nil {
		jsonError(w, err, 400)
		return
	}
	var agent agentsv1alpha1.Agent
	if err := h.Client.Get(r.Context(), client.ObjectKey{Namespace: r.PathValue("namespace"), Name: r.PathValue("name")}, &agent); err != nil {
		jsonError(w, err, http.StatusNotFound)
		return
	}
	allowed, err := h.canAccessAgent(r, identity, &agent, verbSuspend)
	if err != nil {
		jsonError(w, err, http.StatusServiceUnavailable)
		return
	}
	if !allowed {
		jsonError(w, fmt.Errorf("access to Agent denied"), http.StatusForbidden)
		return
	}
	if agent.Spec.Suspend != req.Suspend {
		patch := client.MergeFrom(agent.DeepCopy())
		agent.Spec.Suspend = req.Suspend
		if err := h.Client.Patch(r.Context(), &agent, patch); err != nil {
			jsonError(w, err, http.StatusServiceUnavailable)
			return
		}
		log.FromContext(r.Context()).Info("Agent suspend changed", "namespace", agent.Namespace, "agent", agent.Name,
			"suspend", req.Suspend, "actor", identity.user)
	}
	jsonOK(w, map[string]bool{"suspend": req.Suspend})
}

// setMCPDisabled adds or removes one MCP endpoint from Task.spec.disabledMCPs.
func (h *Handler) setMCPDisabled(w http.ResponseWriter, r *http.Request) {
	identity, task, ok := h.authorizedTask(w, r, verbPrompt)
	if !ok {
		return
	}
	var req mcpToggleReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&req); err != nil || !mcpNamePattern.MatchString(req.Name) {
		jsonError(w, fmt.Errorf("a valid MCP name is required"), 400)
		return
	}
	if req.Name == "agent_operator" {
		jsonError(w, fmt.Errorf("agent_operator is required by the worker"), http.StatusConflict)
		return
	}
	disabled := make([]string, 0, len(task.Spec.DisabledMCPs)+1)
	for _, name := range task.Spec.DisabledMCPs {
		if name != req.Name {
			disabled = append(disabled, name)
		}
	}
	if req.Disabled {
		if len(disabled) >= 32 {
			jsonError(w, fmt.Errorf("too many disabled MCPs"), 400)
			return
		}
		disabled = append(disabled, req.Name)
	}
	if slices.Equal(disabled, task.Spec.DisabledMCPs) {
		jsonOK(w, map[string][]string{"disabledMcps": disabled})
		return
	}
	patch := client.MergeFrom(task.DeepCopy())
	task.Spec.DisabledMCPs = disabled
	if err := h.Client.Patch(r.Context(), task, patch); err != nil {
		jsonError(w, err, http.StatusServiceUnavailable)
		return
	}
	action := "Enabled MCP " + req.Name
	if req.Disabled {
		action = "Disabled MCP " + req.Name
	}
	h.recordUserAction(r, task, identity, action)
	jsonOK(w, map[string][]string{"disabledMcps": disabled})
}

type controlToggleReq struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}

var controlNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

func validControls(controls []string) error {
	if len(controls) > 16 {
		return fmt.Errorf("at most 16 controls")
	}
	for _, name := range controls {
		if !controlNamePattern.MatchString(name) {
			return fmt.Errorf("invalid control name %q", name)
		}
	}
	return nil
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// setControl turns one Task control on or off; the worker reads the current
// list through get_task, so a change also reaches a running turn.
func (h *Handler) setControl(w http.ResponseWriter, r *http.Request) {
	identity, task, ok := h.authorizedTask(w, r, verbPrompt)
	if !ok {
		return
	}
	var req controlToggleReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&req); err != nil || !controlNamePattern.MatchString(req.Name) {
		jsonError(w, fmt.Errorf("a valid control name is required"), 400)
		return
	}
	controls := make([]string, 0, len(task.Spec.Controls)+1)
	for _, name := range task.Spec.Controls {
		if name != req.Name {
			controls = append(controls, name)
		}
	}
	if req.Enabled {
		controls = append(controls, req.Name)
	}
	if err := validControls(controls); err != nil {
		jsonError(w, err, 400)
		return
	}
	if slices.Equal(controls, task.Spec.Controls) {
		jsonOK(w, map[string][]string{"controls": controls})
		return
	}
	patch := client.MergeFrom(task.DeepCopy())
	task.Spec.Controls = controls
	if err := h.Client.Patch(r.Context(), task, patch); err != nil {
		jsonError(w, err, http.StatusServiceUnavailable)
		return
	}
	action := "Turned off " + req.Name
	if req.Enabled {
		action = "Turned on " + req.Name
	}
	h.recordUserAction(r, task, identity, action)
	jsonOK(w, map[string][]string{"controls": controls})
}

func validSchedule(schedule *agentsv1alpha1.TaskSchedule) error {
	if schedule == nil {
		return nil
	}
	if len(schedule.Cron) > 100 || len(schedule.TimeZone) > 64 {
		return fmt.Errorf("schedule is too long")
	}
	_, _, err := schedule.Parse()
	return err
}

// setSchedule sets or, with an empty cron, removes the Task's schedule.
func (h *Handler) setSchedule(w http.ResponseWriter, r *http.Request) {
	identity, task, ok := h.authorizedTask(w, r, verbPrompt)
	if !ok {
		return
	}
	var req agentsv1alpha1.TaskSchedule
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&req); err != nil {
		jsonError(w, fmt.Errorf("invalid schedule"), 400)
		return
	}
	req.Cron, req.TimeZone = strings.Join(strings.Fields(req.Cron), " "), strings.TrimSpace(req.TimeZone)
	schedule := &req
	if req.Cron == "" {
		schedule = nil
	} else if err := validSchedule(schedule); err != nil {
		jsonError(w, err, 400)
		return
	}
	patch := client.MergeFrom(task.DeepCopy())
	task.Spec.Schedule = schedule
	if err := h.Client.Patch(r.Context(), task, patch); err != nil {
		jsonError(w, err, http.StatusServiceUnavailable)
		return
	}
	action := "Removed the schedule"
	if schedule != nil {
		action = "Scheduled " + schedule.Cron
		if schedule.TimeZone != "" {
			action += " " + schedule.TimeZone
		}
	}
	h.recordUserAction(r, task, identity, action)
	jsonOK(w, map[string]any{"schedule": schedule})
}

// stopTurn asks the worker to preserve its partial result and end its
// container. Its PVC and native session remain available for follow-ups.
func (h *Handler) canDeleteTask(r *http.Request, identity caller, task *agentsv1alpha1.Task, agent *agentsv1alpha1.Agent) (bool, error) {
	if agent.Spec.Access != nil {
		return true, nil
	}
	if h.Reviewer == nil {
		return false, fmt.Errorf("Kubernetes authorization unavailable")
	}
	return h.Reviewer.Allowed(r.Context(), identity, "tasks", "delete", task.Namespace, task.Name)
}

func (h *Handler) deleteTask(w http.ResponseWriter, r *http.Request) {
	identity, ok := h.authenticatedCaller(w, r)
	if !ok {
		return
	}
	ns := r.PathValue("namespace")
	name := r.PathValue("name")
	var task agentsv1alpha1.Task
	if err := h.Client.Get(r.Context(), client.ObjectKey{Namespace: ns, Name: name}, &task); err != nil {
		jsonError(w, err, 404)
		return
	}
	agent, allowed, err := h.canAccessTask(r, identity, &task, verbRead)
	if err == nil && allowed {
		allowed, err = h.canDeleteTask(r, identity, &task, agent)
	}
	if err != nil {
		jsonError(w, err, 503)
		return
	}
	if !allowed {
		jsonError(w, fmt.Errorf("access to Task denied"), http.StatusForbidden)
		return
	}
	if err := h.Client.Delete(r.Context(), &task); err != nil {
		jsonError(w, err, 500)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func slugify(s string) string {
	s = strings.ToLower(s)
	s = nonAlnum.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	words := strings.SplitN(s, "-", 6)
	if len(words) > 5 {
		words = words[:5]
	}
	slug := strings.Join(words, "-")
	if len(slug) > 48 {
		slug = slug[:48]
	}
	slug = strings.Trim(slug, "-")
	if slug == "" {
		return "task"
	}
	return slug
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b) //nolint:errcheck
	return fmt.Sprintf("%x", b)
}

func boolPtr(b bool) *bool { return &b }

func jsonOK(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func jsonError(w http.ResponseWriter, err error, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}) //nolint:errcheck
}

var nonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

func (h *Handler) getTask(w http.ResponseWriter, r *http.Request) {
	identity, task, ok := h.authorizedTask(w, r, verbRead)
	if !ok {
		return
	}
	agent, err := h.taskAgent(r.Context(), task)
	if err != nil || agent == nil {
		jsonError(w, fmt.Errorf("Agent unavailable"), 503)
		return
	}
	canDelete, err := h.canDeleteTask(r, identity, task, agent)
	if err != nil {
		jsonError(w, err, 503)
		return
	}
	item := taskDisplay(task)
	item.AgentGitHubUsername = agentGitHubUsername(agent)
	jsonOK(w, taskDetail{taskItem: item, PendingInputs: task.Status.Pending, CanDelete: canDelete, ExternalReferences: taskExternalReferences(task), MCPServers: task.Status.MCPServers, LastTurn: task.Status.LastTurn, LastBuild: task.Status.LastBuild})
}
func (h *Handler) sendPrompt(w http.ResponseWriter, r *http.Request) {
	identity, task, ok := h.authorizedTask(w, r, verbPrompt)
	if !ok {
		return
	}
	var req sendPromptReq
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req) != nil || strings.TrimSpace(req.Body) == "" || len(req.Body) > 16384 {
		jsonError(w, fmt.Errorf("prompt required (up to 16384 bytes)"), 400)
		return
	}
	if req.Model != nil && !reflect.DeepEqual(req.Model, task.Spec.Model) {
		var agent agentsv1alpha1.Agent
		if err := h.Client.Get(r.Context(), client.ObjectKey{Namespace: task.Namespace, Name: task.Spec.AgentRef}, &agent); err != nil {
			jsonError(w, err, 503)
			return
		}
		if err := validModelSelection(&agent, req.Model); err != nil {
			jsonError(w, err, 400)
			return
		}
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var current agentsv1alpha1.Task
			if err := h.mcpReader().Get(r.Context(), client.ObjectKeyFromObject(task), &current); err != nil {
				return err
			}
			if current.UID != task.UID {
				return fmt.Errorf("Task no longer accepts prompts")
			}
			current.Spec.Model = req.Model
			return h.Client.Update(r.Context(), &current)
		})
		if err != nil {
			jsonError(w, err, 503)
			return
		}
	}
	id := r.Header.Get("Idempotency-Key")
	if id == "" {
		id = randHex(16)
	}
	if len(id) > 64 {
		jsonError(w, fmt.Errorf("invalid Idempotency-Key"), 400)
		return
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current agentsv1alpha1.Task
		if err := h.mcpReader().Get(r.Context(), client.ObjectKeyFromObject(task), &current); err != nil {
			return err
		}
		if current.UID != task.UID {
			return fmt.Errorf("Task no longer accepts prompts")
		}
		for _, input := range current.Status.Pending {
			if input.ID == id {
				return nil
			}
		}
		if len(current.Status.Pending) >= 64 {
			return fmt.Errorf("Task already has 64 pending prompts")
		}
		actor := identity.name
		if actor == "" {
			actor = identity.username
		}
		if actor == "" {
			actor = identity.user
		}
		if len(actor) > 512 {
			actor = actor[:512]
		}
		now := metav1.Now()
		// Explicit chat reopens the saved conversation; source wakes alone do not.
		current.Status.Completion = nil
		current.Status.Pending = append(current.Status.Pending, agentsv1alpha1.TaskInput{ID: id, Actor: actor, Text: req.Body, At: now})
		current.Status.LastActivityAt = &now
		return h.Client.Status().Update(r.Context(), &current)
	})
	if err != nil {
		jsonError(w, err, 503)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}
func (h *Handler) stopTurn(w http.ResponseWriter, r *http.Request) {
	identity, task, ok := h.authorizedTask(w, r, verbPrompt)
	if !ok {
		return
	}
	if task.Status.WorkerPodName != "" {
		var pod corev1.Pod
		if err := h.mcpReader().Get(r.Context(), client.ObjectKey{Namespace: task.Namespace, Name: task.Status.WorkerPodName}, &pod); err == nil && string(pod.UID) == task.Status.WorkerPodUID {
			if err := h.Client.Delete(r.Context(), &pod); err != nil {
				jsonError(w, err, 503)
				return
			}
		}
	}
	h.recordUserAction(r, task, identity, "Stop requested")
	jsonOK(w, map[string]bool{"stopped": true})
}
func (h *Handler) recordUserAction(r *http.Request, task *agentsv1alpha1.Task, identity caller, action string) {
	log.FromContext(r.Context()).Info("Task control", "namespace", task.Namespace, "task", task.Name, "actor", identity.user, "action", action)
}
func taskDisplay(task *agentsv1alpha1.Task) taskItem {
	item := taskItem{Name: task.Name, Title: task.Spec.Title, Namespace: task.Namespace, AgentName: task.Spec.AgentRef, Phase: string(task.Status.Phase), Reason: task.Status.Reason, Objective: task.Spec.Objective, WorkerPod: task.Status.WorkerPodName, WorkerPodUID: task.Status.WorkerPodUID, Suspended: task.Spec.Suspend, Completed: task.Status.Completed(), DisabledMCPs: task.Spec.DisabledMCPs, Controls: nonNil(task.Spec.Controls), Compactions: task.Status.Compactions, Model: task.Spec.Model, Pending: len(task.Status.Pending), Wakes: len(task.Status.Wakes), CreatedAt: task.CreationTimestamp.Format(time.RFC3339)}
	if schedule := task.Spec.Schedule; schedule != nil {
		item.Schedule = schedule
		if next, err := schedule.Next(time.Now()); err != nil {
			item.ScheduleError = err.Error()
		} else if !task.Status.Completed() && !next.IsZero() {
			item.NextRunAt = next.UTC().Format(time.RFC3339)
		}
	}
	if task.Status.Phase == agentsv1alpha1.TaskPhaseRunning {
		item.Activity = "starting_runtime"
	} else if task.Status.Phase == agentsv1alpha1.TaskPhasePending {
		item.Activity = "starting_pod"
	} else {
		item.Activity = "stopped"
	}
	if task.Status.LastActivityAt != nil {
		item.LastMessageAt = task.Status.LastActivityAt.Format(time.RFC3339Nano)
	}
	if turn := task.Status.LastTurn; turn != nil {
		item.TurnStartedAt = turn.StartedAt.Format(time.RFC3339Nano)
		item.TurnID = task.Status.WorkerPodUID
		item.Summary = turn.Summary
		if turn.CompletedAt != nil {
			item.LastResultAt = turn.CompletedAt.Format(time.RFC3339Nano)
			item.SummaryAt = item.LastResultAt
		}
	}
	return item
}

// agentPricing collects the Agent's model prices for cost estimates.
func agentPricing(agent *agentsv1alpha1.Agent) map[string]agentsv1alpha1.ModelPrice {
	var prices map[string]agentsv1alpha1.ModelPrice
	for _, provider := range agent.Spec.ModelProviders {
		for _, price := range provider.Pricing {
			if prices == nil {
				prices = map[string]agentsv1alpha1.ModelPrice{}
			}
			prices[price.Model] = price
		}
	}
	return prices
}
