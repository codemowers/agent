package controller

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	"github.com/codemowers/agent/operator/internal/mcpcatalog"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type AgentReconciler struct {
	client.Client
	APIReader       client.Reader
	Scheme          *runtime.Scheme
	ForgeHTTPClient *http.Client
}

func (r *AgentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var agent agentsv1alpha1.Agent
	if err := r.Get(ctx, req.NamespacedName, &agent); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	var taskList agentsv1alpha1.TaskList
	if err := r.List(ctx, &taskList,
		client.InNamespace(agent.Namespace),
		client.MatchingLabels{"codemowers.ai/agent": agent.Name},
	); err != nil {
		return ctrl.Result{}, fmt.Errorf("list tasks: %w", err)
	}
	probeDue := !agentsv1alpha1.ForgesCurrent(&agent) || agent.Status.TaskCount != len(taskList.Items)
	if agent.Status.TaskCount == len(taskList.Items) && !probeDue {
		return ctrl.Result{}, nil
	}

	patch := client.MergeFrom(agent.DeepCopy())
	agent.Status.TaskCount = len(taskList.Items)
	if probeDue {
		probeCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		agent.Status.Forges = r.probeForges(probeCtx, &agent)
		cancel()
		now := metav1.Now()
		agent.Status.ForgesCheckedAt = &now
		agent.Status.ForgesObservedProviders = agentsv1alpha1.ForgeProvidersHash(&agent)
	}
	if err := r.Status().Patch(ctx, &agent, patch); err != nil {
		return ctrl.Result{}, err
	}

	log.FromContext(ctx).Info("reconciled agent", "tasks", agent.Status.TaskCount)
	return ctrl.Result{}, nil
}

func (r *AgentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&agentsv1alpha1.Agent{}).
		Owns(&agentsv1alpha1.Task{}).
		Complete(r)
}

type TaskReconciler struct {
	client.Client
	APIReader                    client.Reader
	Scheme                       *runtime.Scheme
	WorkerImage                  string
	ImagePullSecrets             []corev1.LocalObjectReference
	KubectlTag, HarnessNamespace string
}

// Reconcile runs reconcileTask and requeues for the Task's next scheduled
// run unless an earlier requeue is due.
func (r *TaskReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var next time.Time
	result, err := r.reconcileTask(ctx, req, &next)
	if err != nil || next.IsZero() || result.Requeue {
		return result, err
	}
	delay := time.Until(next)
	if delay < time.Second {
		delay = time.Second
	}
	if result.RequeueAfter == 0 || delay < result.RequeueAfter {
		result.RequeueAfter = delay
	}
	return result, nil
}

