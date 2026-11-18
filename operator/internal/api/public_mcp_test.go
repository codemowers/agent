package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type publicReviewer struct {
	allowedNamespace string
	use              bool
}

func (s publicReviewer) Allowed(_ context.Context, _ caller, resource, verb, namespace, name string) (bool, error) {
	if verb == "use" {
		return s.use && resource == "clustermcpservers" && name == "feeds", nil
	}
	return resource == "feeds" && verb == "list" && namespace == s.allowedNamespace, nil
}

func TestPublicFeedsIdentityAndNamespaceAuthorization(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := agentsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&agentsv1alpha1.Feed{ObjectMeta: metav1.ObjectMeta{Name: "visible", Namespace: "demo"}},
		&agentsv1alpha1.Feed{ObjectMeta: metav1.ObjectMeta{Name: "hidden", Namespace: "private"}},
	).Build()
	h := &Handler{Client: c, Origin: "https://dashboard.example", Issuer: "https://issuer/", PublicFeedsEnabled: true, Reviewer: publicReviewer{"demo", true}}
	h.publicMCPVerifiers.Store("feeds", tokenVerifier(fakeVerifier{}))
	handler := h.routes()
	for _, tc := range []struct {
		token, namespace string
		status           int
	}{{"", "demo", 401}, {"invalid", "demo", 401}, {"valid", "private", 200}, {"valid", "demo", 200}} {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_feeds","arguments":{"namespace":"` + tc.namespace + `"}}}`
		request := httptest.NewRequest("POST", "/mcp/feeds", strings.NewReader(body))
		if tc.token != "" {
			request.Header.Set("Authorization", "Bearer "+tc.token)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != tc.status {
			t.Fatalf("%+v: %d %s", tc, response.Code, response.Body.String())
		}
		if tc.namespace == "private" && !strings.Contains(response.Body.String(), `"isError":true`) {
			t.Fatal(response.Body.String())
		}
		if tc.status == 200 && (!strings.Contains(response.Body.String(), "visible") && tc.namespace == "demo" || strings.Contains(response.Body.String(), "hidden")) {
			t.Fatal(response.Body.String())
		}
		if tc.status == 401 && !strings.Contains(response.Header().Get("WWW-Authenticate"), "/.well-known/oauth-protected-resource/mcp/feeds") {
			t.Fatal("missing OAuth discovery")
		}
	}
	h.Reviewer = publicReviewer{"demo", false}
	req := httptest.NewRequest("POST", "/mcp/feeds", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	req.Header.Set("Authorization", "Bearer valid")
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, req)
	if result.Code != 403 {
		t.Fatal(result.Code)
	}
	metadata := httptest.NewRecorder()
	handler.ServeHTTP(metadata, httptest.NewRequest("GET", "/.well-known/oauth-protected-resource/mcp/feeds", nil))
	var resource map[string]any
	if json.Unmarshal(metadata.Body.Bytes(), &resource) != nil || resource["resource"] != "https://dashboard.example/mcp/feeds" {
		t.Fatal(metadata.Body.String())
	}
}

type proxyRoundTripper func(*http.Request) (*http.Response, error)

func (f proxyRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPublicBrowserStripsCredentialsAndBindsSessions(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := agentsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	registration := &agentsv1alpha1.MCPServer{ObjectMeta: metav1.ObjectMeta{Name: "browser", Namespace: "agents"}, Spec: agentsv1alpha1.MCPServerSpec{URL: "http://browser.demo.svc:8931/mcp"}}
	h := &Handler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(registration).Build(), PublicBrowserNamespace: "agents", PublicBrowserName: "browser"}
	saved := http.DefaultTransport
	defer func() { http.DefaultTransport = saved }()
	calls := 0
	http.DefaultTransport = proxyRoundTripper(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Origin") != "" || r.Host != "browser.demo.svc:8931" || r.URL.Path != "/mcp" {
			t.Errorf("credentials or public routing reached backend")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Mcp-Session-Id": []string{"private-session"}}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})
	for _, tc := range []struct {
		user, session string
		status        int
	}{{"alice", "", 200}, {"bob", "private-session", 404}, {"alice", "private-session", 200}} {
		req := httptest.NewRequest("POST", "https://dashboard/mcp/browser", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("Cookie", "secret")
		req.Header.Set("Origin", "https://dashboard")
		req.Header.Set("Mcp-Session-Id", tc.session)
		result := httptest.NewRecorder()
		h.publicBrowser(result, req, caller{user: tc.user})
		if result.Code != tc.status {
			t.Fatalf("%+v: %d", tc, result.Code)
		}
	}
	if calls != 2 {
		t.Fatal("cross-user session reached browser")
	}
}
