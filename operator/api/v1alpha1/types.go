// Package v1alpha1 contains the Agent and Task CRD types for codemowers.ai.
package v1alpha1

import (
	"crypto/sha256"
	"encoding/hex"
	neturl "net/url"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	GroupVersion = schema.GroupVersion{Group: "codemowers.ai", Version: "v1alpha1"}
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=ag
// +kubebuilder:printcolumn:name="Provider",type=string,JSONPath=".spec.model.provider"
// +kubebuilder:printcolumn:name="Model",type=string,JSONPath=".spec.model.name"
// +kubebuilder:printcolumn:name="Tasks",type=integer,JSONPath=".status.taskCount"
// +kubebuilder:printcolumn:name="Suspended",type=boolean,JSONPath=".spec.suspend"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]+$')",message="Agent names are lowercase letters and digits only, so the <name>- prefix of one Agent never matches another's resources"

// Agent defines a privilege domain: which credentials and MCP endpoints worker
// pods may access. Tasks select an Agent through spec.agentRef; the operator
// adds an ownerReference so deleting the Agent cascades to its Tasks.
type Agent struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentSpec   `json:"spec"`
	Status AgentStatus `json:"status,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self.modelProviders.exists(p, p.name == self.model.provider)",message="model.provider must name an entry of modelProviders"
type AgentSpec struct {
	// Title is the Agent's display name in the dashboard; the resource name
	// stays its identity.
	// +kubebuilder:validation:MaxLength=63
	Title string `json:"title,omitempty"`
	// Suspend stops the turns of every Task of the Agent and keeps new ones
	// from starting; prompts and wakes keep accumulating. Each Task keeps its
	// own spec.suspend, so resuming the Agent resumes only Tasks that are not
	// suspended themselves.
	Suspend bool `json:"suspend,omitempty"`
	// CoalesceSeconds is the default minimum time between event-started turns
	// of its Tasks; events within it accumulate as wakes. Chat prompts start a
	// turn at once. Nil defaults to three minutes.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=86400
	CoalesceSeconds *int32 `json:"coalesceSeconds,omitempty"`
	// ResourcePrefix confines the worker ServiceAccount, through the
	// agent-resource-prefix admission policy, to resources named with it and
	// starts the names of worker Pods and Task PVCs. Empty leaves the worker to
	// plain RBAC and names Pods and PVCs "<Agent name>-".
	// +kubebuilder:validation:MaxLength=30
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?-$`
	ResourcePrefix string `json:"resourcePrefix,omitempty"`
	// CredentialSecretRef names the Secret in the Agent's namespace whose keys
	// the worker container receives as environment variables. The model, Git
	// provider and credentialed MCP server tokens are read from fixed keys of
	// it, such as AGENT_MODEL_API_KEY, GH_TOKEN and MCP_<NAME>_TOKEN, unless a
	// credentialKeyRef selects another key of the same Secret.
	CredentialSecretRef CredentialSecretRef `json:"credentialSecretRef"`
	// Instructions describes the Agent's role; it is part of every turn's
	// system prompt.
	// +kubebuilder:validation:MaxLength=4096
	Instructions string `json:"instructions,omitempty"`
	// Resources is copied to each new Task and controls the worker container's
	// requests and limits. If absent, the worker template resources are used.
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// Template is the turn Pod template. The operator:
	//   - deep-copies template and appends workspace PVC and token volumes
	//   - supplies task and model environment to the container named worker
	//   - sets the worker image from the agent-runner-image ConfigMap
	//   - projects the API token and the build service token into the worker
	//   - enforces restartPolicy=Never and hostUsers=false
	//   - defaults serviceAccountName to "agent-worker-<Agent name>" when empty
	// +kubebuilder:validation:XValidation:rule="has(self.spec)",message="template.spec is required"
	Template corev1.PodTemplateSpec `json:"template"`

	// ModelProviders are the Messages API servers Tasks may use, each with
	// its credential key. Tasks choose a model only among these servers.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=name
	ModelProviders []ModelProvider `json:"modelProviders"`

	// Model is the default for Tasks that select none.
	Model ModelSelection `json:"model"`

	// VolumeClaimTemplates become one PVC per Task per entry, mounted by
	// metadata.name.
	VolumeClaimTemplates []VolumeClaimTemplate `json:"volumeClaimTemplates,omitempty"`

	// GitProviders lists the forges workers use. Each provider reads its token
	// from its own key of the credential Secret.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self.all(p, self.filter(q, (has(q.credentialKeyRef) ? q.credentialKeyRef : q.type == 'gitea' ? 'GITEA_TOKEN' : (url(q.serverURL).getHostname() == 'github.com' || url(q.serverURL).getHostname().endsWith('.ghe.com')) ? 'GH_TOKEN' : 'GH_ENTERPRISE_TOKEN') == (has(p.credentialKeyRef) ? p.credentialKeyRef : p.type == 'gitea' ? 'GITEA_TOKEN' : (url(p.serverURL).getHostname() == 'github.com' || url(p.serverURL).getHostname().endsWith('.ghe.com')) ? 'GH_TOKEN' : 'GH_ENTERPRISE_TOKEN')).size() == 1)",message="each Git provider needs its own credential key; set credentialKeyRef on providers sharing a default key"
	GitProviders []GitProvider `json:"gitProviders,omitempty"`

	// Access, when set, alone decides which dashboard users may read this
	// Agent's Tasks, create them and prompt or control them; an empty Access
	// admits nobody. Without it, Kubernetes RBAC get on the Agent decides.
	Access *AgentAccess `json:"access,omitempty"`
}

