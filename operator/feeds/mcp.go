package main

import (
	"encoding/json"
	"net/http"

	authenticationclient "k8s.io/client-go/kubernetes/typed/authentication/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/codemowers/agent/operator/internal/feedmcp"
	"github.com/codemowers/agent/operator/internal/mcpserver"
)

// feedsMCP serves the recent items of the Feeds in a worker's own namespace.
// Feeds are public, so namespace alone scopes access.
type feedsMCP struct {
	audience string
	reader   client.Reader
	reviews  authenticationclient.AuthenticationV1Interface
}

func (s *feedsMCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/mcp" {
		http.NotFound(w, r)
		return
	}
	user, err := mcpserver.Authenticate(r.Context(), s.reviews, r.Header.Get("Authorization"), s.audience)
	namespace, _, ok := "", "", false
	if err == nil {
		namespace, _, ok = mcpserver.ServiceAccount(user)
	}
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	mcpserver.Server{Name: "agent-feeds", Title: "Feeds", MaxBody: 64 << 10, Tools: feedmcp.Tools(false),
		Instructions: "Recent items of the public feeds in this worker's namespace, with title, link, published and firstSeen times. " +
			"Pass the time in a feed wake or your last cut-off as since to get only newer items, then read the linked pages you need.",
		Call: func(name string, args json.RawMessage) (any, error) {
			return feedmcp.Call(r.Context(), s.reader, namespace, name, args), nil
		},
	}.Serve(w, r)
}
