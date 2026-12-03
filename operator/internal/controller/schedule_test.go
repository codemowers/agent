package controller

import (
	"testing"
	"time"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestScheduleWakesOncePerDueRun(t *testing.T) {
	tallinn, _ := time.LoadLocation("Europe/Tallinn")
	day := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, tallinn) }
	task := &agentsv1alpha1.Task{Spec: agentsv1alpha1.TaskSpec{Schedule: &agentsv1alpha1.TaskSchedule{Cron: "0 7 * * *", TimeZone: "Europe/Tallinn"}}}

	// Adding a schedule never fires a past run.
	next, changed := applySchedule(task, day(2, 12, 0))
	if !changed || len(task.Status.Wakes) != 0 || !next.Equal(day(3, 7, 0)) {
		t.Fatalf("first sight: next=%v changed=%t wakes=%v", next, changed, task.Status.Wakes)
	}
	if next, changed = applySchedule(task, day(3, 6, 59)); changed || !next.Equal(day(3, 7, 0)) {
		t.Fatalf("early reconcile changed status or moved the run: %v %t", next, changed)
	}
	// The due run becomes one wake at its scheduled time.
	next, changed = applySchedule(task, day(3, 7, 0).Add(2*time.Second))
	if !changed || len(task.Status.Wakes) != 1 || !task.Status.Wakes[0].At.Time.Equal(day(3, 7, 0)) || task.Status.Wakes[0].Key != agentsv1alpha1.ScheduleWakeKey || !next.Equal(day(4, 7, 0)) {
		t.Fatalf("due run: next=%v wakes=%v", next, task.Status.Wakes)
	}
	// A repeated reconcile, as after a restart, does not wake again.
	task.Status.Wakes = nil
	if _, changed = applySchedule(task, day(3, 8, 0)); changed || len(task.Status.Wakes) != 0 {
		t.Fatalf("run fired twice: %v", task.Status.Wakes)
	}
	// Runs missed during downtime collapse into one wake at the latest.
	next, _ = applySchedule(task, day(6, 9, 0))
	if len(task.Status.Wakes) != 1 || !task.Status.Wakes[0].At.Time.Equal(day(6, 7, 0)) || !next.Equal(day(7, 7, 0)) {
		t.Fatalf("catch-up: next=%v wakes=%v", next, task.Status.Wakes)
	}
}

func TestScheduleConditionsAndRemoval(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	task := &agentsv1alpha1.Task{Spec: agentsv1alpha1.TaskSpec{Schedule: &agentsv1alpha1.TaskSchedule{Cron: "@every 1s"}}}
	if next, _ := applySchedule(task, now); !next.IsZero() || !meta.IsStatusConditionFalse(task.Status.Conditions, "Scheduled") {
		t.Fatalf("descriptor accepted: next=%v conditions=%v", next, task.Status.Conditions)
	}
	task.Spec.Schedule = &agentsv1alpha1.TaskSchedule{Cron: "*/5 * * * *", TimeZone: "Mars/Olympus"}
	if applySchedule(task, now); !meta.IsStatusConditionFalse(task.Status.Conditions, "Scheduled") {
		t.Fatal("unknown zone accepted")
	}
	task.Spec.Schedule.TimeZone = ""
	if next, _ := applySchedule(task, now); !next.Equal(now.Add(5*time.Minute)) || !meta.IsStatusConditionTrue(task.Status.Conditions, "Scheduled") {
		t.Fatalf("UTC schedule: next=%v", next)
	}
	// Removing the schedule forgets its last run, so re-adding it does not
	// fire the runs in between.
	task.Spec.Schedule = nil
	if next, changed := applySchedule(task, now); !next.IsZero() || !changed || task.Status.LastScheduledAt != nil || meta.FindStatusCondition(task.Status.Conditions, "Scheduled") != nil {
		t.Fatalf("removal left state: %+v", task.Status)
	}
	// A completed Task takes no scheduled wakes.
	at := metav1.NewTime(now)
	task.Spec.Schedule = &agentsv1alpha1.TaskSchedule{Cron: "* * * * *"}
	task.Status.Completion = &agentsv1alpha1.TaskCompletion{CompletedAt: &at}
	if next, _ := applySchedule(task, now); !next.IsZero() {
		t.Fatal("completed Task is still scheduled")
	}
}
