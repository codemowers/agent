package controller

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (r *TaskReconciler) buildWorkerPod(name string, task *agentsv1alpha1.Task, agent *agentsv1alpha1.Agent, sa string, mailboxes []string, servers ...mcpServer) *corev1.Pod {
	ps := agent.Spec.Template.Spec.DeepCopy()
	ps.RestartPolicy = corev1.RestartPolicyNever
	ps.HostUsers = boolPtr(false)
	ps.AutomountServiceAccountToken = boolPtr(false)
	ps.ServiceAccountName = sa
	ps.ImagePullSecrets = withImagePullSecrets(ps.ImagePullSecrets, r.ImagePullSecrets)
	for _, tmpl := range agent.Spec.VolumeClaimTemplates {
		if pvc := task.Status.WorkspacePVCs[tmpl.Metadata.Name]; pvc != "" {
			ps.Volumes = append(ps.Volumes, corev1.Volume{Name: tmpl.Metadata.Name, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc}}})
		}
	}
	if len(agent.Spec.VolumeClaimTemplates) == 0 {
		ps.Volumes = append(ps.Volumes, corev1.Volume{Name: "workspace", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	}
	token := func(audience, path string) corev1.VolumeProjection {
		return corev1.VolumeProjection{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Audience: audience, Path: path, ExpirationSeconds: int64Ptr(3600)}}
	}
	tokens := []corev1.VolumeProjection{token(agentsv1alpha1.ServiceAudience(agentsv1alpha1.OperatorMCPURL(r.HarnessNamespace)), "agent_operator")}
	endpoints := []agentsv1alpha1.MCPEndpoint{}
	for _, server := range servers {
		if slices.Contains(task.Spec.DisabledMCPs, server.Name) {
			continue
		}
		e := agentsv1alpha1.MCPEndpoint{Name: server.Name, URL: server.URL, Description: server.Description}
		if server.Credential {
			e.TokenEnv = agentsv1alpha1.MCPTokenEnv(server.Name)
		} else if server.Audience != "" {
			e.TokenFile = agentsv1alpha1.WorkerTokenDir + "/mcp/" + server.Name
			tokens = append(tokens, token(server.Audience, "mcp/"+server.Name))
		}
		endpoints = append(endpoints, e)
	}
	var selectedMailboxes []string
	for _, mailbox := range mailboxes {
		if slices.Contains(task.Spec.DisabledMCPs, "mailbox-"+mailbox) {
			continue
		}
		selectedMailboxes = append(selectedMailboxes, mailbox)
		tokens = append(tokens, token(agentsv1alpha1.ServiceAudience(agentsv1alpha1.MailboxMCPURL(mailbox, task.Namespace)), "mcp/mailbox-"+mailbox))
	}
	endpoints = agentsv1alpha1.WorkerMCPEndpoints(r.HarnessNamespace, task.Namespace, endpoints, selectedMailboxes)
	tokens = append(tokens, token(agentsv1alpha1.ServiceAudience(agentsv1alpha1.BuilderURL(r.HarnessNamespace)), agentsv1alpha1.BuilderTokenPath))
	endpointJSON, _ := json.Marshal(endpoints)
	providerJSON, _ := json.Marshal(agent.Spec.ModelProviders)
	provider, model, _ := agent.TaskModel(task)
	liveToken := randSuffix() + randSuffix() + randSuffix() + randSuffix()
	managed := []corev1.EnvVar{
		{Name: "TASK_NAME", Value: task.Name}, {Name: "TASK_UID", Value: string(task.UID)}, {Name: "TASK_NAMESPACE", Value: task.Namespace},
		{Name: "AGENT_WORKER_POD_UID", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}},
		{Name: "AGENT_NAME", Value: agent.Name}, {Name: "AGENT_RESOURCE_PREFIX", Value: agent.Spec.ResourcePrefix},
		{Name: "AGENT_INSTRUCTIONS", Value: agent.Spec.Instructions}, {Name: "AGENT_TASK_OBJECTIVE", Value: task.Spec.Objective},
		{Name: "AGENT_MODEL_PROVIDER", Value: provider.Name}, {Name: "AGENT_MODEL_PROVIDERS", Value: string(providerJSON)},
		{Name: "AGENT_MODEL", Value: model.Name}, {Name: "AGENT_MODEL_BASE_URL", Value: provider.BaseURL},
		{Name: "AGENT_MODEL_EFFORT", Value: model.Effort}, {Name: "AGENT_MODEL_TEMPLATE_KWARGS", Value: templateKwargs(model.ChatTemplateKwargs)},
		{Name: "AGENT_MODEL_CONTEXT_TOKENS", Value: contextTokens(model.ContextTokens)},
		{Name: "AGENT_MODEL_API_KEY", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: agentsv1alpha1.CredentialSecret(agent)}, Key: agentsv1alpha1.ModelCredentialKey(provider)}}},
		{Name: "AGENT_MCP_ENDPOINTS", Value: string(endpointJSON)},
		{Name: "AGENT_OPERATOR_MCP_URL", Value: agentsv1alpha1.OperatorMCPURL(r.HarnessNamespace)},
		{Name: "AGENT_OPERATOR_MCP_TOKEN_FILE", Value: agentsv1alpha1.WorkerTokenDir + "/agent_operator"},
		{Name: "AGENT_BUILDER_URL", Value: agentsv1alpha1.BuilderURL(r.HarnessNamespace)},
		{Name: "AGENT_CREDENTIAL_DIR", Value: agentsv1alpha1.WorkerCredentialDir}, {Name: "AGENT_LIVE_TOKEN", Value: liveToken},
	}
	for i, configured := range agent.Spec.ModelProviders {
		managed = append(managed, corev1.EnvVar{Name: fmt.Sprintf("AGENT_MODEL_PROVIDER_KEY_%d", i), ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: agentsv1alpha1.CredentialSecret(agent)}, Key: agentsv1alpha1.ModelCredentialKey(configured)}}})
	}
	managed = append(managed, forgeCredentialEnv(agent)...)
	managed = append(managed, checkoutEnvironment(task, agent)...)
	for i := range ps.Containers {
		c := &ps.Containers[i]
		if c.Name != "worker" {
			continue
		}
		c.Image = r.WorkerImage
		c.Command = []string{"/usr/local/bin/agent-worker"}
		c.Args = nil
		c.Resources = *workerResources(task, agent)
		names := map[string]bool{}
		for _, e := range managed {
			names[e.Name] = true
		}
		env := []corev1.EnvVar{}
		for _, e := range c.Env {
			if !names[e.Name] {
				env = append(env, e)
			}
		}
		c.Env = append(env, managed...)
		c.EnvFrom = append(c.EnvFrom, corev1.EnvFromSource{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: agentsv1alpha1.CredentialSecret(agent)}}})
		if len(agent.Spec.VolumeClaimTemplates) == 0 {
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "workspace", MountPath: "/workspace"})
		}
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "agent-tokens", MountPath: agentsv1alpha1.WorkerTokenDir, ReadOnly: true}, corev1.VolumeMount{Name: "agent-credentials", MountPath: agentsv1alpha1.WorkerCredentialDir})
		c.ReadinessProbe = nil
		c.Ports = []corev1.ContainerPort{{Name: "metrics", ContainerPort: agentsv1alpha1.WorkerPort}}
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "cluster-access", MountPath: "/var/run/secrets/kubernetes.io/serviceaccount", ReadOnly: true})
	}
	ps.Volumes = append(ps.Volumes,
		corev1.Volume{Name: "agent-tokens", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: tokens}}},
		corev1.Volume{Name: "agent-credentials", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: resourcePtr("1Mi")}}},
		corev1.Volume{Name: "cluster-access", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
			token("", "token"),
			{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"}, Items: []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}}},
			{DownwardAPI: &corev1.DownwardAPIProjection{Items: []corev1.DownwardAPIVolumeFile{{Path: "namespace", FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.namespace"}}}}},
		}}}},
	)
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: task.Namespace, Labels: mergeManagedLabels(agent.Spec.Template.Labels, task, agent), Annotations: agent.Spec.Template.Annotations, OwnerReferences: []metav1.OwnerReference{taskOwnerRef(task)}}, Spec: *ps}
}

// podModel is the model a worker Pod was started with.
func podModel(pod *corev1.Pod) string {
	for _, c := range pod.Spec.Containers {
		if c.Name != "worker" {
			continue
		}
		for _, e := range c.Env {
			if e.Name == "AGENT_MODEL" {
				return e.Value
			}
		}
	}
	return ""
}

// templateKwargs encodes chat template variables for the worker; empty when none.
func templateKwargs(kwargs map[string]string) string {
	if len(kwargs) == 0 {
		return ""
	}
	data, _ := json.Marshal(kwargs)
	return string(data)
}

// contextTokens is the selection's compaction threshold; empty uses the
// worker's default for the provider.
func contextTokens(n int32) string {
	if n <= 0 {
		return ""
	}
	return strconv.Itoa(int(n))
}