// AgentAccess names dashboard users by the operator's OIDC issuer identity.
type AgentAccess struct {
	// Users are OIDC subject (sub) claims.
	// +kubebuilder:validation:MaxItems=256
	// +listType=set
	Users []string `json:"users,omitempty"`
	// Groups are OIDC groups claim values.
	// +kubebuilder:validation:MaxItems=256
	// +listType=set
	Groups []string `json:"groups,omitempty"`
}

// Admits reports whether Access names the subject or one of its groups.
func (a *AgentAccess) Admits(subject string, groups []string) bool {
	if subject != "" && slices.Contains(a.Users, subject) {
		return true
	}
	for _, group := range groups {
		if slices.Contains(a.Groups, group) {
			return true
		}
	}
	return false
}

// VolumeClaimTemplate follows StatefulSet's metadata/spec claim shape.
type VolumeClaimTemplate struct {
	Metadata VolumeClaimTemplateMetadata      `json:"metadata"`
	Spec     corev1.PersistentVolumeClaimSpec `json:"spec"`
}

type VolumeClaimTemplateMetadata struct {
	Name        string            `json:"name"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// ModelProvider is an Anthropic Messages API server: the Claude API, or a
// compatible server such as llama.cpp.
type ModelProvider struct {
	// Name identifies the provider within the Agent.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`
	// BaseURL is the server without the /v1/messages path.
	// +kubebuilder:default="https://api.anthropic.com"
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https?://[^/?#@]+(/[^?#]*)?$`
	BaseURL string `json:"baseURL,omitempty"`
	// CredentialKeyRef selects another key of the Agent's credential Secret
	// than AGENT_MODEL_API_KEY.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	CredentialKeyRef string `json:"credentialKeyRef,omitempty"`
	// Pricing lets the dashboard estimate turn and Task cost from token
	// usage. Models without an entry show no cost.
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=model
	Pricing []ModelPrice `json:"pricing,omitempty"`
}

// ModelPrice is a model's price in US dollars per million tokens, as a
// decimal string.
type ModelPrice struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=200
	Model string `json:"model"`
	// +kubebuilder:validation:Pattern=`^[0-9]{1,6}(\.[0-9]{1,6})?$`
	Input string `json:"input"`
	// +kubebuilder:validation:Pattern=`^[0-9]{1,6}(\.[0-9]{1,6})?$`
	Output string `json:"output"`
	// +kubebuilder:validation:Pattern=`^[0-9]{1,6}(\.[0-9]{1,6})?$`
	CacheRead string `json:"cacheRead,omitempty"`
	// +kubebuilder:validation:Pattern=`^[0-9]{1,6}(\.[0-9]{1,6})?$`
	CacheWrite string `json:"cacheWrite,omitempty"`
}

