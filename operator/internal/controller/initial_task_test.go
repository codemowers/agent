package controller

import (
	"context"
	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	"io"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"net/http"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestTaskPolicyVerifiesCurrentAssignee(t *testing.T) {
	scheme := runtime.NewScheme()
	agentsv1alpha1.AddToScheme(scheme)
	corev1.AddToScheme(scheme)
	a := &agentsv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "dev", Namespace: "team", UID: "agent"}, Spec: agentsv1alpha1.AgentSpec{CredentialSecretRef: agentsv1alpha1.CredentialSecretRef{Name: "dev-credentials"}, GitProviders: []agentsv1alpha1.GitProvider{{Type: "github", ServerURL: "https://forge.test"}}}}
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "dev-credentials", Namespace: "team"}, Data: map[string][]byte{"GH_ENTERPRISE_TOKEN": []byte("token")}}
	p := &agentsv1alpha1.TaskPolicy{ObjectMeta: metav1.ObjectMeta{Name: "assigned", Namespace: "team"}, Spec: agentsv1alpha1.TaskPolicySpec{AgentRef: "dev", KeyPrefix: "https://forge.test/org", Verify: "forgeAssignment"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(a, s, p).WithStatusSubresource(&agentsv1alpha1.Task{}).Build()
	assigned := false
	intake := Intake{Client: c, APIReader: c, HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Error("missing configured credential")
		}
		body := `{"login":"bot"}`
		if strings.Contains(r.URL.Path, "/issues/") {
			body = `{"state":"open","title":"Fix","html_url":"https://forge.test/org/repo/issues/7","assignees":[]}`
			if assigned {
				body = strings.Replace(body, `"assignees":[]`, `"assignees":[{"login":"bot"}]`, 1)
			}
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})}}
	event := intakeEvent{Namespace: "team", Source: "github", Type: "issues.assigned", Key: "https://forge.test/org/repo/issues/7"}
	created, err := intake.createTaskByPolicy(context.Background(), a, event)
	if err != nil || created {
		t.Fatal(created, err)
	}
	assigned = true
	created, err = intake.createTaskByPolicy(context.Background(), a, event)
	if err != nil || !created {
		t.Fatal(created, err)
	}
	var tasks agentsv1alpha1.TaskList
	c.List(context.Background(), &tasks)
	if len(tasks.Items) != 1 || len(tasks.Items[0].Spec.ExternalReferences) != 1 {
		t.Fatal(tasks)
	}
}
func TestEquallySpecificTaskPoliciesCreateNothing(t *testing.T) {
	scheme := runtime.NewScheme()
	agentsv1alpha1.AddToScheme(scheme)
	a := &agentsv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "dev", Namespace: "team", UID: "agent"}}
	p := &agentsv1alpha1.TaskPolicy{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "team"}, Spec: agentsv1alpha1.TaskPolicySpec{AgentRef: "dev", KeyPrefix: "https://forge.test/org", Verify: "none"}}
	other := p.DeepCopy()
	other.Name = "b"
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(a, p, other).Build()
	i := Intake{Client: c, APIReader: c}
	created, err := i.createTaskByPolicy(context.Background(), a, intakeEvent{Namespace: "team", Key: "https://forge.test/org/repo"})
	if err != nil || created {
		t.Fatal(created, err)
	}
}
