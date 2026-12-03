package controller

import (
	"time"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// maxCatchUp bounds the scan for the latest due run after downtime.
const maxCatchUp = 100000

// applySchedule records the latest due run of the Task's schedule as one
// wake and returns the next run, zero when nothing is scheduled. A schedule
// first seen starts counting from now, so adding one never fires a past run.
// It reports whether the status changed.
func applySchedule(task *agentsv1alpha1.Task, now time.Time) (time.Time, bool) {
	schedule := task.Spec.Schedule
	if schedule == nil || task.Status.Completed() {
		changed := task.Status.LastScheduledAt != nil || meta.FindStatusCondition(task.Status.Conditions, "Scheduled") != nil
		task.Status.LastScheduledAt = nil
		meta.RemoveStatusCondition(&task.Status.Conditions, "Scheduled")
		return time.Time{}, changed
	}
	next, location, err := schedule.Parse()
	if err != nil {
		return time.Time{}, meta.SetStatusCondition(&task.Status.Conditions, metav1.Condition{Type: "Scheduled", Status: metav1.ConditionFalse, Reason: "InvalidSchedule", Message: err.Error(), ObservedGeneration: task.Generation})
	}
	changed := meta.SetStatusCondition(&task.Status.Conditions, metav1.Condition{Type: "Scheduled", Status: metav1.ConditionTrue, Reason: "Scheduled", Message: "Woken by spec.schedule", ObservedGeneration: task.Generation})
	if task.Status.LastScheduledAt == nil {
		at := metav1.NewTime(now)
		task.Status.LastScheduledAt = &at
		return next.Next(now.In(location)), true
	}
	var due time.Time
	at := next.Next(task.Status.LastScheduledAt.In(location))
	for i := 0; i < maxCatchUp && !at.IsZero() && !at.After(now); i++ {
		due, at = at, next.Next(at)
	}
	if !due.IsZero() {
		wake := metav1.NewTime(due)
		if RecordWake(task, agentsv1alpha1.ScheduleWakeKey, "schedule", wake) == nil {
			task.Status.LastScheduledAt = &wake
			changed = true
		}
	}
	if !at.After(now) {
		// The catch-up bound was reached: resume from now on.
		return next.Next(now.In(location)), changed
	}
	return at, changed
}