// ModelSelection names a model served by one of the Agent's providers.
type ModelSelection struct {
	// Provider names an entry of the Agent's modelProviders.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Provider string `json:"provider"`
	// Name is the model identifier the provider serves.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:validation:Pattern=`^[^\x00-\x20\x7f]+$`
	Name string `json:"name"`
	// Effort is sent as output_config.effort, the Messages API reasoning
	// effort. Servers that do not read it ignore it.
	// +kubebuilder:validation:Enum=low;medium;high;xhigh;max
	Effort string `json:"effort,omitempty"`
	// ContextTokens is the request context size that triggers compaction.
	// Unset, the worker uses AGENT_CONTEXT_TOKENS or 60% of discovered model
	// capacity, falling back to 200000 for the Claude API and 64000 otherwise.
	// The threshold is capped to reserve response space within model capacity.
	// +kubebuilder:validation:Minimum=8000
	// +kubebuilder:validation:Maximum=2000000
	ContextTokens int32 `json:"contextTokens,omitempty"`
	// ChatTemplateKwargs are sent as chat_template_kwargs, the variables a
	// llama.cpp chat template reads, such as reasoning_effort or
	// enable_thinking. "true" and "false" are sent as booleans. The Claude API
	// rejects the field, so set it only for template-driven servers.
	// +kubebuilder:validation:MaxProperties=8
	// +kubebuilder:validation:XValidation:rule="self.all(k, k.matches('^[a-z_][a-z0-9_]{0,63}$') && size(self[k]) <= 64)",message="chat template variables are snake_case names with values of at most 64 characters"
	ChatTemplateKwargs map[string]string `json:"chatTemplateKwargs,omitempty"`
}

// CredentialSecretRef names a Secret in the Agent's namespace.
type CredentialSecretRef struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	Name string `json:"name"`
}

type GitProvider struct {
	// +kubebuilder:validation:Enum=github;gitea
	Type string `json:"type"`
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https://[^/?#@]+(/[^?#]*)?$`
	ServerURL string `json:"serverURL"`
	// CredentialKeyRef selects another key of the Agent's credential Secret
	// than the provider's default: GH_TOKEN for github.com and *.ghe.com,
	// GH_ENTERPRISE_TOKEN for other GitHub hosts and GITEA_TOKEN for Gitea.
	// The key is also the worker's environment variable name.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	CredentialKeyRef string `json:"credentialKeyRef,omitempty"`
}

// MailboxResourceName names a Mailbox's Pod and Service.
func MailboxResourceName(mailbox string) string {
	base := "agent-mailbox-" + mailbox
	if len(base) <= 63 {
		return base
	}
	sum := sha256.Sum256([]byte(mailbox))
	return base[:56] + "-" + hex.EncodeToString(sum[:3])
}

// MCPEndpoint is an MCP server in a worker's configuration.
type MCPEndpoint struct {
	// Name prefixes the server's tool names and appears in
	// Task.spec.disabledMCPs.
	Name        string `json:"name"`
	URL         string `json:"url"`
	Description string `json:"description,omitempty"`
	TokenFile   string `json:"tokenFile,omitempty"`
	// TokenEnv names the worker environment variable holding the bearer token.
	TokenEnv string `json:"tokenEnv,omitempty"`
}

// WorkerMCPEndpoints returns the operator's agent_operator endpoint followed
// by the advertised servers the worker may use and its Mailboxes. The
// operator runs in the harness namespace; Mailboxes in the Task's namespace.
func WorkerMCPEndpoints(harnessNamespace, namespace string, servers []MCPEndpoint, mailboxes []string) []MCPEndpoint {
	endpoints := make([]MCPEndpoint, 0, len(servers)+len(mailboxes)+1)
	endpoints = append(endpoints, MCPEndpoint{Name: "agent_operator",
		URL:         OperatorMCPURL(harnessNamespace),
		Description: "Set this Task's title and list, create and complete Tasks of this Agent.",
		TokenFile:   WorkerTokenDir + "/agent_operator"})
	endpoints = append(endpoints, servers...)
	// Each Mailbox Pod serves its own MCP and still checks RBAC per call.
	for _, mailbox := range mailboxes {
		endpoints = append(endpoints, MCPEndpoint{Name: "mailbox-" + mailbox,
			URL: MailboxMCPURL(mailbox, namespace), TokenFile: WorkerTokenDir + "/mcp/mailbox-" + mailbox,
			Description: "Read and send this Agent's mail."})
	}
	return endpoints
}

