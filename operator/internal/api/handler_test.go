package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type fakeVerifier struct{}

func (fakeVerifier) Verify(_ context.Context, token string) (caller, error) {
	if token == "valid" {
		return caller{user: "https://issuer/#alice", subject: "alice", groups: []string{"system:authenticated"}}, nil
	}
	return caller{}, fmt.Errorf("invalid token")
}

type fakeReviewer struct{}

func (fakeReviewer) Allowed(_ context.Context, _ caller, resource, verb, _, name string) (bool, error) {
	if resource == "tasks" {
		return verb == "delete" && name == "deletable", nil
	}
	return name == "developer" || name == "observed" && verb == verbRead, nil
}
func apiFixture(t *testing.T) (*Handler, *agentsv1alpha1.Task) {
	t.Helper()
	scheme := runtime.NewScheme()
	agentsv1alpha1.AddToScheme(scheme)
	corev1.AddToScheme(scheme)
	agent := &agentsv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "developer", Namespace: "team", UID: "agent-uid"}, Spec: agentsv1alpha1.AgentSpec{
		ModelProviders: []agentsv1alpha1.ModelProvider{{Name: "gemma", BaseURL: "http://gemma.test"}, {Name: "qwen", BaseURL: "http://qwen.test"}},
		Model:          agentsv1alpha1.ModelSelection{Provider: "gemma", Name: "gemma.gguf"}}}
	task := &agentsv1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "task", Namespace: "team", UID: "task-uid", OwnerReferences: []metav1.OwnerReference{{APIVersion: agentsv1alpha1.GroupVersion.String(), Kind: "Agent", Name: agent.Name, UID: agent.UID}}}, Spec: agentsv1alpha1.TaskSpec{AgentRef: agent.Name, Objective: "Test"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&agentsv1alpha1.Task{}).WithObjects(agent, task).Build()
	return &Handler{Client: c, APIReader: c, Verifier: fakeVerifier{}, Reviewer: fakeReviewer{}}, task
}
func perform(h *Handler, method, path, body, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.routes().ServeHTTP(w, r)
	return w
}
func TestTaskAPIRequiresIdentityAndAgentAccess(t *testing.T) {
	h, task := apiFixture(t)
	for _, token := range []string{"", "invalid"} {
		if w := perform(h, "GET", "/api/tasks/team/task", "", token); w.Code != 401 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if w := perform(h, "GET", "/api/tasks/team/task", "", "valid"); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	var agent agentsv1alpha1.Agent
	h.Client.Get(context.Background(), client.ObjectKey{Namespace: "team", Name: "developer"}, &agent)
	agent.Spec.Access = &agentsv1alpha1.AgentAccess{Users: []string{"somebody-else"}}
	h.Client.Update(context.Background(), &agent)
	if w := perform(h, "GET", "/api/tasks/team/task", "", "valid"); w.Code != 403 {
		t.Fatal(w.Code, w.Body.String())
	}
	var p corev1.Pod
	p.Name = "worker"
	p.Namespace = task.Namespace
	p.UID = types.UID("pod")
	h.Client.Create(context.Background(), &p)
}
func TestSuspendedTaskQueuesSteeringWithoutResuming(t *testing.T) {
	h, task := apiFixture(t)
	task.Spec.Suspend = true
	h.Client.Update(context.Background(), task)
	w := perform(h, "POST", "/api/tasks/team/task/prompts", `{"body":"new steering"}`, "valid")
	if w.Code != http.StatusAccepted {
		t.Fatal(w.Code, w.Body.String())
	}
	h.Client.Get(context.Background(), client.ObjectKeyFromObject(task), task)
	if !task.Spec.Suspend || len(task.Status.Pending) != 1 || task.Status.Pending[0].Text != "new steering" {
		t.Fatal(task)
	}
}
func TestChatReopensCompletedTaskOnSavedWorkspace(t *testing.T) {
	for _, suspended := range []bool{false, true} {
		t.Run(fmt.Sprintf("suspended=%t", suspended), func(t *testing.T) {
			h, task := apiFixture(t)
			task.Spec.Suspend = suspended
			if err := h.Client.Update(context.Background(), task); err != nil {
				t.Fatal(err)
			}
			now := metav1.Now()
			task.Status.Completion = &agentsv1alpha1.TaskCompletion{CompletedAt: &now, Reason: "Done"}
			task.Status.WorkspacePVCs = map[string]string{"workspace": "saved-workspace"}
			task.Status.LastTurn = &agentsv1alpha1.TaskTurn{StartedAt: now, CompletedAt: &now, Summary: "Previous result"}
			if err := h.Client.Status().Update(context.Background(), task); err != nil {
				t.Fatal(err)
			}
			w := perform(h, "POST", "/api/tasks/team/task/prompts", `{"body":"Continue with this change"}`, "valid")
			if w.Code != http.StatusAccepted {
				t.Fatal(w.Code, w.Body.String())
			}
			if err := h.Client.Get(context.Background(), client.ObjectKeyFromObject(task), task); err != nil {
				t.Fatal(err)
			}
			if task.Status.Completion != nil || len(task.Status.Pending) != 1 || task.Status.Pending[0].Text != "Continue with this change" || task.Spec.Suspend != suspended {
				t.Fatalf("chat did not reopen Task while respecting suspension: %+v", task)
			}
			if task.Status.WorkspacePVCs["workspace"] != "saved-workspace" || task.Status.LastTurn.Summary != "Previous result" {
				t.Fatal("saved workspace or turn result changed")
			}
		})
	}
}
func TestObserverReadsButCannotPromptOrSuspend(t *testing.T) {
	h, task := apiFixture(t)
	agent := &agentsv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "observed", Namespace: "team", UID: "observed-uid"}}
	h.Client.Create(context.Background(), agent)
	task.Spec.AgentRef = agent.Name
	task.OwnerReferences[0].Name = agent.Name
	task.OwnerReferences[0].UID = agent.UID
	h.Client.Update(context.Background(), task)
	if w := perform(h, "GET", "/api/tasks/team/task", "", "valid"); w.Code != 200 {
		t.Fatal(w.Code)
	}
	for _, path := range []string{"prompts", "suspend", "stop", "schedule"} {
		if w := perform(h, "POST", "/api/tasks/team/task/"+path, `{"body":"hi","suspend":true}`, "valid"); w.Code != 403 {
			t.Fatal(path, w.Code)
		}
	}
}

