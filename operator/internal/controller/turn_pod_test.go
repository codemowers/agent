package controller

import (
	"testing"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

// A Task picks a model; the Agent alone decides which server and credential
// key that selection reaches.
func TestWorkerUsesSelectedProviderServerAndKey(t *testing.T) {
	agent := &agentsv1alpha1.Agent{Spec: agentsv1alpha1.AgentSpec{
		CredentialSecretRef: agentsv1alpha1.CredentialSecretRef{Name: "dev-credentials"},
		ModelProviders: []agentsv1alpha1.ModelProvider{
			{Name: "gemma", BaseURL: "http://gemma.test"},
			{Name: "qwen", BaseURL: "http://qwen.test", CredentialKeyRef: "QWEN_KEY"},
		},
		Model:    agentsv1alpha1.ModelSelection{Provider: "gemma", Name: "gemma.gguf"},
		Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "worker"}}}},
	}}
	task := &agentsv1alpha1.Task{Spec: agentsv1alpha1.TaskSpec{Model: &agentsv1alpha1.ModelSelection{Provider: "qwen", Name: "qwen.gguf"}}}
	r := &TaskReconciler{}
	pod := r.buildWorkerPod("worker", task, agent, "sa", nil)
	env := map[string]corev1.EnvVar{}
	for _, e := range pod.Spec.Containers[0].Env {
		env[e.Name] = e
	}
	if env["AGENT_MODEL"].Value != "qwen.gguf" || env["AGENT_MODEL_BASE_URL"].Value != "http://qwen.test" || env["AGENT_MODEL_API_KEY"].ValueFrom.SecretKeyRef.Key != "QWEN_KEY" {
		t.Fatalf("model env: %+v %+v %+v", env["AGENT_MODEL"], env["AGENT_MODEL_BASE_URL"], env["AGENT_MODEL_API_KEY"].ValueFrom)
	}
	if podModel(pod) != "qwen.gguf" {
		t.Fatal(podModel(pod))
	}
}
