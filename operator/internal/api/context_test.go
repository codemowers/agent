package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestContextProxyRequiresTaskReadAndCurrentOwnedWorker(t *testing.T) {
	for _, scenario := range []string{"valid", "unauthenticated", "stale", "other-owner", "finished"} {
		t.Run(scenario, func(t *testing.T) {
			h, task := apiFixture(t)
			task.Status.WorkerPodName, task.Status.WorkerPodUID = "worker", "worker-uid"
			if err := h.Client.Status().Update(context.Background(), task); err != nil {
				t.Fatal(err)
			}
			controller := true
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: task.Namespace, UID: "worker-uid", OwnerReferences: []metav1.OwnerReference{{APIVersion: agentsv1alpha1.GroupVersion.String(), Kind: "Task", Name: task.Name, UID: task.UID, Controller: &controller}}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "worker", Env: []corev1.EnvVar{{Name: "AGENT_LIVE_TOKEN", Value: "pod-token"}}}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.1.2.3"}}
			if scenario == "stale" {
				pod.UID = "previous-worker"
			}
			if scenario == "other-owner" {
				pod.OwnerReferences[0].UID = "other-task"
			}
			if scenario == "finished" {
				pod.Status.Phase = corev1.PodSucceeded
			}
			if err := h.Client.Create(context.Background(), pod); err != nil {
				t.Fatal(err)
			}
			calls := 0
			h.WorkerHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.String() != "http://10.1.2.3:9464/context" || r.Header.Get("Authorization") != "Bearer pod-token" {
					t.Fatal("unbound context request", r.URL)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"model":"test","system":[{"type":"text","text":"private context sentinel"}],"messages":[],"tools":[]}`))}, nil
			})}
			token, want := "valid", 200
			if scenario == "unauthenticated" {
				token, want = "", 401
			} else if scenario != "valid" {
				want = 409
			}
			w := perform(h, "GET", "/api/tasks/team/task/context", "", token)
			if w.Code != want {
				t.Fatal(w.Code, w.Body.String())
			}
			if want == 200 {
				if calls != 1 || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), "private context sentinel") {
					t.Fatal("context proxy failed", w.Body.String())
				}
			} else if calls != 0 {
				t.Fatal("unauthorized or stale context request reached worker")
			}
			var current agentsv1alpha1.Task
			if err := h.Client.Get(context.Background(), client.ObjectKeyFromObject(task), &current); err != nil {
				t.Fatal(err)
			}
			data, _ := json.Marshal(current.Status)
			if strings.Contains(string(data), "private context sentinel") {
				t.Fatal("context was recorded in Task status")
			}
		})
	}
}
