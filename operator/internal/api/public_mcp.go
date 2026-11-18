package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	"github.com/codemowers/agent/operator/internal/feedmcp"
	"github.com/codemowers/agent/operator/internal/mcpserver"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type browserSession struct {
	User    string
	Expires time.Time
}

func (h *Handler) publicMCPClientConfig(w http.ResponseWriter, r *http.Request) {
	if h.MCPClientID == "" {
		http.NotFound(w, r)
		return
	}
	jsonOK(w, map[string]any{"clientId": h.MCPClientID, "issuer": h.Issuer, "scopes": []string{"openid", "profile", "groups", "offline_access"}})
}

func (h *Handler) publicMCPMetadata(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("server")
	if !h.publicMCPEnabled(name) {
		http.NotFound(w, r)
		return
	}
	jsonOK(w, map[string]any{"resource": strings.TrimRight(h.Origin, "/") + "/mcp/" + name,
		"authorization_servers": []string{h.Issuer}, "bearer_methods_supported": []string{"header"},
		"scopes_supported": []string{"openid", "profile", "groups", "offline_access"}})
}

func (h *Handler) publicMCPEnabled(name string) bool {
	return name == "browser" && h.PublicBrowserNamespace != "" && h.PublicBrowserName != "" || name == "feeds" && h.PublicFeedsEnabled
}

func (h *Handler) publicMCP(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("server")
	if !h.publicMCPEnabled(name) {
		http.NotFound(w, r)
		return
	}
	resource := strings.TrimRight(h.Origin, "/") + "/mcp/" + name
	verifier, ok := h.publicMCPVerifiers.Load(name)
	if !ok {
		v, err := newOIDCVerifier(h.Issuer, h.Origin)
		if err != nil {
			http.Error(w, "OIDC unavailable", 503)
			return
		}
		v.audience = resource
		verifier, _ = h.publicMCPVerifiers.LoadOrStore(name, tokenVerifier(v))
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	identity := caller{}
	var err error
	if token != "" {
		identity, err = verifier.(tokenVerifier).Verify(r.Context(), token)
	}
	if err != nil || token == "" {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="openid profile groups offline_access"`, strings.TrimRight(h.Origin, "/")+"/.well-known/oauth-protected-resource/mcp/"+name))
		http.Error(w, "unauthorized", 401)
		return
	}
	registration, namespace, resourceType := "feeds", "", "clustermcpservers"
	if name == "browser" {
		registration, namespace, resourceType = h.PublicBrowserName, h.PublicBrowserNamespace, "mcpservers"
	}
	allowed, err := h.Reviewer.Allowed(r.Context(), identity, resourceType, "use", namespace, registration)
	if err != nil {
		http.Error(w, "access check unavailable", 503)
		return
	}
	if !allowed {
		http.Error(w, "MCP use denied", 403)
		return
	}
	if name == "browser" {
		h.publicBrowser(w, r, identity)
		return
	}
	h.publicFeeds(w, r, identity)
}

func (h *Handler) publicBrowser(w http.ResponseWriter, r *http.Request, identity caller) {
	var registration agentsv1alpha1.MCPServer
	if err := h.Client.Get(r.Context(), client.ObjectKey{Namespace: h.PublicBrowserNamespace, Name: h.PublicBrowserName}, &registration); err != nil {
		http.Error(w, "browser registration unavailable", 503)
		return
	}
	target, err := url.Parse(registration.Spec.URL)
	if err != nil || target.Scheme != "http" || !(strings.HasSuffix(target.Hostname(), ".svc") || strings.HasSuffix(target.Hostname(), ".svc.cluster.local")) || target.User != nil || target.RawQuery != "" || target.Fragment != "" || registration.Spec.Credential {
		http.Error(w, "invalid private browser backend", 503)
		return
	}
	session := r.Header.Get("Mcp-Session-Id")
	if session != "" {
		value, ok := h.browserSessions.Load(session)
		if !ok || value.(browserSession).User != identity.user || time.Now().After(value.(browserSession).Expires) {
			http.Error(w, "browser session unavailable", 404)
			return
		}
		h.browserSessions.Store(session, browserSession{identity.user, time.Now().Add(time.Hour)})
	}
	proxy := &httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) {
		p.Out.URL.Scheme = target.Scheme
		p.Out.URL.Host = target.Host
		p.Out.URL.Path = target.Path
		p.Out.URL.RawPath = ""
		p.Out.URL.RawQuery = ""
		p.Out.Host = target.Host
		p.Out.Header.Del("Authorization")
		p.Out.Header.Del("Cookie")
		p.Out.Header.Del("Origin")
	}, ModifyResponse: func(response *http.Response) error {
		response.Header.Del("Set-Cookie")
		if id := response.Header.Get("Mcp-Session-Id"); id != "" {
			if value, loaded := h.browserSessions.LoadOrStore(id, browserSession{identity.user, time.Now().Add(time.Hour)}); loaded && value.(browserSession).User != identity.user {
				return errors.New("browser session collision")
			}
		}
		if r.Method == http.MethodDelete && response.StatusCode < 300 {
			h.browserSessions.Delete(session)
		}
		// Remove expired bindings during ordinary traffic; no background goroutine.
		h.browserSessions.Range(func(key, value any) bool {
			if time.Now().After(value.(browserSession).Expires) {
				h.browserSessions.Delete(key)
			}
			return true
		})
		return nil
	}}
	proxy.ServeHTTP(w, r)
}

func (h *Handler) publicFeeds(w http.ResponseWriter, r *http.Request, identity caller) {
	mcpserver.Server{Name: "agent-feeds", Title: "Feeds", MaxBody: 64 << 10, Tools: feedmcp.Tools(true),
		Instructions: "Read recent public feed items in a namespace you can access. Pass namespace explicitly. Feed availability does not define your task.",
		Call: func(name string, raw json.RawMessage) (any, error) {
			var args struct {
				Namespace string `json:"namespace"`
			}
			if json.Unmarshal(raw, &args) != nil || args.Namespace == "" {
				return nil, errors.New("namespace is required")
			}
			allowed, err := h.Reviewer.Allowed(r.Context(), identity, "feeds", "list", args.Namespace, "")
			if err != nil {
				return nil, errors.New("access check unavailable")
			}
			if !allowed {
				return mcpserver.Text("Feed list denied in namespace "+args.Namespace, true), nil
			}
			return feedmcp.Call(r.Context(), h.mcpReader(), args.Namespace, name, raw), nil
		},
	}.Serve(w, r)
}
