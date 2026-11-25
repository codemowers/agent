package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"github.com/codemowers/agent/operator/internal/processes"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"sigs.k8s.io/yaml"
)

type provider struct {
	Type      string `json:"type"`
	ServerURL string `json:"serverURL"`
	TokenEnv  string `json:"tokenEnv"`
}
type credential struct{ Protocol, Host, Username, Password string }

func gitCredential(path string) error {
	if len(os.Args) < 4 || os.Args[len(os.Args)-1] != "get" {
		return nil
	}
	var c credential
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return err
	}
	fields := map[string]string{}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, "=")
		if ok {
			fields[k] = v
		}
	}
	if fields["protocol"] != c.Protocol || fields["host"] != c.Host {
		return nil
	}
	fmt.Printf("username=%s\npassword=%s\n", c.Username, c.Password)
	return nil
}
func command(ctx context.Context, dir, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	// Tool output can contain credentials; only report the command's exit status.
	if err := processes.Run(cmd); err != nil {
		return fmt.Errorf("%s failed: %w", name, err)
	}
	return nil
}
func prepareCredentials(ctx context.Context, home string) error {
	var providers []provider
	if raw := os.Getenv("AGENT_GIT_PROVIDERS"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &providers); err != nil {
			return err
		}
	}
	dir := os.Getenv("AGENT_CREDENTIAL_DIR")
	if dir == "" {
		return fmt.Errorf("credential memory directory required")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	ghHosts := map[string]any{}
	logins := []map[string]any{}
	githubCount, giteaCount := 0, 0
	for index, p := range providers {
		u, err := url.Parse(p.ServerURL)
		if err != nil || u.Host == "" || u.User != nil || u.Scheme != "https" && u.Scheme != "http" {
			return fmt.Errorf("invalid Git provider URL")
		}
		token := os.Getenv(p.TokenEnv)
		if token == "" {
			return fmt.Errorf("missing credential for Git provider %s", u.Host)
		}
		username := "x-access-token"
		if p.Type == "github" {
			githubCount++
			ghHosts[u.Host] = map[string]any{"user": "x-access-token", "oauth_token": token, "git_protocol": "https", "users": map[string]any{"x-access-token": map[string]string{"oauth_token": token}}}
		} else {
			giteaCount++
			username = "oauth2"
			logins = append(logins, map[string]any{"name": u.Host, "url": p.ServerURL, "token": token, "default": len(logins) == 0, "version_check": false})
		}
		path := filepath.Join(dir, fmt.Sprintf("git-%d.json", index))
		data, _ := json.Marshal(credential{u.Scheme, u.Host, username, token})
		if err := os.WriteFile(path, data, 0600); err != nil {
			return err
		}
		key := "credential." + p.ServerURL + ".helper"
		if err := command(ctx, home, "git", "config", "--global", "--replace-all", key, ""); err != nil {
			return err
		}
		// The helper path is operator-created and contains only a numeric index.
		helper := "! /usr/local/bin/agent-worker git-credential " + path
		if strings.ContainsAny(path, " \t\n'\"`$") {
			return fmt.Errorf("credential path contains shell metacharacters")
		}
		if err := command(ctx, home, "git", "config", "--global", "--add", key, helper); err != nil {
			return err
		}
	}
	ghDir := filepath.Join(dir, "gh")
	if err := os.MkdirAll(ghDir, 0700); err != nil {
		return err
	}
	b, err := yaml.Marshal(ghHosts)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(ghDir, "hosts.yml"), b, 0600); err != nil {
		return err
	}
	os.Setenv("GH_CONFIG_DIR", ghDir)
	teaDir := filepath.Join(dir, "tea")
	if err := os.MkdirAll(teaDir, 0700); err != nil {
		return err
	}
	b, err = yaml.Marshal(map[string]any{"logins": logins, "preferences": map[string]bool{"editor": false}})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(teaDir, "config.yml"), b, 0600); err != nil {
		return err
	}
	configHome := os.Getenv("XDG_CONFIG_HOME")
	if configHome == "" {
		configHome = filepath.Join(home, ".config")
	}
	if err := os.MkdirAll(configHome, 0700); err != nil {
		return err
	}
	link := filepath.Join(configHome, "tea")
	if info, err := os.Lstat(link); err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("tea configuration must be a link to the credential memory volume")
		}
		if err := os.Remove(link); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Symlink(teaDir, link); err != nil {
		return err
	}
	if githubCount > 1 {
		os.Unsetenv("GH_TOKEN")
		os.Unsetenv("GITHUB_TOKEN")
		os.Unsetenv("GH_ENTERPRISE_TOKEN")
		os.Unsetenv("GITHUB_ENTERPRISE_TOKEN")
		os.Unsetenv("GH_HOST")
	}
	if giteaCount > 1 {
		os.Unsetenv("GITEA_TOKEN")
		os.Unsetenv("GITEA_INSTANCE_URL")
	}
	return nil
}
func workspace(ctx context.Context, root, task string) (string, error) {
	os.Setenv("PATH", "/usr/local/go/bin:"+os.Getenv("PATH"))
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0700); err != nil {
		return "", err
	}
	os.Setenv("HOME", home)
	for key, path := range map[string]string{"GOCACHE": ".cache/go-build", "GOMODCACHE": "go/pkg/mod", "GOPATH": "go", "TMPDIR": "tmp", "XDG_CACHE_HOME": ".cache"} {
		if os.Getenv(key) == "" {
			value := filepath.Join(home, path)
			if err := os.MkdirAll(value, 0755); err != nil {
				return "", err
			}
			os.Setenv(key, value)
		}
	}
	if err := prepareCredentials(ctx, home); err != nil {
		return "", err
	}
	name := os.Getenv("AGENT_NAME")
	email := os.Getenv("AGENT_GIT_EMAIL")
	if email == "" {
		email = name + "@agents.invalid"
	}
	if err := command(ctx, home, "git", "config", "--global", "user.name", name); err != nil {
		return "", err
	}
	if err := command(ctx, home, "git", "config", "--global", "user.email", email); err != nil {
		return "", err
	}
	repo := filepath.Join(root, "repo")
	if _, err := os.Stat(filepath.Join(repo, ".git")); os.IsNotExist(err) {
		if repository := os.Getenv("AGENT_REPOSITORY"); repository != "" {
			server := strings.TrimRight(os.Getenv("AGENT_FORGE_URL"), "/")
			if err := command(ctx, root, "git", "clone", "--", server+"/"+repository+".git", repo); err != nil {
				return "", err
			}
		} else {
			if err := os.MkdirAll(repo, 0755); err != nil {
				return "", err
			}
			if err := command(ctx, repo, "git", "init"); err != nil {
				return "", err
			}
		}
	}
	if err := attachRepository(ctx, repo); err != nil {
		return "", err
	}
	branch := "task/" + task
	if err := command(ctx, repo, "git", "rev-parse", "--verify", "refs/heads/"+branch); err == nil {
		if err := command(ctx, repo, "git", "checkout", branch); err != nil {
			return "", err
		}
	} else {
		if err := command(ctx, repo, "git", "checkout", "-b", branch); err != nil {
			return "", err
		}
	}
	return repo, nil
}

// attachRepository gives a workspace created before its Task referenced a
// repository that repository as origin. A workspace without commits starts
// from its default branch; existing local work is left as it is.
func attachRepository(ctx context.Context, repo string) error {
	repository := os.Getenv("AGENT_REPOSITORY")
	if repository == "" {
		return nil
	}
	if command(ctx, repo, "git", "remote", "get-url", "origin") == nil {
		return nil
	}
	server := strings.TrimRight(os.Getenv("AGENT_FORGE_URL"), "/")
	if err := command(ctx, repo, "git", "remote", "add", "origin", server+"/"+repository+".git"); err != nil {
		return err
	}
	if err := command(ctx, repo, "git", "fetch", "origin"); err != nil {
		return err
	}
	if command(ctx, repo, "git", "rev-parse", "--verify", "HEAD") == nil {
		return nil
	}
	if err := command(ctx, repo, "git", "remote", "set-head", "origin", "--auto"); err != nil {
		return err
	}
	return command(ctx, repo, "git", "checkout", "--detach", "origin/HEAD")
}
