package buildrun

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/codemowers/agent/operator/internal/processes"
)

type Result struct {
	State       string    `json:"state"`
	Error       string    `json:"error,omitempty"`
	Tail        []string  `json:"tail"`
	Images      []Image   `json:"images,omitempty"`
	CompletedAt time.Time `json:"completedAt"`
}
type Image struct {
	Name string `json:"name"`
	Tag  string `json:"tag,omitempty"`
}

// Stage names which skaffold or kubectl invocation produced a result.
type Stage string

const (
	StageRender    Stage = "render"
	StagePreflight Stage = "admission preflight"
	StageBuild     Stage = "build"
	StageDeploy    Stage = "deploy"
)

// Failures the model cannot repair from the checkout, in any stage.
var infrastructureErrors = []string{"no space left on device", "insufficient storage", "push rejected", "unauthorized", "authentication required", "denied:", "forbidden", "admission webhook", "admission policy", "violates podsecurity", "unschedulable", "failedscheduling", "failed to schedule", "exceeded quota", "insufficient memory", "insufficient cpu", "no nodes available", "failed to push", "error pushing", "blob upload", "registry returned", "500 internal server error", "502 bad gateway", "503 service unavailable", "imagepullbackoff", "errimagepull", "unable to connect to the server", "connection refused", "i/o timeout"}

// The harness built the command line, so a usage error is a harness defect.
var usageErrors = []string{"unknown flag:", "unknown shorthand flag:", "unknown command", "flag needs an argument:"}

// Classify decides whether a failed stage can be fixed from the checkout.
// Rendering runs offline from repository files, so only harness usage errors
// block it; the other stages talk to the cluster or registry.
func Classify(stage Stage, output string, err error) string {
	if err == nil {
		return "succeeded"
	}
	lower := strings.ToLower(output)
	fragments := append([]string{}, usageErrors...)
	if stage != StageRender {
		fragments = append(fragments, infrastructureErrors...)
	}
	for _, fragment := range fragments {
		if strings.Contains(lower, fragment) {
			return "blocked"
		}
	}
	return "failed"
}

const serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// WriteKubeconfig writes an in-cluster kubeconfig with one context named
// context, using the Pod's rotating token. impersonate, when set, makes every
// request act as that user.
func WriteKubeconfig(path, context, namespace, impersonate string) error {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if port == "" {
		port = "443"
	}
	user := map[string]any{"tokenFile": serviceAccountDir + "/token"}
	if impersonate != "" {
		user["as"] = impersonate
	}
	config := map[string]any{"apiVersion": "v1", "kind": "Config", "current-context": context,
		"clusters": []any{map[string]any{"name": "in-cluster", "cluster": map[string]any{"server": "https://" + net.JoinHostPort(host, port), "certificate-authority": serviceAccountDir + "/ca.crt"}}},
		"users":    []any{map[string]any{"name": context, "user": user}},
		"contexts": []any{map[string]any{"name": context, "context": map[string]any{"cluster": "in-cluster", "user": context, "namespace": namespace}}}}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, _ := json.Marshal(config)
	return os.WriteFile(path, data, 0600)
}

// PrepareShellKube gives the worker shell a kubeconfig for its own token,
// defaulting to the Agent's deploy namespace.
func PrepareShellKube(home string) error {
	if _, err := os.Stat(filepath.Join(serviceAccountDir, "token")); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	if os.Getenv("KUBECONFIG") != "" {
		return nil
	}
	namespace := os.Getenv("SKAFFOLD_NAMESPACE")
	if namespace == "" {
		data, err := os.ReadFile(filepath.Join(serviceAccountDir, "namespace"))
		if err != nil {
			return err
		}
		namespace = strings.TrimSpace(string(data))
	}
	path := filepath.Join(home, ".kube", "config")
	if err := WriteKubeconfig(path, "in-cluster", namespace, ""); err != nil {
		return err
	}
	return os.Setenv("KUBECONFIG", path)
}

// Plan is one build and deploy, fully decided by the build service.
type Plan struct {
	Dir, Profile     string
	Cluster          Cluster
	DefaultRepo      string
	DeployNamespace  string
	BuildKubeconfig  string // the build service's own identity
	DeployKubeconfig string // impersonates the Agent's ServiceAccount
	Home             string
	Output           func(string)
}