func TestModelSelectionIsLimitedToDeclaredProviders(t *testing.T) {
	h, task := apiFixture(t)
	create := `{"agentName":"developer","agentNamespace":"team","objective":"Build it","model":{"provider":"elsewhere","name":"x"}}`
	if w := perform(h, "POST", "/api/tasks", create, "valid"); w.Code != 400 {
		t.Fatal("undeclared provider accepted on create:", w.Code, w.Body.String())
	}
	if w := perform(h, "POST", "/api/tasks/team/task/prompts", `{"body":"hi","model":{"provider":"elsewhere","name":"x"}}`, "valid"); w.Code != 400 {
		t.Fatal("undeclared provider accepted on prompt:", w.Code, w.Body.String())
	}
	if w := perform(h, "POST", "/api/tasks/team/task/prompts", `{"body":"switch","model":{"provider":"qwen","name":"qwen.gguf"}}`, "valid"); w.Code != http.StatusAccepted {
		t.Fatal(w.Code, w.Body.String())
	}
	h.Client.Get(context.Background(), client.ObjectKeyFromObject(task), task)
	if task.Spec.Model == nil || task.Spec.Model.Provider != "qwen" || task.Spec.Model.Name != "qwen.gguf" || len(task.Status.Pending) != 1 {
		t.Fatalf("prompt did not switch the model: %+v %+v", task.Spec.Model, task.Status.Pending)
	}
}

func TestScheduleIsSetValidatedAndRemoved(t *testing.T) {
	h, task := apiFixture(t)
	for _, body := range []string{`{"cron":"@every 1s"}`, `{"cron":"0 7 * *"}`, `{"cron":"0 7 * * *","timeZone":"Mars/Olympus"}`, `{"cron":"CRON_TZ=UTC 0 7 * * *"}`} {
		if w := perform(h, "POST", "/api/tasks/team/task/schedule", body, "valid"); w.Code != 400 {
			t.Fatal("accepted", body, w.Code)
		}
	}
	if w := perform(h, "POST", "/api/tasks", `{"agentName":"developer","agentNamespace":"team","objective":"Watch","schedule":{"cron":"61 * * * *"}}`, "valid"); w.Code != 400 {
		t.Fatal("invalid schedule accepted on create:", w.Code)
	}
	if w := perform(h, "POST", "/api/tasks/team/task/schedule", `{"cron":" 0  7 * * * ","timeZone":"Europe/Tallinn"}`, "valid"); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	h.Client.Get(context.Background(), client.ObjectKeyFromObject(task), task)
	if s := task.Spec.Schedule; s == nil || s.Cron != "0 7 * * *" || s.TimeZone != "Europe/Tallinn" {
		t.Fatalf("schedule not stored: %+v", s)
	}
	if item := taskDisplay(task); item.NextRunAt == "" || item.ScheduleError != "" {
		t.Fatalf("next run missing: %+v", item)
	}
	if w := perform(h, "POST", "/api/tasks/team/task/schedule", `{"cron":""}`, "valid"); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	h.Client.Get(context.Background(), client.ObjectKeyFromObject(task), task)
	if task.Spec.Schedule != nil {
		t.Fatal("schedule not removed")
	}
}
