package api

import (
	"context"
	"encoding/json"
	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"strings"
	"testing"
	"time"
)

func TestTakeInputsAcknowledgesOnlyExactWakeSnapshot(t *testing.T) {
	h, task := apiFixture(t)
	now := metav1.Now()
	task.Status.WorkerPodUID = "pod"
	task.Status.Pending = []agentsv1alpha1.TaskInput{{ID: "old", Text: "old"}, {ID: "new", Text: "new"}}
	task.Status.Wakes = []agentsv1alpha1.TaskWake{{Key: "https://forge.test/a", At: now}}
	if err := h.Client.Status().Update(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	scope := &workerScope{Task: *task, Pod: corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod"}}}
	raw, _ := json.Marshal(map[string]any{"acknowledge": []string{"old"}, "wakes": []agentsv1alpha1.TaskWake{{Key: "https://forge.test/a", At: metav1.NewTime(now.Add(-time.Minute))}}})
	if _, err := h.callAgentTool(context.Background(), scope, "take_inputs", raw); err != nil {
		t.Fatal(err)
	}
	h.Client.Get(context.Background(), client.ObjectKeyFromObject(task), task)
	if len(task.Status.Pending) != 1 || task.Status.Pending[0].ID != "new" || len(task.Status.Wakes) != 1 {
		t.Fatal(task.Status)
	}
	scope.Pod.UID = "stale"
	if _, err := h.callAgentTool(context.Background(), scope, "take_inputs", []byte(`{}`)); err == nil {
		t.Fatal("stale worker consumed inputs")
	}
}
func TestCreditExhaustionSuspendsOnlyOwningTask(t *testing.T) {
	h, task := apiFixture(t)
	task.Status.WorkerPodUID = "pod"
	h.Client.Status().Update(context.Background(), task)
	other := task.DeepCopy()
	other.Name = "other"
	other.UID = "other-uid"
	other.ResourceVersion = ""
	h.Client.Create(context.Background(), other)
	scope := &workerScope{Task: *task, Pod: corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod"}}}
	now := metav1.Now()
	raw, _ := json.Marshal(map[string]any{"turn": agentsv1alpha1.TaskTurn{StartedAt: now, CompletedAt: &now, FailureReason: "credits_exhausted"}})
	if _, err := h.callAgentTool(context.Background(), scope, "report_turn_result", raw); err != nil {
		t.Fatal(err)
	}
	h.Client.Get(context.Background(), client.ObjectKeyFromObject(task), task)
	h.Client.Get(context.Background(), client.ObjectKeyFromObject(other), other)
	if !task.Spec.Suspend || other.Spec.Suspend {
		t.Fatal("suspension escaped owning Task")
	}
}

// A worker calls before the kubelet reports Running; a finished Pod's token is refused.
func TestAgentMCPAdmitsStartingWorkerOnly(t *testing.T) {
	h, task := apiFixture(t)
	ctx := context.Background()
	controller := true
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "team", UID: "pod-uid", OwnerReferences: []metav1.OwnerReference{{APIVersion: agentsv1alpha1.GroupVersion.String(), Kind: "Task", Name: task.Name, UID: task.UID, Controller: &controller}}},
		Spec: corev1.PodSpec{ServiceAccountName: "worker"}, Status: corev1.PodStatus{Phase: corev1.PodPending}}
	if err := h.Client.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	task.Status.WorkerPodName, task.Status.WorkerPodUID = pod.Name, string(pod.UID)
	if err := h.Client.Status().Update(ctx, task); err != nil {
		t.Fatal(err)
	}
	reviews := k8sfake.NewSimpleClientset()
	reviews.PrependReactor("create", "tokenreviews", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &authnv1.TokenReview{Status: authnv1.TokenReviewStatus{Authenticated: true, User: authnv1.UserInfo{Username: "system:serviceaccount:team:worker",
			Extra: map[string]authnv1.ExtraValue{"authentication.kubernetes.io/pod-name": {"worker"}, "authentication.kubernetes.io/pod-uid": {"pod-uid"}}}}}, nil
	})
	h.TokenReviews = reviews.AuthenticationV1()
	if _, err := h.authenticateWorker(ctx, "Bearer token"); err != nil {
		t.Fatal(err)
	}
	pod.Status.Phase = corev1.PodSucceeded
	if err := h.Client.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if _, err := h.authenticateWorker(ctx, "Bearer token"); err == nil {
		t.Fatal("finished worker admitted")
	}
}

// A dashboard toggle reaches the worker through get_task on its own Task.
func TestControlsToggleAndReachWorker(t *testing.T) {
	h, task := apiFixture(t)
	for _, body := range []string{`{"name":"build","enabled":true}`, `{"name":"deploy","enabled":true}`, `{"name":"build","enabled":false}`} {
		if w := perform(h, "POST", "/api/tasks/team/task/controls", body, "valid"); w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if w := perform(h, "POST", "/api/tasks/team/task/controls", `{"name":"Deploy!","enabled":true}`, "valid"); w.Code != 400 {
		t.Fatal("invalid control name accepted:", w.Code)
	}
	h.Client.Get(context.Background(), client.ObjectKeyFromObject(task), task)
	var agent agentsv1alpha1.Agent
	h.Client.Get(context.Background(), client.ObjectKey{Namespace: "team", Name: "developer"}, &agent)
	scope := &workerScope{Task: *task, Agent: agent, Pod: corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod"}}}
	res, err := h.callAgentTool(context.Background(), scope, "get_task", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(res)
	if !strings.Contains(string(data), `\"controls\":[\"deploy\"]`) {
		t.Fatalf("get_task: %s", data)
	}
}

// A turn's compactions join the Task total once, even if its report repeats.
func TestReportedCompactionsTotalOncePerTurn(t *testing.T) {
	h, task := apiFixture(t)
	task.Status.WorkerPodUID = "pod"
	h.Client.Status().Update(context.Background(), task)
	scope := &workerScope{Task: *task, Pod: corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod"}}}
	report := func(started metav1.Time, n int64) {
		t.Helper()
		done := metav1.NewTime(started.Add(time.Minute))
		raw, _ := json.Marshal(map[string]any{"turn": agentsv1alpha1.TaskTurn{StartedAt: started, CompletedAt: &done, Metrics: &agentsv1alpha1.TurnMetrics{Compactions: &n}}})
		if _, err := h.callAgentTool(context.Background(), scope, "report_turn_result", raw); err != nil {
			t.Fatal(err)
		}
	}
	first := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	report(first, 3)
	report(first, 3)
	report(metav1.NewTime(first.Add(10*time.Minute)), 2)
	h.Client.Get(context.Background(), client.ObjectKeyFromObject(task), task)
	if task.Status.Compactions != 5 {
		t.Fatalf("compactions %d, want 5", task.Status.Compactions)
	}
}
