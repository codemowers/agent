package mcpcatalog

import (
	"context"
	"slices"
	"strings"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type Server struct {
	Name, URL, Audience, Description string
	Credential                       bool
}

func description(raw string) string {
	value := []rune(strings.Join(strings.Fields(raw), " "))
	if len(value) > 500 {
		value = value[:500]
	}
	return string(value)
}

func AuthorizedMailboxes(ctx context.Context, c client.Client, agent *agentsv1alpha1.Agent, namespace, sa string) ([]string, bool) {
	var mailboxes agentsv1alpha1.MailboxList
	if err := c.List(ctx, &mailboxes, client.InNamespace(namespace)); err != nil {
		log.FromContext(ctx).Error(err, "list Mailboxes for worker attachment")
		return nil, false
	}
	var names []string
	complete := true
	for _, mailbox := range mailboxes.Items {
		if mailbox.Spec.AgentRef != "" && mailbox.Spec.AgentRef != agent.Name {
			continue
		}
		for _, verb := range []string{"send", "read"} {
			review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
				User:   "system:serviceaccount:" + namespace + ":" + sa,
				Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + namespace, "system:authenticated"},
				ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: namespace, Verb: verb,
					Group: agentsv1alpha1.GroupVersion.Group, Resource: "mailboxes", Name: mailbox.Name},
			}}
			if err := c.Create(ctx, review); err != nil {
				log.FromContext(ctx).Error(err, "review Mailbox access", "mailbox", mailbox.Name)
				complete = false
				break
			}
			if review.Status.Allowed {
				names = append(names, mailbox.Name)
				break
			}
		}
	}
	slices.Sort(names)
	return names, complete
}

func AuthorizedServers(ctx context.Context, c client.Client, namespace, sa string) ([]Server, bool) {
	logger := log.FromContext(ctx)
	byName := map[string]Server{}
	complete := true
	allowed := func(scope, resource, name string) bool {
		review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   "system:serviceaccount:" + namespace + ":" + sa,
			Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + namespace, "system:authenticated"},
			ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: scope, Verb: "use",
				Group: agentsv1alpha1.GroupVersion.Group, Resource: resource, Name: name},
		}}
		if err := c.Create(ctx, review); err != nil {
			logger.Error(err, "review MCP server access", "server", name)
			complete = false
			return false
		}
		return review.Status.Allowed
	}
	var cluster agentsv1alpha1.ClusterMCPServerList
	if err := c.List(ctx, &cluster); err != nil {
		logger.Error(err, "list ClusterMCPServers for worker attachment")
		complete = false
	}
	for _, server := range cluster.Items {
		if allowed("", "clustermcpservers", server.Name) {
			byName[server.Name] = Server{Name: server.Name, URL: server.Spec.URL, Audience: server.Spec.TokenAudience(), Credential: server.Spec.Credential, Description: description(server.Annotations["kubernetes.io/description"])}
		}
	}
	var local agentsv1alpha1.MCPServerList
	if err := c.List(ctx, &local, client.InNamespace(namespace)); err != nil {
		logger.Error(err, "list MCPServers for worker attachment")
		complete = false
	}
	for _, server := range local.Items {
		if allowed(namespace, "mcpservers", server.Name) {
			byName[server.Name] = Server{Name: server.Name, URL: server.Spec.URL, Audience: server.Spec.TokenAudience(), Credential: server.Spec.Credential, Description: description(server.Annotations["kubernetes.io/description"])}
		}
	}
	servers := make([]Server, 0, len(byName))
	for _, server := range byName {
		servers = append(servers, server)
	}
	slices.SortFunc(servers, func(a, b Server) int { return strings.Compare(a.Name, b.Name) })
	return servers, complete
}