func (r *TaskReconciler) reconcileTask(ctx context.Context, req ctrl.Request, next *time.Time) (ctrl.Result, error) {
	var task agentsv1alpha1.Task
	if err := r.Get(ctx, req.NamespacedName, &task); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !task.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	agent, err := r.ownerAgent(ctx, &task)
	if err != nil {
		return ctrl.Result{}, err
	}
	if changed, err := r.ensureTaskAgentOwnership(ctx, &task, agent); err != nil {
		return ctrl.Result{}, err
	} else if changed {
		return ctrl.Result{Requeue: true}, nil
	}
	if task.Spec.Resources == nil {
		patch := client.MergeFrom(task.DeepCopy())
		task.Spec.Resources = agentsv1alpha1.AgentWorkerResources(agent)
		return ctrl.Result{Requeue: true}, r.Patch(ctx, &task, patch)
	}
	if task.Status.Phase == "" {
		patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
		task.Status.Phase = agentsv1alpha1.TaskPhaseWaiting
		if len(task.Status.Pending) == 0 && len(task.Status.Wakes) == 0 && task.Spec.Objective != "" {
			task.Status.Pending = []agentsv1alpha1.TaskInput{{ID: "objective", Actor: "Objective", Text: task.Spec.Objective, At: metav1.Now()}}
		}
		return ctrl.Result{Requeue: true}, r.Status().Patch(ctx, &task, patch)
	}
	// Suspended Tasks still collect scheduled wakes, like any other wake.
	base := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
	var scheduled bool
	if *next, scheduled = applySchedule(&task, time.Now()); scheduled {
		if err := r.Status().Patch(ctx, &task, base); err != nil {
			return ctrl.Result{}, err
		}
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(task.Namespace), client.MatchingLabels{"codemowers.ai/task": task.Name}); err != nil {
		return ctrl.Result{}, err
	}
	if task.Status.WorkerPodName != "" && !slices.ContainsFunc(pods.Items, func(p corev1.Pod) bool { return p.Name == task.Status.WorkerPodName }) {
		reader := r.APIReader
		if reader == nil {
			reader = r.Client
		}
		var current corev1.Pod
		if err := reader.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: task.Status.WorkerPodName}, &current); err == nil && ownedByTask(&current, &task) {
			pods.Items = append(pods.Items, current)
		} else if err != nil && !errors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
	}
	var active *corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if !ownedByTask(p, &task) {
			continue
		}
		if p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
			active = p
			break
		}
	}
	if task.Spec.Suspend || agent.Spec.Suspend || task.Status.Completed() {
		if active != nil && active.DeletionTimestamp.IsZero() {
			if err := r.Delete(ctx, active); err != nil && !errors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
		}
		return r.setPhase(ctx, &task, agentsv1alpha1.TaskPhasePaused, "Suspended")
	}
	if active != nil {
		if !active.DeletionTimestamp.IsZero() {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
		changed := task.Status.WorkerPodName != active.Name || task.Status.WorkerPodUID != string(active.UID)
		if task.Status.WorkerPodUID != string(active.UID) || task.Status.LastTurn == nil {
			task.Status.LastTurn = &agentsv1alpha1.TaskTurn{StartedAt: active.CreationTimestamp, Model: podModel(active)}
			if len(task.Status.Pending) == 0 {
				at := active.CreationTimestamp
				task.Status.LastEventTurnAt = &at
			}
		}
		task.Status.WorkerPodName = active.Name
		task.Status.WorkerPodUID = string(active.UID)
		phase := agentsv1alpha1.TaskPhaseRunning
		reason := "PodStarted"
		if active.Status.Phase != corev1.PodRunning {
			phase = agentsv1alpha1.TaskPhasePending
			reason = "StartingPod"
		}
		changed = changed || task.Status.Phase != phase || task.Status.Reason != reason
		task.Status.Phase = phase
		task.Status.Reason = reason
		if changed {
			return ctrl.Result{}, r.Status().Patch(ctx, &task, patch)
		}
		return ctrl.Result{}, nil
	}
	// Reconcile a terminal Pod once, including a termination-message fallback.
	if task.Status.WorkerPodUID != "" && task.Status.LastWorkerExit != task.Status.WorkerPodUID {
		patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
		task.Status.LastWorkerExit = task.Status.WorkerPodUID
		failed := false
		found := false
		for _, p := range pods.Items {
			if string(p.UID) == task.Status.WorkerPodUID && p.Status.Phase == corev1.PodFailed {
				failed = true
			}
		}

		for i := range pods.Items {
			p := &pods.Items[i]
			if string(p.UID) != task.Status.WorkerPodUID {
				continue
			}
			found = true
			if task.Status.LastTurn != nil && task.Status.LastTurn.CompletedAt == nil {
				for _, s := range p.Status.ContainerStatuses {
					if s.Name == "worker" && s.State.Terminated != nil {
						var report agentsv1alpha1.TaskTurn
						if json.Unmarshal([]byte(s.State.Terminated.Message), &report) == nil && report.CompletedAt != nil {
							task.Status.LastTurn = &report
						}
					}
				}
				if task.Status.LastTurn.CompletedAt == nil {
					now := metav1.Now()
					task.Status.LastTurn.CompletedAt = &now
					task.Status.LastTurn.FailureReason = "failed"
					task.Status.LastTurn.Summary = workerExitDescription(p)
				}
			}
		}
		if !found && task.Status.LastTurn != nil && task.Status.LastTurn.CompletedAt == nil {
			failed = true
			now := metav1.Now()
			task.Status.LastTurn.CompletedAt = &now
			task.Status.LastTurn.FailureReason = "failed"
			task.Status.LastTurn.Summary = "Turn Pod disappeared before reporting a result"
		}
		if err := r.Status().Patch(ctx, &task, patch); err != nil {
			return ctrl.Result{}, err
		}
		if failed {
			base := client.MergeFrom(task.DeepCopy())
			task.Spec.Suspend = true
			if err := r.Patch(ctx, &task, base); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{Requeue: true}, nil
	}
	retrying := task.Status.Phase == agentsv1alpha1.TaskPhasePaused && task.Status.LastTurn != nil && task.Status.LastTurn.FailureReason != ""
	if len(task.Status.Pending) == 0 && len(task.Status.Wakes) == 0 && !retrying {
		return r.setPhase(ctx, &task, agentsv1alpha1.TaskPhaseWaiting, "AwaitingInput")
	}
	if len(task.Status.Pending) == 0 && task.Status.LastEventTurnAt != nil {
		delay := time.Until(task.Status.LastEventTurnAt.Add(agentsv1alpha1.CoalesceWindow(&task, agent)))
		if delay > 0 {
			return ctrl.Result{RequeueAfter: delay}, nil
		}
	}
	if r.WorkerImage == "" {
		return ctrl.Result{}, fmt.Errorf("runner image is not configured")
	}
	if err := r.ensureWorkspacePVCs(ctx, &task, agent); err != nil {
		return ctrl.Result{}, err
	}
	sa := agentsv1alpha1.WorkerServiceAccount(agent)
	mailboxes, ok := r.authorizedMailboxes(ctx, agent, task.Namespace, sa)
	if !ok {
		return ctrl.Result{}, fmt.Errorf("Mailbox attachment discovery incomplete")
	}
	servers, ok := r.authorizedMCPServers(ctx, task.Namespace, sa)
	if !ok {
		return ctrl.Result{}, fmt.Errorf("MCP attachment discovery incomplete")
	}
	if _, _, err := agent.TaskModel(&task); err != nil {
		return r.setPhase(ctx, &task, agentsv1alpha1.TaskPhasePending, "UnknownModelProvider")
	}
	pod := r.buildWorkerPod(workerPodName(agentsv1alpha1.ResourcePrefix(agent), agentsv1alpha1.WorkerPodStem(&task), randSuffix()), &task, agent, sa, mailboxes, servers...)
	r.pinKubectlImages(pod)
	if err := r.Create(ctx, pod); err != nil {
		return ctrl.Result{}, err
	}
	patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
	now := metav1.Now()
	task.Status.WorkerPodName = pod.Name
	task.Status.WorkerPodUID = string(pod.UID)
	task.Status.LastTurn = &agentsv1alpha1.TaskTurn{StartedAt: now, Model: podModel(pod)}
	task.Status.Phase = agentsv1alpha1.TaskPhasePending
	task.Status.Reason = "StartingPod"
	if len(task.Status.Pending) == 0 {
		task.Status.LastEventTurnAt = &now
	}
	return ctrl.Result{}, r.Status().Patch(ctx, &task, patch)
}
func (r *TaskReconciler) setPhase(ctx context.Context, task *agentsv1alpha1.Task, phase agentsv1alpha1.TaskPhase, reason string) (ctrl.Result, error) {
	if task.Status.Phase == phase && task.Status.Reason == reason {
		return ctrl.Result{}, nil
	}
	patch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
	task.Status.Phase = phase
	task.Status.Reason = reason
	return ctrl.Result{}, r.Status().Patch(ctx, task, patch)
}
func (r *TaskReconciler) ensureWorkspacePVCs(ctx context.Context, task *agentsv1alpha1.Task, agent *agentsv1alpha1.Agent) error {
	if task.Status.WorkspacePVCs == nil {
		task.Status.WorkspacePVCs = make(map[string]string)
	}
	taskUID8 := string(task.UID)[:min(len(task.UID), 8)]
	patch := client.MergeFrom(task.DeepCopy())
	changed := false
	for _, tmpl := range agent.Spec.VolumeClaimTemplates {
		name := tmpl.Metadata.Name
		if name == "" {
			return fmt.Errorf("volumeClaimTemplates metadata.name is required")
		}
		if _, exists := task.Status.WorkspacePVCs[name]; exists {
			continue
		}
		pvcName := agentsv1alpha1.ResourcePrefix(agent) + name + "-" + taskUID8
		spec := tmpl.Spec.DeepCopy()
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:            pvcName,
				Namespace:       task.Namespace,
				Labels:          mergeManagedLabels(tmpl.Metadata.Labels, task, agent),
				Annotations:     tmpl.Metadata.Annotations,
				OwnerReferences: []metav1.OwnerReference{taskOwnerRef(task)},
			},
			Spec: *spec,
		}
		if err := r.Create(ctx, pvc); err != nil {
			if !errors.IsAlreadyExists(err) {
				return fmt.Errorf("create workspace PVC %q: %w", name, err)
			}
			var existing corev1.PersistentVolumeClaim
			if err := r.Get(ctx, client.ObjectKeyFromObject(pvc), &existing); err != nil {
				return err
			}
			owner := metav1.GetControllerOf(&existing)
			if owner == nil || owner.UID != task.UID {
				return fmt.Errorf("workspace PVC name collision: %s", pvcName)
			}
		}
		task.Status.WorkspacePVCs[name] = pvcName
		changed = true
	}
	if changed {
		return r.Status().Patch(ctx, task, patch)
	}
	return nil
}

