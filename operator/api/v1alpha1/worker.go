package v1alpha1

import (
	"crypto/sha256"
	"fmt"
)

// WorkerServiceAccount names the ServiceAccount of the Agent's worker Pods.
func WorkerServiceAccount(agent *Agent) string {
	if agent.Spec.Template.Spec.ServiceAccountName != "" {
		return agent.Spec.Template.Spec.ServiceAccountName
	}
	return "agent-worker-" + agent.Name
}

// ResourcePrefix starts the names of the Agent's worker Pods and Task PVCs.
func ResourcePrefix(agent *Agent) string {
	if agent.Spec.ResourcePrefix != "" {
		return agent.Spec.ResourcePrefix
	}
	return agent.Name + "-"
}

func ServiceAccountUser(namespace, name string) string {
	return "system:serviceaccount:" + namespace + ":" + name
}

// WorkerPodStem is independent of a Task title or an Agent prefix change.
func WorkerPodStem(task *Task) string {
	sum := sha256.Sum256([]byte(task.UID))
	return fmt.Sprintf("t%x", sum[:6])
}
