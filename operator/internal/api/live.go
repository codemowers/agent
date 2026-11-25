package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Context is read directly from the current worker. No context body is stored
// in Task status, the event stream or history logs.
func (h *Handler) taskContext(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	_, task, ok := h.authorizedTask(w, r, verbRead)
	if !ok {
		return
	}
	var pod corev1.Pod
	if task.Status.WorkerPodName == "" || h.mcpReader().Get(r.Context(), client.ObjectKey{Namespace: task.Namespace, Name: task.Status.WorkerPodName}, &pod) != nil || string(pod.UID) != task.Status.WorkerPodUID || pod.Status.PodIP == "" || pod.Status.Phase != corev1.PodRunning {
		jsonError(w, fmt.Errorf("context is available while a worker is running"), http.StatusConflict)
		return
	}
	owner := metav1.GetControllerOf(&pod)
	if owner == nil || owner.UID != task.UID || owner.Kind != "Task" || owner.APIVersion != agentsv1alpha1.GroupVersion.String() {
		jsonError(w, fmt.Errorf("turn ownership mismatch"), http.StatusConflict)
		return
	}
	token := ""
	for _, container := range pod.Spec.Containers {
		if container.Name != "worker" {
			continue
		}
		for _, env := range container.Env {
			if env.Name == "AGENT_LIVE_TOKEN" {
				token = env.Value
			}
		}
	}
	if token == "" {
		jsonError(w, fmt.Errorf("worker context unavailable"), http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(agentsv1alpha1.WorkerPort))+"/context", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "codemowers-agent (+https://github.com/codemowers/agent)")
	c := h.WorkerHTTPClient
	if c == nil {
		c = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	res, err := c.Do(req)
	if err != nil {
		jsonError(w, fmt.Errorf("worker context unavailable"), http.StatusServiceUnavailable)
		return
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusConflict {
		jsonError(w, fmt.Errorf("no model request has started yet"), http.StatusConflict)
		return
	}
	if res.StatusCode != http.StatusOK {
		jsonError(w, fmt.Errorf("worker context returned HTTP %d", res.StatusCode), http.StatusBadGateway)
		return
	}
	const limit = 16 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(data) > limit || !json.Valid(data) {
		jsonError(w, fmt.Errorf("worker context response is invalid or exceeds 16 MiB"), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func (h *Handler) taskLive(w http.ResponseWriter, r *http.Request) {
	_, task, ok := h.authorizedTask(w, r, verbRead)
	if !ok {
		return
	}
	var pod corev1.Pod
	if task.Status.WorkerPodName == "" || h.mcpReader().Get(r.Context(), client.ObjectKey{Namespace: task.Namespace, Name: task.Status.WorkerPodName}, &pod) != nil || string(pod.UID) != task.Status.WorkerPodUID || pod.Status.PodIP == "" || pod.Status.Phase != corev1.PodRunning {
		jsonError(w, fmt.Errorf("turn is not running"), 409)
		return
	}
	owner := metav1.GetControllerOf(&pod)
	if owner == nil || owner.UID != task.UID {
		jsonError(w, fmt.Errorf("turn ownership mismatch"), 409)
		return
	}
	token := ""
	for _, c := range pod.Spec.Containers {
		if c.Name == "worker" {
			for _, e := range c.Env {
				if e.Name == "AGENT_LIVE_TOKEN" {
					token = e.Value
				}
			}
		}
	}
	if token == "" {
		jsonError(w, fmt.Errorf("turn stream unavailable"), 503)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(agentsv1alpha1.WorkerPort))+"/live", nil)
	if err != nil {
		jsonError(w, err, 503)
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	transport := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := transport.Do(req)
	if err != nil {
		jsonError(w, fmt.Errorf("turn stream unavailable"), 503)
		return
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		jsonError(w, fmt.Errorf("worker stream returned HTTP %d", res.StatusCode), 502)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher, ok := w.(http.Flusher)
	if !ok {
		return
	}
	w.WriteHeader(200)
	flusher.Flush()
	buf := make([]byte, 32<<10)
	for {
		n, err := res.Body.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
			flusher.Flush()
		}
		if err != nil {
			return
		}
	}
}
func (h *Handler) taskHistory(w http.ResponseWriter, r *http.Request) {
	_, task, ok := h.authorizedTask(w, r, verbRead)
	if !ok {
		return
	}
	if h.HistoryURL == "" {
		jsonError(w, fmt.Errorf("Loki history endpoint is not configured"), 503)
		return
	}
	container := "worker"
	podPattern := ".*" + agentsv1alpha1.WorkerPodStem(task) + "-[a-f0-9]{8}"
	query := fmt.Sprintf(`{namespace=%s,container=%s,pod=~%s} | json | task_uid=%s`, strconv.Quote(task.Namespace), strconv.Quote(container), strconv.Quote(podPattern), strconv.Quote(string(task.UID)))
	params := url.Values{"query": {query}, "limit": {"1000"}, "direction": {"backward"}, "start": {strconv.FormatInt(task.CreationTimestamp.UnixNano(), 10)}, "end": {strconv.FormatInt(time.Now().UnixNano(), 10)}}
	endpoint := strings.TrimRight(h.HistoryURL, "/") + "/loki/api/v1/query_range?" + params.Encode()
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		jsonError(w, fmt.Errorf("invalid history endpoint"), 503)
		return
	}
	if h.HistoryTenant != "" {
		req.Header.Set("X-Scope-OrgID", h.HistoryTenant)
	}
	req.Header.Set("User-Agent", "codemowers-agent (+https://github.com/codemowers/agent)")
	c := h.HistoryHTTPClient
	if c == nil {
		c = &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	res, err := c.Do(req)
	if err != nil {
		jsonError(w, fmt.Errorf("Loki history unavailable"), 503)
		return
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		jsonError(w, fmt.Errorf("Loki history returned HTTP %d", res.StatusCode), 502)
		return
	}
	var body struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Values [][]string `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(&body) != nil || body.Status != "success" {
		jsonError(w, fmt.Errorf("invalid Loki history response"), 502)
		return
	}
	type entry struct {
		At    string          `json:"at"`
		Event json.RawMessage `json:"event"`
	}
	entries := []entry{}
	for _, stream := range body.Data.Result {
		for _, v := range stream.Values {
			if len(v) != 2 || !json.Valid([]byte(v[1])) {
				continue
			}
			entries = append(entries, entry{At: v[0], Event: json.RawMessage(v[1])})
		}
	}
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.At, b.At) })
	jsonOK(w, map[string]any{"entries": entries, "limited": len(entries) >= 1000})
}
