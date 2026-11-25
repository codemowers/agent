package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Intake struct {
	client.Client
	APIReader  client.Reader
	HTTPClient *http.Client
}
type Event struct {
	Namespace  string `json:"namespace"`
	Binding    string `json:"binding"`
	BindingUID string `json:"bindingUID"`
	Key        string `json:"key"`
	Actor      string `json:"actor,omitempty"`
	Type       string `json:"type,omitempty"`
	Protocol   string `json:"protocol"`
}
type intakeEvent struct{ Namespace, Source, Type, Actor, Key, FallbackTask string }

func ownedByAgent(task *agentsv1alpha1.Task, name string, uid types.UID) bool {
	for _, ref := range task.OwnerReferences {
		if ref.Kind == "Agent" && ref.APIVersion == agentsv1alpha1.GroupVersion.String() && ref.Name == name && ref.UID == uid {
			return true
		}
	}
	return false
}
func (c *Intake) Webhook(ctx context.Context, event Event) error {
	var binding agentsv1alpha1.WebhookBinding
	if err := c.APIReader.Get(ctx, client.ObjectKey{Namespace: event.Namespace, Name: event.Binding}, &binding); err != nil {
		return err
	}
	if string(binding.UID) != event.BindingUID {
		return fmt.Errorf("stale binding")
	}
	var agent agentsv1alpha1.Agent
	if err := c.APIReader.Get(ctx, client.ObjectKey{Namespace: event.Namespace, Name: binding.Spec.AgentRef}, &agent); err != nil {
		return err
	}
	if event.Key != "" {
		key, err := agentsv1alpha1.CanonicalKey(event.Key)
		if err != nil || key != event.Key {
			return fmt.Errorf("noncanonical event key")
		}
	}
	_, err := c.routeEvent(ctx, &agent, intakeEvent{Namespace: event.Namespace, Source: event.Protocol, Key: event.Key, Actor: event.Actor, Type: event.Type, FallbackTask: binding.Spec.Routing.Otherwise.TaskRef})
	return err
}
func (c *Intake) routeEvent(ctx context.Context, agent *agentsv1alpha1.Agent, ev intakeEvent) (*agentsv1alpha1.Task, error) {
	if selfEvent(agent, ev) {
		return nil, nil
	}
	var tasks agentsv1alpha1.TaskList
	if err := c.APIReader.List(ctx, &tasks, client.InNamespace(ev.Namespace), client.MatchingLabels{"codemowers.ai/agent": agent.Name}); err != nil {
		return nil, err
	}
	var target *agentsv1alpha1.Task
	count := 0
	for i := range tasks.Items {
		t := &tasks.Items[i]
		if ownedByAgent(t, agent.Name, agent.UID) && ev.Key != "" && slices.Contains(t.Spec.RoutingKeys, ev.Key) {
			target = t
			count++
		}
	}
	if count > 1 {
		target = nil
	}
	exact := target != nil
	if target == nil && count == 0 && ev.Key != "" {
		created, err := c.createTaskByPolicy(ctx, agent, ev)
		if err != nil || created {
			return nil, err
		}
	}
	if target == nil && ev.FallbackTask != "" {
		for i := range tasks.Items {
			t := &tasks.Items[i]
			if t.Name == ev.FallbackTask && ownedByAgent(t, agent.Name, agent.UID) {
				target = t
				break
			}
		}
	}
	if target == nil {
		return nil, nil
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var t agentsv1alpha1.Task
		if err := c.APIReader.Get(ctx, client.ObjectKeyFromObject(target), &t); err != nil {
			return err
		}
		if t.UID != target.UID || t.Status.Completed() {
			return nil
		}
		if exact && ev.Source != "imap" && (ev.Type == "issues.closed" || ev.Type == "pull_request.closed") && len(t.Spec.RoutingKeys) > 0 && t.Spec.RoutingKeys[0] == ev.Key {
			now := metav1.Now()
			t.Status.Completion = &agentsv1alpha1.TaskCompletion{Requested: true, Reason: "Primary issue closed", Actor: ev.Actor, CompletedAt: &now}
		} else {
			key := ev.Key
			if key == "" {
				key = "source:" + ev.Source
			}
			if err := RecordWake(&t, key, ev.Source, metav1.Now()); err != nil {
				return err
			}
		}
		return c.Client.Status().Update(ctx, &t)
	})
	if !exact {
		return nil, err
	}
	return target, err
}
func RecordWake(task *agentsv1alpha1.Task, key, source string, at metav1.Time) error {
	if task.Status.Completed() {
		return nil
	}
	if len(key) > 1024 || len(source) > 253 {
		return fmt.Errorf("wake metadata too long")
	}
	for i, w := range task.Status.Wakes {
		if w.Key == key {
			if at.After(w.At.Time) {
				task.Status.Wakes[i] = agentsv1alpha1.TaskWake{Key: key, Source: source, At: at}
			}
			task.Status.LastActivityAt = &at
			return nil
		}
	}
	if len(task.Status.Wakes) >= 64 {
		return fmt.Errorf("Task has 64 pending wake keys")
	}
	task.Status.Wakes = append(task.Status.Wakes, agentsv1alpha1.TaskWake{Key: key, Source: source, At: at})
	task.Status.LastActivityAt = &at
	return nil
}
func (c *Intake) WakeTask(ctx context.Context, namespace, name, source, key string, at metav1.Time) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var task agentsv1alpha1.Task
		if err := c.APIReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &task); err != nil {
			return err
		}
		if err := RecordWake(&task, key, source, at); err != nil {
			return err
		}
		return c.Client.Status().Update(ctx, &task)
	})
}
func selfEvent(agent *agentsv1alpha1.Agent, ev intakeEvent) bool {
	if ev.Key == "" || ev.Actor == "" || !agentsv1alpha1.ForgesCurrent(agent) {
		return false
	}
	key, err := url.Parse(ev.Key)
	if err != nil || key.Host == "" {
		return false
	}
	for _, forge := range agent.Status.Forges {
		server, err := url.Parse(forge.ServerURL)
		if err == nil && forge.Status == "available" && forge.Login != "" &&
			strings.EqualFold(server.Host, key.Host) && strings.EqualFold(forge.Login, ev.Actor) {
			return true
		}
	}
	return false
}