func Run(ctx context.Context, p Plan) Result {
	// skaffold.env in the checkout would override registry, namespace or file.
	_ = os.Remove(filepath.Join(p.Dir, "skaffold.env"))
	if err := prepare(ctx, p.Dir, p.Profile, p.Cluster); err != nil {
		if p.Output != nil {
			p.Output(err.Error())
		}
		return Result{State: "failed", Error: err.Error(), CompletedAt: time.Now().UTC()}
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Minute)
	defer cancel()
	artifacts := filepath.Join(p.Home, "artifacts.json")
	manifests := filepath.Join(p.Home, "preflight.yaml")
	var tail []string
	for _, step := range p.steps(artifacts, manifests) {
		if step.stage == StagePreflight && p.Output != nil {
			p.Output("Checking rendered manifests with server-side admission before building images...")
		}
		stepTail, output, err := p.command(ctx, step.kubeconfig, step.name, step.args)
		tail = append(tail, stepTail...)
		if err != nil {
			return result(step.stage, tail, output, err, nil)
		}
	}
	return result(StageDeploy, tail, "", nil, builtImages(artifacts))
}

type step struct {
	stage            Stage
	kubeconfig, name string
	args             []string
}

// steps renders manifests with the image references the build will push,
// without building, and asks admission as the Agent's identity before Kaniko
// starts. The dry run cannot create resources.
func (p Plan) steps(artifacts, manifests string) []step {
	common := []string{"--interactive=false", "--update-check=false"}
	if p.Profile != "" {
		common = append(common, "--profile", p.Profile)
	}
	return []step{
		{StageRender, p.DeployKubeconfig, "skaffold", append([]string{"render", "--namespace", p.DeployNamespace, "--default-repo", p.DefaultRepo, "--digest-source=tag", "--offline=true", "--output", manifests}, common...)},
		{StagePreflight, p.DeployKubeconfig, "kubectl", []string{"--context", "deploy", "--namespace", p.DeployNamespace, "apply", "--dry-run=server", "-f", manifests}},
		{StageBuild, p.BuildKubeconfig, "skaffold", append([]string{"build", "--kube-context", "build", "--default-repo", p.DefaultRepo, "--push=true", "--file-output", artifacts}, common...)},
		{StageDeploy, p.DeployKubeconfig, "skaffold", append([]string{"deploy", "--kube-context", "deploy", "--namespace", p.DeployNamespace, "--build-artifacts", artifacts, "--status-check=true"}, common...)},
	}
}

func result(stage Stage, tail []string, output string, err error, images []Image) Result {
	if len(tail) > 100 {
		tail = tail[len(tail)-100:]
	}
	r := Result{State: Classify(stage, output, err), Tail: tail, Images: images, CompletedAt: time.Now().UTC()}
	if err != nil {
		message := err.Error()
		if len(tail) > 0 {
			message = tail[len(tail)-1]
		}
		var serverErrors []string
		for _, line := range tail {
			if strings.Contains(line, "Error from server") {
				serverErrors = append(serverErrors, line)
			}
		}
		if len(serverErrors) > 0 {
			message = strings.Join(serverErrors, "\n")
		}
		r.Error = fmt.Sprintf("%s: %s", stage, message)
	}
	return r
}

func builtImages(path string) []Image {
	var file struct {
		Builds []struct {
			ImageName string `json:"imageName"`
			Tag       string `json:"tag"`
		} `json:"builds"`
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &file) != nil {
		return nil
	}
	images := []Image{}
	for _, b := range file.Builds {
		images = append(images, Image{Name: b.ImageName, Tag: b.Tag})
	}
	return images
}

// command runs with a minimal environment: nothing from the service process
// or the repository selects registries, contexts or namespaces.
func (p Plan) command(ctx context.Context, kubeconfig, name string, args []string) ([]string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = p.Dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + p.Home, "TMPDIR=" + p.Home, "KUBECONFIG=" + kubeconfig, "SKAFFOLD_UPDATE_CHECK=false"}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "", err
	}
	cmd.Stderr = cmd.Stdout
	if err := processes.Start(cmd); err != nil {
		return nil, "", fmt.Errorf("start %s: %w", name, err)
	}
	tail := []string{}
	var lines strings.Builder
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if len(line) > 4000 {
			line = line[:4000]
		}
		tail = append(tail, line)
		if len(tail) > 100 {
			tail = tail[1:]
		}
		if lines.Len() < 1<<20 {
			lines.WriteString(line + "\n")
		}
		if p.Output != nil {
			p.Output(line)
		}
	}
	scanErr := scanner.Err()
	err = processes.Wait(cmd)
	if scanErr != nil && err == nil {
		err = scanErr
	}
	return tail, lines.String(), err
}
