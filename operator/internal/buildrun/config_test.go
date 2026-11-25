package buildrun

import (
	"strings"
	"testing"
)

var testCluster = Cluster{Namespace: "builds", DockerConfigSecret: "build-x", CacheRepo: "zot.test/cache/demo"}

func TestRewritePlacesEveryBuildOnClusterKaniko(t *testing.T) {
	out, err := Rewrite([]byte(`apiVersion: skaffold/v4beta11
kind: Config
build:
  local: {push: false}
  cluster: {namespace: elsewhere}
  artifacts:
  - image: app
    docker: {dockerfile: build/Dockerfile, target: run}
  - image: worker
profiles:
- name: dev
  build:
    artifacts:
    - image: app
manifests:
  rawYaml: [k8s/*.yaml]
`), testCluster)
	if err != nil {
		t.Fatal(err)
	}
	docs, err := documents(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := verify(out, testCluster); err != nil {
		t.Fatal(err)
	}
	build := docs[0]["build"].(map[string]any)
	if _, ok := build["local"]; ok {
		t.Fatal("local builder kept")
	}
	first := build["artifacts"].([]any)[0].(map[string]any)
	kaniko := first["kaniko"].(map[string]any)
	if first["docker"] != nil || kaniko["dockerfile"] != "build/Dockerfile" || kaniko["target"] != "run" || kaniko["cache"].(map[string]any)["repo"] != "zot.test/cache/demo" {
		t.Fatal(first)
	}
	profile := docs[0]["profiles"].([]any)[0].(map[string]any)["build"].(map[string]any)
	if profile["cluster"].(map[string]any)["namespace"] != "builds" {
		t.Fatal(profile)
	}
	if docs[0]["manifests"] == nil {
		t.Fatal("manifests dropped")
	}
}

func TestRewriteRejectsCommandExecution(t *testing.T) {
	for _, config := range []string{
		"apiVersion: skaffold/v4beta11\nkind: Config\nbuild:\n  artifacts:\n  - image: app\n    custom: {buildCommand: ./x}\n",
		"apiVersion: skaffold/v4beta11\nkind: Config\nprofiles:\n- name: p\n  build:\n    artifacts:\n    - image: app\n      hooks: {before: [{command: [sh]}]}\n",
		"apiVersion: skaffold/v4beta11\nkind: Config\nrequires:\n- path: ../other\n",
	} {
		if _, err := Rewrite([]byte(config), testCluster); err == nil || !strings.Contains(err.Error(), "remove it") {
			t.Fatalf("%q: %v", config, err)
		}
	}
}