// OperatorMCPURL is the execution-bound Agent MCP endpoint of the operator.
func OperatorMCPURL(harnessNamespace string) string {
	return "http://agent-operator." + harnessNamespace + ".svc.cluster.local:8083/mcp"
}

// OperatorIntakeURL is the base URL of the intake endpoints, which webhook,
// mail, feed and wake callers POST to. It has a Service of its own so that its
// token audience differs from the Agent MCP's.
func OperatorIntakeURL(harnessNamespace string) string {
	return "http://agent-operator-intake." + harnessNamespace + ".svc.cluster.local"
}

// MailboxMCPURL is a Mailbox's MCP endpoint.
func MailboxMCPURL(mailbox, namespace string) string {
	return "http://" + MailboxResourceName(mailbox) + "." + namespace + ".svc.cluster.local:8080/mcp"
}

// ServiceAudience is the projected token audience of an in-cluster service:
// <service>.<namespace>. Each such Service checks tokens on one port only.
func ServiceAudience(url string) string {
	parsed, err := neturl.Parse(url)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return ""
	}
	host, found := strings.CutSuffix(parsed.Hostname(), ".svc.cluster.local")
	if !found {
		host, found = strings.CutSuffix(parsed.Hostname(), ".svc")
	}
	if !found || strings.Count(host, ".") != 1 {
		return ""
	}
	return host
}

// WorkerPort serves a turn's /metrics, and /live to the operator.
const WorkerPort = 9464

// BuilderURL is the build service, which workers call with a token for its
// Service audience to build and deploy their checkout.
func BuilderURL(harnessNamespace string) string {
	return "http://agent-builder." + harnessNamespace + ".svc.cluster.local:8080"
}

// BuilderTokenPath is the worker's projected token for the build service.
const BuilderTokenPath = "builder"

// WorkerTokenDir holds one projected token file per audience a worker uses.
const WorkerTokenDir = "/var/run/agent-tokens"

// WorkerCredentialDir is the worker's memory-backed volume for the gh, tea
// and Git credential files it writes from its credential environment.
const WorkerCredentialDir = "/var/run/agent-credentials"

type AgentStatus struct {
	TaskCount       int                `json:"taskCount,omitempty"`
	Conditions      []metav1.Condition `json:"conditions,omitempty"`
	Forges          []ForgeCapability  `json:"forges,omitempty"`
	ForgesCheckedAt *metav1.Time       `json:"forgesCheckedAt,omitempty"`
	// ForgesObservedProviders is ForgeProvidersHash of the gitProviders the
	// snapshot was probed with, so other spec changes such as suspend keep it
	// current.
	ForgesObservedProviders string `json:"forgesObservedProviders,omitempty"`
}

// ForgeProvidersHash identifies an Agent's gitProviders for its forge snapshot.
func ForgeProvidersHash(agent *Agent) string {
	sum := sha256.New()
	for _, provider := range agent.Spec.GitProviders {
		sum.Write([]byte(provider.Type + "\x00" + provider.ServerURL + "\x00" + provider.CredentialKeyRef + "\x00"))
	}
	return hex.EncodeToString(sum.Sum(nil)[:8])
}

// ForgesCurrent reports whether the forge snapshot reflects the current
// gitProviders.
func ForgesCurrent(agent *Agent) bool {
	return agent.Status.ForgesCheckedAt != nil && agent.Status.ForgesObservedProviders == ForgeProvidersHash(agent)
}

// ForgeCapability is a bounded, non-secret snapshot of one Agent credential's
// visible repositories and repository-creation destinations.
type ForgeCapability struct {
	Type            string             `json:"type"`
	ServerURL       string             `json:"serverURL"`
	Status          string             `json:"status"`
	Detail          string             `json:"detail,omitempty"`
	Login           string             `json:"login,omitempty"`
	RepositoryCount int                `json:"repositoryCount,omitempty"`
	Clipped         bool               `json:"clipped,omitempty"`
	Repositories    []ForgeRepository  `json:"repositories,omitempty"`
	Destinations    []ForgeDestination `json:"destinations,omitempty"`
}

type ForgeRepository struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	Writable bool   `json:"writable,omitempty"`
	Archived bool   `json:"archived,omitempty"`
	Private  bool   `json:"private,omitempty"`
}

type ForgeDestination struct {
	Owner           string `json:"owner"`
	Kind            string `json:"kind"`
	Policy          string `json:"policy"`
	TokenPermission string `json:"tokenPermission"`
	Role            string `json:"role,omitempty"`
	URL             string `json:"url"`
}

