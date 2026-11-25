package buildrun

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		stage         Stage
		output, state string
	}{
		{StageBuild, "error pushing image: registry returned 503 Service Unavailable", "blocked"},
		{StageBuild, "pods is forbidden: User cannot create resource pods", "blocked"},
		{StageBuild, "FailedScheduling: 0/5 nodes are available", "blocked"},
		{StagePreflight, "admission webhook denied request", "blocked"},
		{StagePreflight, "Unable to connect to the server: dial tcp: i/o timeout", "blocked"},
		{StageRender, "unknown flag: --kube-context", "blocked"},
		{StageRender, "parsing manifests: forbidden key in kustomization.yaml", "failed"},
		{StageBuild, "main.go:7: undefined: server", "failed"},
		{StageDeploy, "deployment rollout timed out", "failed"},
	} {
		if got := Classify(tc.stage, tc.output, errors.New("exit 1")); got != tc.state {
			t.Errorf("%s %q: %s, want %s", tc.stage, tc.output, got, tc.state)
		}
	}
	if got := Classify(StageBuild, "successful compile of a forbidden-word example", nil); got != "succeeded" {
		t.Fatal(got)
	}
}

// Every flag the service passes must exist in the installed tools; the other
// tests use fakes that accept anything.
func TestStepFlagsExistInInstalledTools(t *testing.T) {
	p := Plan{Profile: "p", DefaultRepo: "r", DeployNamespace: "n", BuildKubeconfig: "b", DeployKubeconfig: "d"}
	for _, s := range p.steps("a.json", "m.yaml") {
		if _, err := exec.LookPath(s.name); err != nil {
			t.Logf("%s not installed; skipping %s", s.name, s.stage)
			continue
		}
		var command []string
		for _, arg := range s.args {
			if !strings.HasPrefix(arg, "-") {
				command = append(command, arg)
				continue
			}
			break
		}
		if s.name == "kubectl" {
			command = []string{"apply"}
		}
		help, err := exec.Command(s.name, append(command, "--help")...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v --help: %v\n%s", s.name, command, err, help)
		}
		global, err := exec.Command(s.name, "options").CombinedOutput()
		if err != nil {
			t.Fatalf("%s options: %v\n%s", s.name, err, global)
		}
		help = append(help, global...)
		for _, arg := range s.args {
			if flag, _, _ := strings.Cut(arg, "="); strings.HasPrefix(flag, "--") && !strings.Contains(string(help), flag+"=") && !strings.Contains(string(help), flag+" ") {
				t.Errorf("%s %s: %s %v does not accept %s", s.stage, s.name, s.name, command, flag)
			}
		}
	}
}

func TestAdmissionPreflightBlocksBeforeAnyImageBuild(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("skaffold.yaml", "apiVersion: skaffold/v4beta11\nkind: Config\nbuild:\n  artifacts:\n  - image: app\n    docker: {}\n", 0600)
	write("skaffold", `#!/bin/sh
case "$1" in
diagnose) cat skaffold.yaml ;;
render)
  while [ "$#" -gt 0 ]; do
    if [ "$1" = --output ]; then shift; printf 'apiVersion: v1\nkind: PersistentVolumeClaim\n' > "$1"; break; fi
    shift
  done ;;
*) touch "$HOME/image-build-started"; exit 99 ;;
esac
`, 0700)
	write("kubectl", `#!/bin/sh
case "$KUBECONFIG" in */agent-deploy-config) ;; *) echo 'wrong identity'; exit 90 ;; esac
case "$*" in *'--dry-run=server'*) ;; *) echo 'not a dry run'; exit 91 ;; esac
printf '%s\n' 'Error from server (Forbidden): PVC must set storageClassName' 'Error from server (Forbidden): persistent SQLite requires StatefulSet' 'kubectl apply: exit status 1'
exit 1
`, 0700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	result := Run(context.Background(), Plan{Dir: dir, Home: dir, Cluster: testCluster, DeployNamespace: "demo", BuildKubeconfig: "service-build-config", DeployKubeconfig: filepath.Join(dir, "agent-deploy-config")})
	if result.State != "blocked" || !strings.HasPrefix(result.Error, "admission preflight: ") || !strings.Contains(result.Error, "storageClassName") || !strings.Contains(result.Error, "StatefulSet") || len(result.Images) != 0 {
		t.Fatalf("preflight result: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(dir, "image-build-started")); !os.IsNotExist(err) {
		t.Fatalf("image build started before admission passed: %v", err)
	}
}
