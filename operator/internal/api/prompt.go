package api

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/codemowers/agent/operator/internal/rabbitmq"
)

const maxInspectPromptBytes = 16 << 20

type promptReply struct {
	body    io.Reader
	missing bool
	done    chan struct{}
}

type promptRequest struct {
	taskUID string
	podUID  string
	reply   chan promptReply
}

// Prompt contents stay on the Task PVC. A read-authorized browser requests one
// exact turn through the current Pod's control queue. The bound worker streams
// it directly to this replica, without a CRD write or a worker HTTP listener.
func (h *Handler) inspectPrompt(w http.ResponseWriter, r *http.Request) {
	_, task, ok := h.authorizedTask(w, r, verbRead)
	if !ok {
		return
	}
	if h.AMQP == nil || net.ParseIP(h.PodIP) == nil {
		jsonError(w, fmt.Errorf("prompt inspection unavailable"), http.StatusServiceUnavailable)
		return
	}
	if task.Status.Phase != "Running" || task.Status.WorkerPodUID == "" || task.Status.TurnID == "" {
		jsonError(w, fmt.Errorf("prompt is available while its worker is running"), http.StatusConflict)
		return
	}
	queue, err := h.taskQueue(r.Context(), task)
	if err != nil {
		jsonError(w, err, http.StatusServiceUnavailable)
		return
	}
	queue = rabbitmq.ProbeQueue(queue, task.Status.WorkerPodUID)
	if err = h.AMQP.DeclareProbeQueue(queue); err != nil {
		jsonError(w, err, http.StatusServiceUnavailable)
		return
	}
	id := randHex(16)
	pending := &promptRequest{taskUID: string(task.UID), podUID: task.Status.WorkerPodUID, reply: make(chan promptReply)}
	h.promptRequests.Store(id, pending)
	defer h.promptRequests.Delete(id)
	callback := "http://" + net.JoinHostPort(h.PodIP, "8083") + "/internal/prompt/" + id
	err = h.AMQP.Publish(r.Context(), queue, rabbitmq.PromptMessage{Type: "inspect_prompt", MessageID: id,
		PodUID: task.Status.WorkerPodUID, TurnID: task.Status.TurnID, CallbackURL: callback})
	if err != nil {
		jsonError(w, err, http.StatusServiceUnavailable)
		return
	}
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case reply := <-pending.reply:
		defer close(reply.done)
		if reply.missing {
			jsonError(w, fmt.Errorf("this worker has no saved prompt for the turn"), http.StatusNotFound)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = io.Copy(w, reply.body)
	case <-r.Context().Done():
	case <-timer.C:
		jsonError(w, fmt.Errorf("worker did not return the prompt; retry when ready"), http.StatusGatewayTimeout)
	}
}

func (h *Handler) receivePrompt(w http.ResponseWriter, r *http.Request) {
	scope, err := h.authenticateWorker(r.Context(), r.Header.Get("Authorization"))
	if err != nil {
		jsonError(w, err, http.StatusUnauthorized)
		return
	}
	value, ok := h.promptRequests.Load(r.PathValue("request"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	pending := value.(*promptRequest)
	if pending.taskUID != string(scope.Task.UID) || pending.podUID != string(scope.Pod.UID) {
		jsonError(w, fmt.Errorf("prompt belongs to another execution"), http.StatusForbidden)
		return
	}
	if r.ContentLength < 0 || r.ContentLength > maxInspectPromptBytes {
		jsonError(w, fmt.Errorf("prompt exceeds inspection limit"), http.StatusRequestEntityTooLarge)
		return
	}
	if _, loaded := h.promptRequests.LoadAndDelete(r.PathValue("request")); !loaded {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxInspectPromptBytes)
	reply := promptReply{body: r.Body, missing: r.Header.Get("X-Agent-Prompt-Status") == "missing", done: make(chan struct{})}
	select {
	case pending.reply <- reply:
		select {
		case <-reply.done:
			w.WriteHeader(http.StatusNoContent)
		case <-r.Context().Done():
		}
	case <-r.Context().Done():
	}
}