// Replace only a worker that has never started and is stuck pulling an old
// image. Pod updates are unsafe here because admission may inject pull Secrets
// on UPDATE, which Kubernetes rejects as an immutable field change.

func (r *TaskReconciler) ownerAgent(ctx context.Context, task *agentsv1alpha1.Task) (*agentsv1alpha1.Agent, error) {
	if task.Spec.AgentRef == "" {
		return nil, fmt.Errorf("task %s/%s has no spec.agentRef", task.Namespace, task.Name)
	}
	var agent agentsv1alpha1.Agent
	if err := r.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: task.Spec.AgentRef}, &agent); err != nil {
		return nil, fmt.Errorf("get referenced Agent %s: %w", task.Spec.AgentRef, err)
	}
	return &agent, nil
}

func (r *TaskReconciler) ensureTaskAgentOwnership(ctx context.Context, task *agentsv1alpha1.Task, agent *agentsv1alpha1.Agent) (bool, error) {
	owner := metav1.GetControllerOf(task)
	if owner != nil && (owner.APIVersion != agentsv1alpha1.GroupVersion.String() || owner.Kind != "Agent" || owner.Name != agent.Name || owner.UID != agent.UID) {
		return false, fmt.Errorf("task %s/%s controller owner does not match spec.agentRef", task.Namespace, task.Name)
	}
	matchingRef := -1
	for i, ref := range task.OwnerReferences {
		if ref.APIVersion != agentsv1alpha1.GroupVersion.String() || ref.Kind != "Agent" {
			continue
		}
		if ref.Name != agent.Name || ref.UID != agent.UID {
			return false, fmt.Errorf("task %s/%s Agent owner does not match spec.agentRef", task.Namespace, task.Name)
		}
		matchingRef = i
	}
	if owner != nil && task.Labels["codemowers.ai/agent"] == agent.Name {
		return false, nil
	}
	patch := client.MergeFrom(task.DeepCopy())
	if matchingRef < 0 {
		task.OwnerReferences = append(task.OwnerReferences, metav1.OwnerReference{
			APIVersion: agentsv1alpha1.GroupVersion.String(), Kind: "Agent", Name: agent.Name, UID: agent.UID,
			Controller: boolPtr(true), BlockOwnerDeletion: boolPtr(true),
		})
	} else if owner == nil {
		task.OwnerReferences[matchingRef].Controller = boolPtr(true)
		task.OwnerReferences[matchingRef].BlockOwnerDeletion = boolPtr(true)
	}
	if task.Labels == nil {
		task.Labels = make(map[string]string)
	}
	task.Labels["codemowers.ai/agent"] = agent.Name
	if err := r.Patch(ctx, task, patch); err != nil {
		return false, fmt.Errorf("set Task Agent ownership: %w", err)
	}
	return true, nil
}

