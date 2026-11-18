package api

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	authv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestTaskContextUsesWorkerGrantsAndOnlyExposesPurposes(t *testing.T) {
	scheme := runtime.NewScheme()
	agentsv1alpha1.AddToScheme(scheme)
	authv1.AddToScheme(scheme)
	agent := &agentsv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "developer", Namespace: "agents"}}
	browser := &agentsv1alpha1.MCPServer{ObjectMeta: metav1.ObjectMeta{Name: "browser", Namespace: "agents", Annotations: map[string]string{"kubernetes.io/description": "Inspect web pages for requested browser checks."}}, Spec: agentsv1alpha1.MCPServerSpec{URL: "http://private.demo.svc/mcp"}}
	secret := &agentsv1alpha1.ClusterMCPServer{ObjectMeta: metav1.ObjectMeta{Name: "denied", Annotations: map[string]string{"kubernetes.io/description": "must not appear"}}, Spec: agentsv1alpha1.MCPServerSpec{URL: "https://sensitive.example/mcp"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(agent, browser, secret).WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if review, ok := obj.(*authv1.SubjectAccessReview); ok {
			if review.Spec.User != "system:serviceaccount:agents:"+agentsv1alpha1.WorkerServiceAccount(agent) {
				t.Fatal("context used a different principal")
			}
			review.Status.Allowed = review.Spec.ResourceAttributes.Name == "browser"
			return nil
		}
		return c.Create(ctx, obj, opts...)
	}}).Build()
	h := &Handler{Client: c, Verifier: fakeVerifier{}, Reviewer: fakeReviewer{}, HarnessNamespace: "harness"}
	request := httptest.NewRequest("GET", "/api/agents/agents/developer/task-context", nil)
	request.Header.Set("Authorization", "Bearer valid")
	response := httptest.NewRecorder()
	h.routes().ServeHTTP(response, request)
	body := response.Body.String()
	if response.Code != 200 || !strings.Contains(body, "Inspect web pages") || strings.Contains(body, "private.demo") || strings.Contains(body, "must not appear") {
		t.Fatalf("%d %s", response.Code, body)
	}
	if taskGoalText("Goal:\n\n\nAvailable MCP servers:\n- browser: purpose") != "" {
		t.Fatal("MCP context counted as a goal")
	}
}
