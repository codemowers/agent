package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var modelNamePattern = regexp.MustCompile(`^[^\x00-\x20\x7f]{1,200}$`)
var githubUsernamePattern = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,37}[a-zA-Z0-9])?$`)
var numericUsernamePattern = regexp.MustCompile(`^[0-9]+$`)

func githubUsername(value string) string {
	if githubUsernamePattern.MatchString(value) && !numericUsernamePattern.MatchString(value) {
		return value
	}
	return ""
}

func agentGitHubUsername(agent *agentsv1alpha1.Agent) string {
	if value := githubUsername(agent.Annotations["codemowers.ai/github-username"]); value != "" {
		return value
	}
	for _, provider := range agent.Spec.GitProviders {
		if provider.Type == "github" && strings.TrimRight(provider.ServerURL, "/") == "https://github.com" {
			return githubUsername(agent.Name)
		}
	}
	return ""
}

func (h *Handler) me(w http.ResponseWriter, r *http.Request) {
	identity, ok := h.authenticatedCaller(w, r)
	if !ok {
		return
	}
	name := identity.name
	if name == "" {
		name = identity.username
	}
	if name == "" {
		name = identity.user
	}
	jsonOK(w, map[string]string{"name": name, "subject": identity.user, "githubUsername": githubUsername(identity.username)})
}

type modelChoice struct {
	Name  string `json:"name"`
	Label string `json:"label"`
}

type providerModels struct {
	Name    string        `json:"name"`
	Models  []modelChoice `json:"models"`
	Options []modelOption `json:"options"`
	Warning string        `json:"warning,omitempty"`
}

// modelOption is a request setting a provider understands: the Messages API
// effort, or a variable its chat template reads.
type modelOption struct {
	Name    string   `json:"name"`
	Field   string   `json:"field"` // "effort" or "chatTemplateKwargs"
	Values  []string `json:"values"`
	Default string   `json:"default,omitempty"`
}

var messagesEfforts = []string{"low", "medium", "high", "xhigh", "max"}

func (h *Handler) listAgentModels(w http.ResponseWriter, r *http.Request) {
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
	result := struct {
		Default   agentsv1alpha1.ModelSelection `json:"default"`
		Providers []providerModels              `json:"providers"`
	}{Default: agent.Spec.Model, Providers: make([]providerModels, len(agent.Spec.ModelProviders))}
	var secret corev1.Secret
	secretWarning := ""
	switch {
	case h.APIReader == nil:
		secretWarning = "Model discovery unavailable: Secret reader unavailable"
	default:
		if err := h.APIReader.Get(r.Context(), client.ObjectKey{Namespace: agent.Namespace, Name: agentsv1alpha1.CredentialSecret(&agent)}, &secret); err != nil {
			switch {
			case apierrors.IsNotFound(err):
				secretWarning = "Model discovery unavailable: credential Secret not found"
			case apierrors.IsForbidden(err):
				secretWarning = "Model discovery unavailable: credential Secret access denied"
			default:
				secretWarning = "Model discovery unavailable: credential Secret read failed"
			}
		}
	}
	var wg sync.WaitGroup
	for i, provider := range agent.Spec.ModelProviders {
		entry := &result.Providers[i]
		entry.Name, entry.Models, entry.Options = provider.Name, []modelChoice{}, []modelOption{}
		if secretWarning != "" {
			entry.Warning = secretWarning
			continue
		}
		key := secret.Data[agentsv1alpha1.ModelCredentialKey(provider)]
		if len(key) == 0 {
			entry.Warning = "Model discovery unavailable: configured credential key missing"
			continue
		}
		wg.Add(1)
		go func(provider agentsv1alpha1.ModelProvider, token string) {
			defer wg.Done()
			entry.Options = []modelOption{{Name: "effort", Field: "effort", Values: messagesEfforts}}
			models, err := discoverModels(r.Context(), provider, token, h.ModelHTTPClient)
			if err != nil {
				entry.Warning = "Model discovery unavailable: " + err.Error()
				return
			}
			entry.Models = models
		}(provider, string(key))
	}
	wg.Wait()
	jsonOK(w, result)
}

// validModelSelection accepts only a provider the Agent declares; the model
// name is whatever that provider serves.
func validModelSelection(agent *agentsv1alpha1.Agent, selection *agentsv1alpha1.ModelSelection) error {
	if selection == nil {
		return nil
	}
	if !modelNamePattern.MatchString(selection.Name) {
		return fmt.Errorf("invalid model name")
	}
	if _, ok := agent.ModelProvider(selection.Provider); !ok {
		return fmt.Errorf("Agent declares no model provider %q", selection.Provider)
	}
	if selection.Effort != "" && !slices.Contains(messagesEfforts, selection.Effort) {
		return fmt.Errorf("effort must be one of %s", strings.Join(messagesEfforts, ", "))
	}
	if len(selection.ChatTemplateKwargs) > 8 {
		return fmt.Errorf("at most 8 chat template variables")
	}
	for k, v := range selection.ChatTemplateKwargs {
		if !templateKwargName.MatchString(k) || len(v) > 64 {
			return fmt.Errorf("invalid chat template variable %q", k)
		}
	}
	return nil
}

var templateKwargName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,63}$`)

func discoverModels(ctx context.Context, model agentsv1alpha1.ModelProvider, token string, httpClient *http.Client) ([]modelChoice, error) {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	baseURL := strings.TrimRight(model.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	endpoint := baseURL + "/v1/models?limit=100"
	seen := make(map[string]bool)
	models := make([]modelChoice, 0)
	for page := 0; endpoint != "" && page < 10; page++ {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		request.Header.Set("x-api-key", token)
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("anthropic-version", "2023-06-01")
		request.Header.Set("User-Agent", "codemowers-agent (+https://github.com/codemowers/agent)")
		response, err := httpClient.Do(request)
		if err != nil {
			return nil, err
		}
		if response.StatusCode != http.StatusOK {
			response.Body.Close()
			return nil, fmt.Errorf("provider returned HTTP %d", response.StatusCode)
		}
		var body struct {
			Data []struct {
				ID          string `json:"id"`
				DisplayName string `json:"display_name"`
			} `json:"data"`
			HasMore bool   `json:"has_more"`
			LastID  string `json:"last_id"`
		}
		err = json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&body)
		response.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("invalid provider response")
		}
		for _, item := range body.Data {
			if !modelNamePattern.MatchString(item.ID) || seen[item.ID] {
				continue
			}
			seen[item.ID] = true
			label := item.DisplayName
			if label == "" {
				label = item.ID
			}
			models = append(models, modelChoice{Name: item.ID, Label: label})
		}
		if !body.HasMore {
			endpoint = ""
			break
		}
		if body.LastID == "" {
			return nil, fmt.Errorf("invalid provider pagination")
		}
		endpoint = baseURL + "/v1/models?limit=100&after_id=" + url.QueryEscape(body.LastID)
	}
	if endpoint != "" {
		return nil, fmt.Errorf("provider model list exceeded page limit")
	}
	sort.Slice(models, func(i, j int) bool { return models[i].Name < models[j].Name })
	return models, nil
}