func workerResources(task *agentsv1alpha1.Task, agent *agentsv1alpha1.Agent) *corev1.ResourceRequirements {
	if task.Spec.Resources != nil {
		return task.Spec.Resources.DeepCopy()
	}
	return agentsv1alpha1.AgentWorkerResources(agent)
}

func withImagePullSecrets(existing, extra []corev1.LocalObjectReference) []corev1.LocalObjectReference {
	result := append([]corev1.LocalObjectReference(nil), existing...)
	for _, secret := range extra {
		if !slices.Contains(result, secret) {
			result = append(result, secret)
		}
	}
	return result
}

func checkoutEnvironment(task *agentsv1alpha1.Task, agent *agentsv1alpha1.Agent) []corev1.EnvVar {
	for _, ref := range task.Spec.ExternalReferences {
		if ref.RepositoryOwner == "" || ref.RepositoryName == "" {
			continue
		}
		serverURL := strings.TrimRight(ref.ServerURL, "/")
		if serverURL == "" && ref.Source == "github" {
			serverURL = "https://github.com"
		}
		for _, provider := range agent.Spec.GitProviders {
			if provider.Type != ref.Source || strings.TrimRight(provider.ServerURL, "/") != serverURL {
				continue
			}
			return []corev1.EnvVar{
				{Name: "AGENT_FORGE_PROVIDER", Value: provider.Type},
				{Name: "AGENT_FORGE_URL", Value: serverURL},
				{Name: "AGENT_REPOSITORY", Value: ref.RepositoryOwner + "/" + ref.RepositoryName},
				{Name: "AGENT_FORGE_TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: agentsv1alpha1.CredentialSecret(agent)}, Key: agentsv1alpha1.GitProviderTokenKey(provider)}}},
			}
		}
	}
	return nil
}

func workerExitDescription(pod *corev1.Pod) string {
	if pod.Status.Phase != corev1.PodFailed {
		return "Worker " + pod.Name + " exited"
	}
	verb := "failed"
	detail := pod.Status.Reason
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name != "worker" || status.State.Terminated == nil {
			continue
		}
		terminated := status.State.Terminated
		if terminated.Reason != "" {
			detail = terminated.Reason
		}
		if detail == "" {
			detail = "exit"
		}
		detail += fmt.Sprintf(" (exit code %d)", terminated.ExitCode)
		break
	}
	if detail == "" {
		return "Worker " + pod.Name + " " + verb
	}
	return "Worker " + pod.Name + " " + verb + ": " + detail
}

