package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	"github.com/codemowers/agent/operator/internal/rabbitmq"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type promptPublisher struct{ publish func(rabbitmq.PromptMessage) }

func (*promptPublisher) DeclareQueue(string) error      { return nil }
func (*promptPublisher) DeclareProbeQueue(string) error { return nil }
func (p *promptPublisher) Publish(_ context.Context, _ string, msg rabbitmq.PromptMessage) error {
	p.publish(msg)
	return nil
}

func TestPromptInspectionAuthenticatesBothEndsAndStreamsOnlyOwningExecution(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	yes := true
	agent := &agentsv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "developer", Namespace: "team", UID: types.UID("agent-uid")}}
	task := &agentsv1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "task", Namespace: "team", UID: types.UID("task-uid"),
		OwnerReferences: []metav1.OwnerReference{{APIVersion: agentsv1alpha1.GroupVersion.String(), Kind: "Agent", Name: agent.Name, UID: agent.UID}}},
		Spec: agentsv1alpha1.TaskSpec{AgentRef: agent.Name}, Status: agentsv1alpha1.TaskStatus{
			Phase: agentsv1alpha1.TaskPhaseRunning, WorkerPodName: "worker", WorkerPodUID: "pod-uid", TurnID: "turn"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "team", UID: types.UID("pod-uid"),
		OwnerReferences: []metav1.OwnerReference{{APIVersion: agentsv1alpha1.GroupVersion.String(), Kind: "Task", Name: task.Name, UID: task.UID, Controller: &yes}}},
		Spec: corev1.PodSpec{ServiceAccountName: "worker-sa"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(agent, task, pod).Build()
	kube := kubefake.NewSimpleClientset()
	kube.PrependReactor("create", "tokenreviews", func(action ktesting.Action) (bool, runtime.Object, error) {
		request := action.(ktesting.CreateAction).GetObject().(*authenticationv1.TokenReview)
		if len(request.Spec.Audiences) != 1 || request.Spec.Audiences[0] != "agent-operator.harness" {
			t.Error("wrong token audience")
		}
		return true, &authenticationv1.TokenReview{Status: authenticationv1.TokenReviewStatus{Authenticated: request.Spec.Token == "worker-token",
			User: authenticationv1.UserInfo{Username: "system:serviceaccount:team:worker-sa", Extra: map[string]authenticationv1.ExtraValue{
				"authentication.kubernetes.io/pod-name": {"worker"}, "authentication.kubernetes.io/pod-uid": {"pod-uid"}}}}}, nil
	})
	h := &Handler{Client: store, Verifier: fakeVerifier{}, Reviewer: fakeReviewer{}, PodIP: "fd10::123", HarnessNamespace: "harness", TokenReviews: kube.AuthenticationV1()}
	callback := func(id, token, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/internal/prompt/"+id, strings.NewReader(body))
		r.SetPathValue("request", id)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.receivePrompt(w, r)
		return w
	}
	for _, check := range []struct {
		id, task, pod, token string
		code                 int
	}{
		{"invalid", "task-uid", "pod-uid", "invalid", 401},
		{"foreign", "other-task", "pod-uid", "worker-token", 403},
		{"replaced", "task-uid", "old-pod", "worker-token", 403},
	} {
		h.promptRequests.Store(check.id, &promptRequest{taskUID: check.task, podUID: check.pod})
		if w := callback(check.id, check.token, "private"); w.Code != check.code {
			t.Fatalf("%s accepted: %d", check.id, w.Code)
		}
	}
	completed := make(chan *httptest.ResponseRecorder, 1)
	h.AMQP = &promptPublisher{publish: func(msg rabbitmq.PromptMessage) {
		if msg.Type != "inspect_prompt" || msg.TurnID != "turn" || msg.PodUID != "pod-uid" ||
			msg.CallbackURL != "http://[fd10::123]:8083/internal/prompt/"+msg.MessageID {
			t.Errorf("wrong request: %+v", msg)
		}
		go func() { completed <- callback(msg.MessageID, "worker-token", "exact prompt\n<script>ä</script>") }()
	}}
	request := func(token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/tasks/team/task/prompt", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.routes().ServeHTTP(w, r)
		return w
	}
	if w := request("invalid"); w.Code != http.StatusUnauthorized {
		t.Fatal("unauthenticated browser accepted")
	}
	w := request("valid")
	if w.Code != 200 || w.Body.String() != "exact prompt\n<script>ä</script>" || w.Header().Get("Cache-Control") != "no-store" ||
		w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("wrong prompt response: %d %s", w.Code, w.Body.String())
	}
	if reply := <-completed; reply.Code != http.StatusNoContent {
		t.Fatalf("worker upload failed: %d", reply.Code)
	}
}