// +kubebuilder:object:root=true
type AgentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Agent `json:"items"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=task
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=".status.reason"
// +kubebuilder:printcolumn:name="Pod",type=string,JSONPath=".status.workerPodName"
// +kubebuilder:printcolumn:name="Suspended",type=boolean,JSONPath=".spec.suspend"
// +kubebuilder:printcolumn:name="Schedule",type=string,JSONPath=".spec.schedule.cron",priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// Task is one unit of work of an Agent. Each turn runs in its own Pod on the
// Task's workspace PVC; deleting the Task deletes both.
type Task struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TaskSpec   `json:"spec"`
	Status TaskStatus `json:"status,omitempty"`
}

type TaskSpec struct {
	// AgentRef names the Agent in this Task's namespace. The operator adds the
	// corresponding ownerReference and routing label.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="agentRef is immutable"
	AgentRef string `json:"agentRef"`
	// Objective is the human-readable goal for the worker.
	// +kubebuilder:validation:MaxLength=16384
	// +kubebuilder:validation:XValidation:rule="size(bytes(self)) <= 16384",message="objective must fit in 16384 UTF-8 bytes"
	Objective string `json:"objective"`
	// Title is a short display name for the Task. The worker may set it through
	// the operator's execution-bound Agent MCP; the Task name remains its ID.
	// +kubebuilder:validation:MaxLength=120
	Title string `json:"title,omitempty"`
	// CoalesceSeconds overrides the Agent's minimum time between event-started
	// turns, such as a longer one for an alert fallback Task.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=86400
	CoalesceSeconds *int32 `json:"coalesceSeconds,omitempty"`
	// Resources is the Task's copied or overridden worker requests and limits.
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// Suspend stops the current turn and prevents new ones.
	// +kubebuilder:default=false
	Suspend bool `json:"suspend,omitempty"`

	// RoutingKeys are exact canonical resource URIs scoped to this Task's
	// Agent and namespace. The Task name remains its primary identity.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=1024
	// +listType=set
	RoutingKeys []string `json:"routingKeys,omitempty"`

	// ExternalReferences are starting source links. A matching forge reference
	// selects checkout; later observations belong in status.
	ExternalReferences []ExternalReference `json:"externalReferences,omitempty"`

	// CompletionPolicy defines when the controller considers this Task done.
	CompletionPolicy *CompletionPolicy `json:"completionPolicy,omitempty"`

	// Model overrides the Agent's default model from the next turn on. Its
	// provider must be one the Agent declares.
	Model *ModelSelection `json:"model,omitempty"`

	// DisabledMCPs names MCP endpoints left out of the next turns. The
	// agent_operator endpoint cannot be disabled.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=64
	// +kubebuilder:validation:items:Pattern=`^[a-zA-Z0-9_-]+$`
	// +listType=set
	DisabledMCPs []string `json:"disabledMCPs,omitempty"`

	// Controls names the switches that are on for this Task, such as test,
	// build and deploy; a control not listed is off. Objectives say what each
	// control governs; workers read the current list through get_task.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=32
	// +kubebuilder:validation:items:Pattern=`^[a-z][a-z0-9-]*$`
	// +listType=set
	Controls []string `json:"controls,omitempty"`

	// Schedule wakes the Task at the times a cron expression names, like any
	// other wake: turns still respect coalescing, suspension and completion.
	Schedule *TaskSchedule `json:"schedule,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self.kind == 'repository' ? has(self.repositoryOwner) && has(self.repositoryName) : has(self.id) && size(self.id) > 0",message="repository references name an owner and repository; other kinds need an id"
