// Package workerauth identifies the current worker Pod of a Task from its
// projected ServiceAccount token, for the operator's Agent MCP and the build
// service alike.
package workerauth

import (
	"context"
	"errors"
	"fmt"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	"github.com/codemowers/agent/operator/internal/mcpserver"
	corev1 "k8s.io/api/core/v1"
	authenticationclient "k8s.io/client-go/kubernetes/typed/authentication/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Scope is a live worker Pod with its current Task and owning Agent.
type Scope struct {
	Task  agentsv1alpha1.Task
	Agent agentsv1alpha1.Agent
	Pod   corev1.Pod
}

// Authenticate accepts only a token bound to a live worker Pod that is its
// Task's current execution, of a Task owned by its Agent.
func Authenticate(ctx context.Context, reviews authenticationclient.AuthenticationV1Interface, reader client.Reader, authorization, audience string) (*Scope, error) {
	user, err := mcpserver.Authenticate(ctx, reviews, authorization, audience)
	if err != nil {
		return nil, errors.New("worker token rejected")
	}
	var podName, podUID string
	namespace, serviceAccount, ok := mcpserver.ServiceAccount(user)
	if !ok {
		return nil, errors.New("service account identity required")
	}
	if extra := user.Extra["authentication.kubernetes.io/pod-name"]; len(extra) == 1 {
		podName = extra[0]
	}
	if extra := user.Extra["authentication.kubernetes.io/pod-uid"]; len(extra) == 1 {
		podUID = extra[0]
	}
	if podName == "" || podUID == "" {
		return nil, errors.New("pod-bound token required")
	}
	var pod corev1.Pod
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: podName}, &pod); err != nil {
		return nil, errors.New("worker pod unavailable")
	}
	if string(pod.UID) != podUID || pod.Spec.ServiceAccountName != serviceAccount {
		return nil, errors.New("worker pod identity invalid")
	}
	// A worker starts calling before the kubelet reports Running.
	if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodPending && pod.Status.Phase != corev1.PodRunning {
		return nil, fmt.Errorf("worker pod finished: phase %s", pod.Status.Phase)
	}
	var task agentsv1alpha1.Task
	for _, owner := range pod.OwnerReferences {
		if owner.APIVersion == agentsv1alpha1.GroupVersion.String() && owner.Kind == "Task" && owner.Controller != nil && *owner.Controller {
			if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: owner.Name}, &task); err != nil {
				return nil, errors.New("owning Task unavailable")
			}
			if task.UID != owner.UID || task.Status.WorkerPodName != pod.Name || task.Status.WorkerPodUID != podUID {
				return nil, errors.New("worker is not current Task execution")
			}
			break
		}
	}
	if task.Name == "" || task.Spec.AgentRef == "" {
		return nil, errors.New("Task owner required")
	}
	var agent agentsv1alpha1.Agent
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: task.Spec.AgentRef}, &agent); err != nil {
		return nil, errors.New("owning Agent unavailable")
	}
	for _, owner := range task.OwnerReferences {
		if owner.APIVersion == agentsv1alpha1.GroupVersion.String() && owner.Kind == "Agent" && owner.UID == agent.UID && owner.Name == agent.Name {
			return &Scope{Task: task, Agent: agent, Pod: pod}, nil
		}
	}
	return nil, errors.New("Agent ownership invalid")
}
