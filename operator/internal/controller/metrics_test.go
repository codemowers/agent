package controller

import (
	"testing"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestTaskMetricsCountsByNamespaceAndActivity(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := agentsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := []agentsv1alpha1.Task{
		{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "one"}, Status: agentsv1alpha1.TaskStatus{Phase: agentsv1alpha1.TaskPhaseRunning, WorkerPodName: "pod-a"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "one"}, Status: agentsv1alpha1.TaskStatus{Phase: agentsv1alpha1.TaskPhaseRunning, WorkerPodName: "pod-b"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "two"}, Status: agentsv1alpha1.TaskStatus{Phase: agentsv1alpha1.TaskPhaseWaiting}},
	}
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&objects[0], &objects[1], &objects[2]).Build()
	registry := prometheus.NewRegistry()
	if err := registry.Register(NewTaskMetrics(store)); err != nil {
		t.Fatal(err)
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	if len(families) != 2 || families[1].GetName() != "agent_operator_tasks" || len(families[1].Metric) != 2 {
		t.Fatalf("wrong metric groups: %+v", families)
	}
	for _, metric := range families[1].Metric {
		labels := map[string]string{}
		for _, label := range metric.Label {
			labels[label.GetName()] = label.GetValue()
		}
		want := float64(1)
		if labels["namespace"] == "one" && labels["task_phase"] == "Running" && labels["pod_state"] == "running" && labels["worker_activity"] == "working" {
			want = 2
		}
		if metric.GetGauge().GetValue() != want {
			t.Fatalf("wrong count for %+v: %v", labels, metric.GetGauge().GetValue())
		}
	}
}

func TestTaskContextAndCompactionsSurviveCollectorRestart(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := agentsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	contextTokens := int64(104350)
	task := &agentsv1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "chat", Namespace: "agents"}, Spec: agentsv1alpha1.TaskSpec{AgentRef: "krtek"}, Status: agentsv1alpha1.TaskStatus{Compactions: 3, LastTurn: &agentsv1alpha1.TaskTurn{Metrics: &agentsv1alpha1.TurnMetrics{ContextTokens: &contextTokens}}}}
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(task).Build()
	for range 2 {
		registry := prometheus.NewRegistry()
		registry.MustRegister(NewTaskMetrics(store))
		families, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		seen := 0
		for _, family := range families {
			if family.GetName() == "agent_operator_tasks" {
				continue
			}
			if len(family.Metric) != 1 {
				t.Fatalf("unexpected series: %v", family)
			}
			metric := family.Metric[0]
			labels := map[string]string{}
			for _, label := range metric.Label {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["namespace"] != "agents" || labels["agent"] != "krtek" || labels["task"] != "chat" {
				t.Fatal(labels)
			}
			switch family.GetName() {
			case "agent_operator_task_context_tokens":
				if metric.Gauge == nil || metric.Gauge.GetValue() != 104350 {
					t.Fatal(metric)
				}
			case "agent_operator_task_compactions_total":
				if metric.Counter == nil || metric.Counter.GetValue() != 3 {
					t.Fatal(metric)
				}
			default:
				t.Fatal(family.GetName())
			}
			seen++
		}
		if seen != 2 {
			t.Fatalf("got %d metrics", seen)
		}
	}
}