type ExternalReference struct {
	// +kubebuilder:validation:Enum=github;gitea;slack;alertmanager;imap
	Source          string `json:"source"`
	ServerURL       string `json:"serverURL,omitempty"`
	RepositoryOwner string `json:"repositoryOwner,omitempty"`
	RepositoryName  string `json:"repositoryName,omitempty"`
	WorkspaceID     string `json:"workspaceId,omitempty"`
	ChannelID       string `json:"channelId,omitempty"`
	MailboxRef      string `json:"mailboxRef,omitempty"`
	MailboxUID      string `json:"mailboxUid,omitempty"`
	Folder          string `json:"folder,omitempty"`
	// IMAPThreadID is the optional server-assigned OBJECTID or Gmail thread ID.
	IMAPThreadID string `json:"imapThreadId,omitempty"`
	// Kind repository gives the Task a repository for context and checkout
	// without a specific issue or thread.
	// +kubebuilder:validation:Enum=issue;pull_request;thread;alert;repository
	Kind string `json:"kind"`
	// ID is an issue/PR number, Slack thread_ts, Alertmanager fingerprint,
	// or the RFC Message-ID at the root of an IMAP thread; empty for a
	// repository.
	ID string `json:"id,omitempty"`
}

type CompletionPolicy struct {
	// +kubebuilder:validation:Enum=PullRequestCreated;VerifiedChecks;Approved;Merged
	Milestone      string   `json:"milestone"`
	RequiredChecks []string `json:"requiredChecks,omitempty"`
}

// TaskPhase describes the current lifecycle state of the Task.
// +kubebuilder:validation:Enum=Pending;Running;Waiting;Paused;Completed;Failed
type TaskPhase string

const (
	TaskPhasePending   TaskPhase = "Pending"
	TaskPhaseRunning   TaskPhase = "Running"
	TaskPhaseWaiting   TaskPhase = "Waiting"
	TaskPhasePaused    TaskPhase = "Paused"
	TaskPhaseCompleted TaskPhase = "Completed"
	TaskPhaseFailed    TaskPhase = "Failed"
)

// TaskCompletion records who completed a Task and why.
type TaskCompletion struct {
	// Requested is set by the worker on its own Task; completion follows its
	// turn result.
	Requested   bool         `json:"requested,omitempty"`
	Reason      string       `json:"reason,omitempty"`
	Actor       string       `json:"actor,omitempty"`
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
}

// Completed reports a finished Task.
func (s *TaskStatus) Completed() bool {
	return s.Completion != nil && s.Completion.CompletedAt != nil
}

