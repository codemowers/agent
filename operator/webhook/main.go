// agent-webhook authenticates requests with protocol and binding CRs, evaluates CEL, and
// posts activity metadata to the operator intake.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"
)

func envOrDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// userAgent identifies harness-owned HTTP requests.
const userAgent = "codemowers-agent (+https://github.com/codemowers/agent)"

func readToken(path string) (string, error) {
	token, err := os.ReadFile(path)
	return strings.TrimSpace(string(token)), err
}

func main() {
	resolver, err := newKubeHookResolver()
	if err != nil {
		slog.Error("Kubernetes receiver resolver unavailable", "err", err)
		os.Exit(1)
	}
	pub := &publisher{url: os.Getenv("AGENT_INTAKE_URL"), tokenFile: envOrDefault("AGENT_INTAKE_TOKEN_FILE", "/var/run/agent-intake/token"), resolver: newCachedResolver(resolver),
		githubMeta: newGitHubMetaCache(&http.Client{Timeout: 10 * time.Second})}
	// Only these peers may supply the client address in X-Forwarded-For.
	pub.trustedProxies, err = parsePrefixes(strings.Fields(os.Getenv("WEBHOOK_TRUSTED_PROXIES")))
	if err != nil {
		slog.Error("invalid WEBHOOK_TRUSTED_PROXIES", "err", err)
		os.Exit(1)
	}
	if pub.url == "" {
		slog.Error("AGENT_INTAKE_URL is required")
		os.Exit(1)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("POST /hooks/{receiver}", logHook(pub.receiverHandler))
	mux.HandleFunc("POST /hooks/{namespace}/{receiver}", logHook(pub.receiverHandler))
	addr := envOrDefault("LISTEN_ADDR", ":8080")
	slog.Info("webhook handler listening", "addr", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		slog.Error("server error", "err", err)
		os.Exit(1)
	}
}

// hookRecorder captures the outcome of a /hooks request for its log line.
type hookRecorder struct {
	http.ResponseWriter
	status    int
	published int
	// reason is the handler's own error text for a failed request; success
	// bodies, which may echo sender data, are never captured.
	reason string
}

func (r *hookRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *hookRecorder) Write(data []byte) (int, error) {
	if r.status >= 400 && len(r.reason) < 200 {
		r.reason += strings.TrimSpace(string(data[:min(len(data), 200-len(r.reason))]))
	}
	return r.ResponseWriter.Write(data)
}

// logHook logs every hit before parsing and its outcome afterwards. Only
// route names, status and counts are logged: never bodies, headers, query
// strings or keys.
func logHook(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		attrs := []any{"namespace", r.PathValue("namespace"), "receiver", r.PathValue("receiver")}
		slog.Info("webhook request", attrs...)
		recorder := &hookRecorder{ResponseWriter: w, status: http.StatusOK}
		started := time.Now()
		next(recorder, r)
		attrs = append(attrs, "status", recorder.status, "published", recorder.published, "duration", time.Since(started))
		if recorder.reason != "" {
			attrs = append(attrs, "reason", recorder.reason)
		}
		slog.Info("webhook response", attrs...)
	}
}

type publisher struct {
	url, tokenFile string
	resolver       receiverResolver
	githubMeta     *githubMetaCache
	trustedProxies []netip.Prefix
	publish        func(event normalizedEvent) error
}

func (p *publisher) publishEnvelope(event normalizedEvent) error {
	token, err := readToken(p.tokenFile)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(p.url, "/")+"/internal/v1/events", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	res, err := (&http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		// The intake answers with its own short error text, never event data.
		var body struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(res.Body, 1024)).Decode(&body)
		return fmt.Errorf("intake HTTP %d: %s", res.StatusCode, body.Error)
	}
	return nil
}
