// agent-builder is the build service. A worker POSTs its checkout with a
// projected token; the service builds with cluster Kaniko in the shared builds
// namespace under its own identity, pushes with a token minted for the Agent's
// ServiceAccount, and deploys while impersonating that ServiceAccount.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	"github.com/codemowers/agent/operator/internal/buildrun"
	"github.com/codemowers/agent/operator/internal/processes"
	"github.com/codemowers/agent/operator/internal/workerauth"
	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type service struct {
	kube             kubernetes.Interface
	reader           client.Reader
	audience         string
	buildNamespace   string
	registryHost     string
	cacheRepo        string
	cacheDockerAuths map[string]json.RawMessage
	slots            chan struct{}
	log              *slog.Logger
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	go processes.Reap(ctx)
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := agentsv1alpha1.AddToScheme(scheme); err != nil {
		return err
	}
	reader, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	s := &service{kube: kube, reader: reader, log: slog.New(slog.NewJSONHandler(os.Stdout, nil)),
		audience:       agentsv1alpha1.ServiceAudience(agentsv1alpha1.BuilderURL(required("HARNESS_NAMESPACE"))),
		buildNamespace: required("BUILD_NAMESPACE"), registryHost: required("REGISTRY_HOST"),
		cacheRepo: os.Getenv("CACHE_REPO"), slots: make(chan struct{}, 4)}
	if path := os.Getenv("CACHE_DOCKER_CONFIG"); path != "" {
		var config struct {
			Auths map[string]json.RawMessage `json:"auths"`
		}
		data, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(data, &config) != nil {
			return fmt.Errorf("read cache registry credential %s", path)
		}
		s.cacheDockerAuths = config.Auths
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	mux.HandleFunc("POST /v1/builds", s.build)
	server := &http.Server{Addr: ":8080", Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func required(name string) string {
	value := os.Getenv(name)
	if value == "" {
		fmt.Fprintf(os.Stderr, "%s is required\n", name)
		os.Exit(1)
	}
	return value
}

// agentEnv reads trusted Agent configuration from its worker template.
func agentEnv(agent *agentsv1alpha1.Agent, name string) string {
	for _, c := range agent.Spec.Template.Spec.Containers {
		if c.Name != "worker" {
			continue
		}
		for _, e := range c.Env {
			if e.Name == name {
				return e.Value
			}
		}
	}
	return ""
}

func (s *service) build(w http.ResponseWriter, r *http.Request) {
	scope, err := workerauth.Authenticate(r.Context(), s.kube.AuthenticationV1(), s.reader, r.Header.Get("Authorization"), s.audience)
	if err != nil {
		s.log.Info("build rejected", "reason", err.Error())
		http.Error(w, "worker authentication failed", http.StatusUnauthorized)
		return
	}
	deployNamespace := agentEnv(&scope.Agent, "SKAFFOLD_NAMESPACE")
	if deployNamespace == "" {
		http.Error(w, "Agent has no SKAFFOLD_NAMESPACE", http.StatusConflict)
		return
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-r.Context().Done():
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	flusher, _ := w.(http.Flusher)
	var mu sync.Mutex
	emit := func(event map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.NewEncoder(w).Encode(event)
		if flusher != nil {
			flusher.Flush()
		}
	}
	started := time.Now()
	logger := s.log.With("namespace", scope.Task.Namespace, "task", scope.Task.Name, "deployNamespace", deployNamespace)
	logger.Info("build started")
	result := s.run(r.Context(), r, scope, deployNamespace, func(line string) { emit(map[string]any{"type": "build", "text": line}) })
	logger.Info("build finished", "state", result.State, "seconds", int(time.Since(started).Seconds()))
	emit(map[string]any{"type": "result", "result": result})
}

func (s *service) run(ctx context.Context, r *http.Request, scope *workerauth.Scope, deployNamespace string, output func(string)) buildrun.Result {
	blocked := func(err error) buildrun.Result {
		output(err.Error())
		return buildrun.Result{State: "blocked", Error: err.Error(), CompletedAt: time.Now().UTC()}
	}
	failed := func(err error) buildrun.Result {
		output(err.Error())
		return buildrun.Result{State: "failed", Error: err.Error(), CompletedAt: time.Now().UTC()}
	}
	home, err := os.MkdirTemp("", "build-")
	if err != nil {
		return blocked(err)
	}
	defer os.RemoveAll(home)
	src := filepath.Join(home, "src")
	if err := os.Mkdir(src, 0700); err != nil {
		return blocked(err)
	}
	if err := buildrun.Extract(http.MaxBytesReader(nil, r.Body, buildrun.MaxSourceBytes), src); err != nil {
		return failed(err)
	}
	dir := filepath.Clean(filepath.FromSlash(r.URL.Query().Get("dir")))
	if filepath.IsAbs(dir) || dir == ".." || strings.HasPrefix(dir, ".."+string(filepath.Separator)) {
		return failed(errors.New("build directory must be inside the checkout"))
	}
	// The per-build Secret carries the registry credentials Kaniko mounts.
	secret, err := s.kube.CoreV1().Secrets(s.buildNamespace).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{GenerateName: "build-",
		Labels: map[string]string{"codemowers.ai/agent": scope.Agent.Name, "codemowers.ai/task-uid": string(scope.Task.UID)}}}, metav1.CreateOptions{})
	if err != nil {
		return blocked(fmt.Errorf("create build credential Secret: %w", err))
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = s.kube.CoreV1().Secrets(s.buildNamespace).Delete(cleanup, secret.Name, metav1.DeleteOptions{})
	}()
	// The push token is the Agent's ServiceAccount, so the registry applies
	// that Agent's RBAC in the deploy namespace; it ends with the worker Pod.
	expiry := int64(3600)
	token, err := s.kube.CoreV1().ServiceAccounts(scope.Pod.Namespace).CreateToken(ctx, scope.Pod.Spec.ServiceAccountName, &authv1.TokenRequest{Spec: authv1.TokenRequestSpec{
		Audiences: []string{strings.Split(s.registryHost, ":")[0]}, ExpirationSeconds: &expiry,
		BoundObjectRef: &authv1.BoundObjectReference{Kind: "Pod", APIVersion: "v1", Name: scope.Pod.Name, UID: scope.Pod.UID}}}, metav1.CreateOptions{})
	if err != nil {
		return blocked(fmt.Errorf("issue registry token: %w", err))
	}
	auths := map[string]any{}
	for host, auth := range s.cacheDockerAuths {
		auths[host] = auth
	}
	auths[s.registryHost] = map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte("serviceaccount:" + token.Status.Token))}
	config, _ := json.Marshal(map[string]any{"auths": auths})
	secret.Data = map[string][]byte{"config.json": config}
	if _, err := s.kube.CoreV1().Secrets(s.buildNamespace).Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		return blocked(fmt.Errorf("store build credential: %w", err))
	}
	serviceAccount := "system:serviceaccount:" + scope.Pod.Namespace + ":" + scope.Pod.Spec.ServiceAccountName
	buildConfig, deployConfig := filepath.Join(home, "build.kubeconfig"), filepath.Join(home, "deploy.kubeconfig")
	if err := buildrun.WriteKubeconfig(buildConfig, "build", s.buildNamespace, ""); err != nil {
		return blocked(err)
	}
	if err := buildrun.WriteKubeconfig(deployConfig, "deploy", deployNamespace, serviceAccount); err != nil {
		return blocked(err)
	}
	cache := ""
	if s.cacheRepo != "" {
		cache = s.cacheRepo + "/" + deployNamespace
	}
	return buildrun.Run(ctx, buildrun.Plan{
		Dir: filepath.Join(src, dir), Profile: r.URL.Query().Get("profile"),
		Cluster:     buildrun.Cluster{Namespace: s.buildNamespace, DockerConfigSecret: secret.Name, CacheRepo: cache},
		DefaultRepo: s.registryHost + "/" + deployNamespace, DeployNamespace: deployNamespace,
		BuildKubeconfig: buildConfig, DeployKubeconfig: deployConfig, Home: home, Output: output})
}
