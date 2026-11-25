package v1alpha1

import (
	"fmt"
	"net/url"
	"strings"
)

// CredentialSecret names the Secret whose keys the Agent's worker container
// receives as environment variables.
func CredentialSecret(agent *Agent) string {
	return agent.Spec.CredentialSecretRef.Name
}

// ModelCredentialKey is the credential Secret key holding the provider's API key.
func ModelCredentialKey(provider ModelProvider) string {
	if provider.CredentialKeyRef != "" {
		return provider.CredentialKeyRef
	}
	return "AGENT_MODEL_API_KEY"
}

// ModelProvider returns the Agent's provider with that name.
func (a *Agent) ModelProvider(name string) (ModelProvider, bool) {
	for _, p := range a.Spec.ModelProviders {
		if p.Name == name {
			return p, true
		}
	}
	return ModelProvider{}, false
}

// TaskModel resolves the Task's model, or the Agent default, to a declared
// provider. A Task cannot reach a server the Agent does not declare.
func (a *Agent) TaskModel(task *Task) (ModelProvider, ModelSelection, error) {
	selection := a.Spec.Model
	if task.Spec.Model != nil {
		selection = *task.Spec.Model
	}
	provider, ok := a.ModelProvider(selection.Provider)
	if !ok {
		return ModelProvider{}, selection, fmt.Errorf("model provider %q is not declared by Agent %s", selection.Provider, a.Name)
	}
	return provider, selection, nil
}

// GitHubDotCom reports whether a GitHub provider is github.com or a GHE.com
// subdomain, which gh authenticates with GH_TOKEN rather than
// GH_ENTERPRISE_TOKEN.
func GitHubDotCom(serverURL string) bool {
	parsed, err := url.Parse(serverURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return host == "github.com" || strings.HasSuffix(host, ".ghe.com")
}

// GitProviderTokenKey is the credential Secret key, and the worker
// environment variable, holding the provider's token.
func GitProviderTokenKey(provider GitProvider) string {
	switch {
	case provider.CredentialKeyRef != "":
		return provider.CredentialKeyRef
	case provider.Type == "gitea":
		return "GITEA_TOKEN"
	case GitHubDotCom(provider.ServerURL):
		return "GH_TOKEN"
	default:
		return "GH_ENTERPRISE_TOKEN"
	}
}

// MCPTokenEnv is the credential Secret key, and the worker environment
// variable, holding the bearer token for a credentialed MCP server. Server
// names are DNS labels, so mapping dashes to underscores cannot collide.
func MCPTokenEnv(server string) string {
	return "MCP_" + strings.ToUpper(strings.ReplaceAll(server, "-", "_")) + "_TOKEN"
}