// authorizedMailboxes lists the namespace's Mailboxes on which the worker
// ServiceAccount holds the send or read verb, sorted, and whether every
// lookup succeeded. RBAC is the only attachment knob; an RBAC change replaces
// a running worker between turns.

func (r *TaskReconciler) authorizedMailboxes(ctx context.Context, agent *agentsv1alpha1.Agent, namespace, sa string) ([]string, bool) {
	return mcpcatalog.AuthorizedMailboxes(ctx, r.Client, agent, namespace, sa)
}

func (r *TaskReconciler) authorizedMCPServers(ctx context.Context, namespace, sa string) ([]mcpServer, bool) {
	return mcpcatalog.AuthorizedServers(ctx, r.Client, namespace, sa)
}

// KubectlTag returns the release part of an API server version, such as
// v1.36.5 for v1.36.5+k3s1, since image tags cannot carry build metadata.

func KubectlTag(gitVersion string) (string, error) {
	tag := regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+`).FindString(gitVersion)
	if tag == "" {
		return "", fmt.Errorf("unrecognized API server version %q", gitVersion)
	}
	return tag, nil
}

// pinKubectlImages tags image volumes such as registry.k8s.io/kubectl, given
// without a tag or digest, with the API server's version, so workers get a
// kubectl matching the cluster they run in.

func (r *TaskReconciler) pinKubectlImages(pod *corev1.Pod) {
	for i := range pod.Spec.Volumes {
		if image := pod.Spec.Volumes[i].Image; image != nil && strings.HasSuffix(image.Reference, "/kubectl") {
			image.Reference += ":" + r.KubectlTag
		}
	}
}

func mergeManagedLabels(labels map[string]string, task *agentsv1alpha1.Task, agent *agentsv1alpha1.Agent) map[string]string {
	out := make(map[string]string, len(labels)+2)
	for key, value := range labels {
		out[key] = value
	}
	out["codemowers.ai/task"] = task.Name
	out["codemowers.ai/agent"] = agent.Name
	return out
}

func (r *TaskReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&agentsv1alpha1.Task{}).
		Watches(&agentsv1alpha1.Agent{}, handler.EnqueueRequestsFromMapFunc(r.tasksForAgent),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&corev1.Pod{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Complete(r)
}

func (r *TaskReconciler) tasksForAgent(ctx context.Context, object client.Object) []reconcile.Request {
	agent, ok := object.(*agentsv1alpha1.Agent)
	if !ok {
		return nil
	}
	var tasks agentsv1alpha1.TaskList
	if err := r.List(ctx, &tasks, client.InNamespace(agent.Namespace), client.MatchingLabels{"codemowers.ai/agent": agent.Name}); err != nil {
		log.FromContext(ctx).Error(err, "list Agent tasks for worker configuration update", "agent", agent.Name)
		return nil
	}
	requests := make([]reconcile.Request, 0, len(tasks.Items))
	for _, task := range tasks.Items {
		for _, owner := range task.OwnerReferences {
			if owner.Kind == "Agent" && owner.APIVersion == agentsv1alpha1.GroupVersion.String() && owner.UID == agent.UID {
				requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&task)})
				break
			}
		}
	}
	return requests
}

func taskOwnerRef(task *agentsv1alpha1.Task) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion:         agentsv1alpha1.GroupVersion.String(),
		Kind:               "Task",
		Name:               task.Name,
		UID:                task.UID,
		BlockOwnerDeletion: boolPtr(true),
		Controller:         boolPtr(true),
	}
}

func ownedByTask(pod *corev1.Pod, task *agentsv1alpha1.Task) bool {
	for _, owner := range pod.OwnerReferences {
		if owner.APIVersion == agentsv1alpha1.GroupVersion.String() && owner.Kind == "Task" &&
			owner.Name == task.Name && owner.UID == task.UID {
			return true
		}
	}
	return false
}

func boolPtr(b bool) *bool { return &b }

func int64Ptr(n int64) *int64 { return &n }

func resourcePtr(quantity string) *resource.Quantity {
	value := resource.MustParse(quantity)
	return &value
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func randSuffix() string {
	b := make([]byte, 4)
	rand.Read(b)
	return fmt.Sprintf("%x", b)
}

// workerPodName starts with the Agent's name prefix and leaves room for a Task
// prefix and a fresh incarnation ID on every worker restart.

func workerPodName(prefix, taskName, incarnation string) string {
	taskPrefix := strings.TrimRight(taskName[:min(13, len(taskName))], "-")
	if maxPrefixLength := 63 - len(taskPrefix) - len("-") - len(incarnation); len(prefix) > maxPrefixLength {
		prefix = strings.TrimRight(prefix[:maxPrefixLength-1], "-") + "-"
	}
	return prefix + taskPrefix + "-" + incarnation
}

type mcpServer = mcpcatalog.Server
