package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	"github.com/codemowers/agent/operator/internal/controller"
	"github.com/codemowers/agent/operator/internal/mcpserver"
	authzv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (h *Handler) intakeUser(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	if h.Intake == nil {
		jsonError(w, fmt.Errorf("intake unavailable"), 503)
		return "", "", false
	}
	user, err := mcpserver.Authenticate(r.Context(), h.TokenReviews, r.Header.Get("Authorization"), agentsv1alpha1.ServiceAudience(agentsv1alpha1.OperatorIntakeURL(h.HarnessNamespace)))
	if err != nil {
		code := 401
		if err == mcpserver.ErrUnavailable {
			code = 503
		}
		jsonError(w, err, code)
		return "", "", false
	}
	ns, sa, ok := mcpserver.ServiceAccount(user)
	if !ok {
		jsonError(w, fmt.Errorf("ServiceAccount required"), 401)
		return "", "", false
	}
	return ns, sa, true
}
func (h *Handler) intakeWebhook(w http.ResponseWriter, r *http.Request) {
	ns, sa, ok := h.intakeUser(w, r)
	if !ok {
		return
	}
	if ns != h.HarnessNamespace || sa != "agent-operator-webhook" {
		jsonError(w, fmt.Errorf("webhook publisher denied"), 403)
		return
	}
	var event controller.Event
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(&event) != nil || len(event.Key) > 1024 || len(event.Actor) > 512 || len(event.Type) > 128 || len(event.Protocol) > 64 || event.Namespace == "" || event.Binding == "" {
		jsonError(w, fmt.Errorf("invalid event metadata"), 400)
		return
	}
	if err := h.Intake.Webhook(r.Context(), event); err != nil {
		// Routing names only; event keys and actors stay out of the log.
		slog.Warn("webhook intake failed", "namespace", event.Namespace, "binding", event.Binding, "protocol", event.Protocol, "error", err.Error())
		jsonError(w, fmt.Errorf("event intake unavailable: %s", err.Error()), 503)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}
func (h *Handler) intakeMail(w http.ResponseWriter, r *http.Request) {
	ns, sa, ok := h.intakeUser(w, r)
	if !ok {
		return
	}
	if ns != r.PathValue("namespace") || sa != controller.MailboxServiceAccount {
		jsonError(w, fmt.Errorf("mail publisher denied"), 403)
		return
	}
	var event controller.MailEvent
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&event) != nil || event.Namespace != ns || event.Mailbox != r.PathValue("name") {
		jsonError(w, fmt.Errorf("invalid mail metadata"), 400)
		return
	}
	if err := h.Intake.Mail(r.Context(), event); err != nil {
		jsonError(w, fmt.Errorf("mail intake unavailable"), 503)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}
func (h *Handler) wakeTask(w http.ResponseWriter, r *http.Request) {
	ns, sa, ok := h.intakeUser(w, r)
	if !ok {
		return
	}
	user, err := mcpserver.Authenticate(r.Context(), h.TokenReviews, r.Header.Get("Authorization"), agentsv1alpha1.ServiceAudience(agentsv1alpha1.OperatorIntakeURL(h.HarnessNamespace)))
	if err != nil {
		jsonError(w, err, 401)
		return
	}
	namespace, name := r.PathValue("namespace"), r.PathValue("name")
	allowed, err := mcpserver.Allowed(r.Context(), h.AccessReviews, user, authzv1.ResourceAttributes{Group: "codemowers.ai", Resource: "tasks", Verb: "wake", Namespace: namespace, Name: name})
	if err != nil {
		jsonError(w, err, 503)
		return
	}
	if !allowed {
		jsonError(w, fmt.Errorf("wake on Task denied"), 403)
		return
	}
	var body struct {
		Key string       `json:"key"`
		At  *metav1.Time `json:"at,omitempty"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(&body) != nil {
		jsonError(w, fmt.Errorf("invalid wake metadata"), 400)
		return
	}
	hash := sha256.Sum256([]byte(ns + "/" + sa))
	source := "wake:" + hex.EncodeToString(hash[:16])
	if strings.TrimSpace(body.Key) == "" {
		body.Key = source
	} else {
		key, err := agentsv1alpha1.CanonicalKey(body.Key)
		if err != nil {
			jsonError(w, fmt.Errorf("invalid wake key"), 400)
			return
		}
		body.Key = key
	}
	now := metav1.Now()
	if body.At != nil {
		if body.At.After(now.AddDate(0, 0, 1)) {
			jsonError(w, fmt.Errorf("wake time is in the future"), 400)
			return
		}
		now = *body.At
	}
	if err := h.Intake.WakeTask(r.Context(), namespace, name, source, body.Key, now); err != nil {
		jsonError(w, fmt.Errorf("wake unavailable"), 503)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}
