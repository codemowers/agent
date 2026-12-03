package v1alpha1

import (
	"fmt"
	"strings"
	"time"
	// The operator image has no zoneinfo; schedules name IANA zones.
	_ "time/tzdata"

	"github.com/robfig/cron/v3"
)

// TaskSchedule names the times a Task is woken.
type TaskSchedule struct {
	// Cron is a five-field cron expression (minute hour day-of-month month
	// day-of-week), such as "0 7 * * *".
	// +kubebuilder:validation:MinLength=9
	// +kubebuilder:validation:MaxLength=100
	Cron string `json:"cron"`
	// TimeZone is the IANA time zone the expression is read in, such as
	// Europe/Tallinn. Empty means UTC.
	// +kubebuilder:validation:MaxLength=64
	TimeZone string `json:"timeZone,omitempty"`
}

// ScheduleWakeKey is the wake key of scheduled runs.
const ScheduleWakeKey = "schedule"

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// Parse returns the schedule and its time zone. Only five plain fields are
// accepted: no descriptors such as @every, and no zone inside the expression.
func (s *TaskSchedule) Parse() (cron.Schedule, *time.Location, error) {
	if strings.ContainsAny(s.Cron, "@=") {
		return nil, nil, fmt.Errorf("cron must be five fields without descriptors or a zone; set timeZone instead")
	}
	schedule, err := cronParser.Parse(s.Cron)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid cron %q: %w", s.Cron, err)
	}
	location := time.UTC
	if s.TimeZone != "" {
		if location, err = time.LoadLocation(s.TimeZone); err != nil || s.TimeZone == "Local" {
			return nil, nil, fmt.Errorf("unknown time zone %q", s.TimeZone)
		}
	}
	return schedule, location, nil
}

// Next returns the first scheduled time after t.
func (s *TaskSchedule) Next(t time.Time) (time.Time, error) {
	schedule, location, err := s.Parse()
	if err != nil {
		return time.Time{}, err
	}
	return schedule.Next(t.In(location)), nil
}
