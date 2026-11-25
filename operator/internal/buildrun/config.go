package buildrun

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/codemowers/agent/operator/internal/processes"
	"k8s.io/apimachinery/pkg/util/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

// Cluster is the build placement the build service imposes on every
// configuration: the model never chooses namespaces, registries or credentials.
type Cluster struct {
	Namespace          string
	DockerConfigSecret string
	CacheRepo          string
}

// forbidden keys execute commands or builders outside cluster Kaniko, or pull
// in configuration the build service has not inspected.
var forbidden = map[string]bool{"hooks": true, "custom": true, "buildpacks": true, "googleCloudBuild": true, "ko": true, "bazel": true, "jib": true, "postRenderers": true, "postRenderer": true, "requires": true}

func documents(data []byte) ([]map[string]any, error) {
	reader := yaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	docs := []map[string]any{}
	for {
		doc, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(doc)) == 0 {
			continue
		}
		raw, err := yaml.ToJSON(doc)
		if err != nil {
			return nil, err
		}
		var config map[string]any
		if err := json.Unmarshal(raw, &config); err != nil {
			return nil, err
		}
		if config == nil {
			continue
		}
		if config["kind"] != "Config" {
			return nil, fmt.Errorf("expected Skaffold Config")
		}
		docs = append(docs, config)
	}
	if len(docs) == 0 {
		return nil, fmt.Errorf("empty Skaffold config")
	}
	return docs, nil
}

func checkForbidden(value any) error {
	switch v := value.(type) {
	case map[string]any:
		for k, child := range v {
			if forbidden[k] {
				return fmt.Errorf("Skaffold %s may execute outside the cluster Kaniko workflow; remove it", k)
			}
			if err := checkForbidden(child); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range v {
			if err := checkForbidden(child); err != nil {
				return err
			}
		}
	}
	return nil
}

// placeBuild replaces a build section's builder with cluster Kaniko. Docker
// artifacts keep their Dockerfile and target; any other builder is rejected
// by checkForbidden first.
func placeBuild(build map[string]any, c Cluster) error {
	delete(build, "local")
	cluster := map[string]any{"namespace": c.Namespace, "dockerConfig": map[string]any{"secretName": c.DockerConfigSecret}}
	build["cluster"] = cluster
	artifacts, _ := build["artifacts"].([]any)
	for _, item := range artifacts {
		artifact, ok := item.(map[string]any)
		if !ok {
			return fmt.Errorf("invalid build artifact")
		}
		kaniko, _ := artifact["kaniko"].(map[string]any)
		if kaniko == nil {
			kaniko = map[string]any{}
		}
		if docker, ok := artifact["docker"].(map[string]any); ok {
			for _, key := range []string{"dockerfile", "target", "buildArgs"} {
				if value, ok := docker[key]; ok {
					if _, set := kaniko[key]; !set {
						kaniko[key] = value
					}
				}
			}
			delete(artifact, "docker")
		}
		if c.CacheRepo != "" {
			kaniko["cache"] = map[string]any{"repo": c.CacheRepo}
		}
		artifact["kaniko"] = kaniko
	}
	return nil
}

// Rewrite returns the effective configuration the build service runs.
func Rewrite(data []byte, c Cluster) ([]byte, error) {
	docs, err := documents(data)
	if err != nil {
		return nil, err
	}
	out := &bytes.Buffer{}
	for i, doc := range docs {
		if err := checkForbidden(doc); err != nil {
			return nil, err
		}
		if build, ok := doc["build"].(map[string]any); ok {
			if err := placeBuild(build, c); err != nil {
				return nil, err
			}
		}
		profiles, _ := doc["profiles"].([]any)
		for _, item := range profiles {
			if profile, ok := item.(map[string]any); ok {
				if build, ok := profile["build"].(map[string]any); ok {
					if err := placeBuild(build, c); err != nil {
						return nil, err
					}
				}
			}
		}
		data, err := sigsyaml.Marshal(doc)
		if err != nil {
			return nil, err
		}
		if i > 0 {
			out.WriteString("---\n")
		}
		out.Write(data)
	}
	return out.Bytes(), nil
}

// verify checks the effective configuration Skaffold resolved.
func verify(data []byte, c Cluster) error {
	docs, err := documents(data)
	if err != nil {
		return err
	}
	for _, doc := range docs {
		if err := checkForbidden(doc); err != nil {
			return err
		}
		build, _ := doc["build"].(map[string]any)
		if build == nil {
			continue
		}
		if _, ok := build["local"]; ok {
			return fmt.Errorf("effective Skaffold config builds locally")
		}
		cluster, _ := build["cluster"].(map[string]any)
		if cluster == nil || cluster["namespace"] != c.Namespace {
			return fmt.Errorf("effective Skaffold config does not build in %s", c.Namespace)
		}
		artifacts, _ := build["artifacts"].([]any)
		for _, item := range artifacts {
			if artifact, ok := item.(map[string]any); !ok || artifact["kaniko"] == nil {
				return fmt.Errorf("every build artifact must use Kaniko")
			}
		}
	}
	return nil
}

// prepare rewrites dir/skaffold.yaml in place, then validates what Skaffold
// resolves without running hooks.
func prepare(ctx context.Context, dir, profile string, c Cluster) error {
	path := filepath.Join(dir, "skaffold.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("skaffold.yaml not found in the build directory")
	}
	if len(data) > 1<<20 {
		return fmt.Errorf("Skaffold config exceeds 1 MiB")
	}
	effective, err := Rewrite(data, c)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, effective, 0600); err != nil {
		return err
	}
	args := []string{"diagnose", "--yaml-only"}
	if profile != "" {
		args = append(args, "--profile", profile)
	}
	cmd := exec.CommandContext(ctx, "skaffold", args...)
	cmd.Dir = dir
	out := &bytes.Buffer{}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := processes.Run(cmd); err != nil {
		return fmt.Errorf("skaffold diagnose: %s", out.String())
	}
	return verify(out.Bytes(), c)
}