type TaskStatus struct {
	// Compactions totals the session summaries of every reported turn.
	// +kubebuilder:validation:Minimum=0
	Compactions int64     `json:"compactions,omitempty"`
	Phase       TaskPhase `json:"phase,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	// WorkerPodName and WorkerPodUID name the current or last turn Pod.
	WorkerPodName  string            `json:"workerPodName,omitempty"`
	WorkerPodUID   string            `json:"workerPodUID,omitempty"`
	LastWorkerExit string            `json:"lastWorkerExit,omitempty"`
	WorkspacePVCs  map[string]string `json:"workspacePVCs,omitempty"`
	// Pending holds chat prompts until a turn takes them.
	// +kubebuilder:validation:MaxItems=64
	Pending []TaskInput `json:"pending,omitempty"`
	// Wakes holds routing keys with activity a turn has not taken yet. Only
	// the key and time are kept; the worker reads the activity at its source.
	// +kubebuilder:validation:MaxItems=64
	Wakes []TaskWake `json:"wakes,omitempty"`
	// LastScheduledAt is the latest schedule time recorded as a wake. A run
	// missed while the operator was down is recorded once when it returns.
	LastScheduledAt *metav1.Time `json:"lastScheduledAt,omitempty"`
	// LastEventTurnAt spaces event-started turns by the coalescing window.
	LastEventTurnAt *metav1.Time `json:"lastEventTurnAt,omitempty"`
	// LastActivityAt orders the dashboard Task list: the latest prompt, wake
	// or turn result.
	LastActivityAt *metav1.Time `json:"lastActivityAt,omitempty"`
	LastTurn       *TaskTurn    `json:"lastTurn,omitempty"`
	LastBuild      *TaskBuild   `json:"lastBuild,omitempty"`
	// MCPServers are the endpoint states the latest turn reported.
	// +kubebuilder:validation:MaxItems=32
	MCPServers []MCPEndpointStatus `json:"mcpServers,omitempty"`
	// ExternalReferences are source links collected after Task creation.
	ExternalReferences []ExternalReference `json:"externalReferences,omitempty"`
	// Completion is set when the worker or a closing forge event completes the Task.
	Completion *TaskCompletion    `json:"completion,omitempty"`
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// TaskInput is a chat prompt waiting for a turn.
type TaskInput struct {
	// +kubebuilder:validation:MaxLength=64
	ID string `json:"id"`
	// +kubebuilder:validation:MaxLength=512
	Actor string `json:"actor"`
	// +kubebuilder:validation:MaxLength=16384
	// +kubebuilder:validation:XValidation:rule="size(bytes(self)) <= 16384",message="text must fit in 16384 UTF-8 bytes"
	Text string      `json:"text"`
	At   metav1.Time `json:"at"`
}

// TaskWake records activity on a routing key since the last turn.
type TaskWake struct {
	// +kubebuilder:validation:MaxLength=1024
	Key string `json:"key"`
	// Source names the binding, Mailbox, Feed or caller that reported it.
	// +kubebuilder:validation:MaxLength=253
	Source string      `json:"source"`
	At     metav1.Time `json:"at"`
}

// TaskTurn summarizes the latest turn; the conversation itself is in the
// worker's logs.
type TaskTurn struct {
	StartedAt   metav1.Time  `json:"startedAt"`
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
	// +kubebuilder:validation:MaxLength=200
	Model string `json:"model,omitempty"`
	// Summary is the turn's final answer, bounded.
	// +kubebuilder:validation:MaxLength=8000
	Summary string `json:"summary,omitempty"`
	// +kubebuilder:validation:Enum=credits_exhausted;blocked;failed;stopped
	FailureReason string       `json:"failureReason,omitempty"`
	Metrics       *TurnMetrics `json:"metrics,omitempty"`
}

// TaskBuild summarizes the latest skaffold_run.
type TaskBuild struct {
	// +kubebuilder:validation:Enum=succeeded;failed;blocked
	State string `json:"state"`
	// +kubebuilder:validation:MaxLength=2000
	Error string `json:"error,omitempty"`
	// +kubebuilder:validation:MaxItems=32
	Images      []BuiltImage `json:"images,omitempty"`
	CompletedAt metav1.Time  `json:"completedAt"`
}

type BuiltImage struct {
	// +kubebuilder:validation:MaxLength=512
	Name string `json:"name"`
	// +kubebuilder:validation:MaxLength=1024
	Tag string `json:"tag,omitempty"`
}

type MCPEndpointStatus struct {
	// +kubebuilder:validation:MaxLength=64
	Name string `json:"name"`
	// +kubebuilder:validation:Enum=available;unavailable
	State string `json:"state"`
	// +kubebuilder:validation:MaxLength=120
	Detail string `json:"detail,omitempty"`
	// Title is serverInfo.title, or the formatted implementation name.
	// +kubebuilder:validation:MaxLength=64
	Title string `json:"title,omitempty"`
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=128
	Tools []string `json:"tools,omitempty"`
}

// TurnMetrics contains measurements for one turn.
type TurnMetrics struct {
	// ContextTokens is the latest model request's input including cached tokens,
	// rather than cumulative input usage across the turn.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000000000000
	ContextTokens *int64 `json:"contextTokens,omitempty"`
	// ContextLimit is the effective compaction threshold at the end of this turn.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000000000000
	ContextLimit *int64 `json:"contextLimit,omitempty"`
	// ModelContext is the discovered model capacity, when available.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000000000000
	ModelContext *int64 `json:"modelContext,omitempty"`
	// +kubebuilder:validation:Minimum=0
	DurationMs *int64 `json:"durationMs,omitempty"`
	// +kubebuilder:validation:Minimum=0
	APIDurationMs *int64 `json:"apiDurationMs,omitempty"`
	// +kubebuilder:validation:Minimum=0
	InputTokens *int64 `json:"inputTokens,omitempty"`
	// +kubebuilder:validation:Minimum=0
	OutputTokens *int64 `json:"outputTokens,omitempty"`
	// +kubebuilder:validation:Minimum=0
	CacheReadTokens *int64 `json:"cacheReadTokens,omitempty"`
	// +kubebuilder:validation:Minimum=0
	CacheWriteTokens *int64 `json:"cacheWriteTokens,omitempty"`
	// +kubebuilder:validation:Minimum=0
	ModelCalls *int64 `json:"modelCalls,omitempty"`
	// Compactions counts the session summaries made during the turn.
	// +kubebuilder:validation:Minimum=0
	Compactions *int64 `json:"compactions,omitempty"`
}

// +kubebuilder:object:root=true
type TaskList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Task `json:"items"`
}
