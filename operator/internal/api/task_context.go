package api

import (
	"fmt"
	"net/http"
	"strings"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	"github.com/codemowers/agent/operator/internal/mcpcatalog"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func taskGoalText(text string) string {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "Goal:\n") {
		goal, _, _ := strings.Cut(strings.TrimPrefix(text, "Goal:\n"), "\n\nAvailable MCP servers:")
		return strings.TrimSpace(goal)
	}
	return text
}

func (h *Handler) taskContext(w http.ResponseWriter, r *http.Request) {
	identity, ok := h.authenticatedCaller(w, r)
	if !ok {
		return
	}
	var agent agentsv1alpha1.Agent
	if err := h.Client.Get(r.Context(), client.ObjectKey{Namespace: r.PathValue("namespace"), Name: r.PathValue("name")}, &agent); err != nil {
		jsonError(w, err, http.StatusNotFound)
		return
	}
	allowed, err := h.canAccessAgent(r, identity, &agent, verbRead)
	if err != nil {
		jsonError(w, err, http.StatusServiceUnavailable)
		return
	}
	if !allowed {
		jsonError(w, fmt.Errorf("access to Agent denied"), http.StatusForbidden)
		return
	}
	sa := agentsv1alpha1.WorkerServiceAccount(&agent)
	servers, complete := mcpcatalog.AuthorizedServers(r.Context(), h.Client, agent.Namespace, sa)
	mailboxes, mailboxesComplete := mcpcatalog.AuthorizedMailboxes(r.Context(), h.Client, &agent, agent.Namespace, sa)
	if !complete || !mailboxesComplete {
		jsonError(w, fmt.Errorf("MCP purposes could not be loaded"), http.StatusServiceUnavailable)
		return
	}
	endpoints := make([]agentsv1alpha1.MCPEndpoint, len(servers))
	for i, server := range servers {
		endpoints[i] = agentsv1alpha1.MCPEndpoint{Name: server.Name, Description: server.Description}
	}
	var lines []string
	for _, endpoint := range agentsv1alpha1.WorkerMCPEndpoints(h.HarnessNamespace, agent.Namespace, endpoints, mailboxes) {
		purpose := endpoint.Description
		if purpose == "" {
			purpose = "Purpose not provided by this MCP registration."
		}
		lines = append(lines, "- "+endpoint.Name+": "+purpose)
	}
	context := "Available MCP servers:\n" + strings.Join(lines, "\n") +
		"\n\nThese servers and the checked-out repository provide context, not an assignment. If the goal is unclear, ask what to do and what outcome is expected before editing, building or deploying."
	jsonOK(w, map[string]string{"context": context})
}
