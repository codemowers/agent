package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/codemowers/agent/operator/internal/processes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const toolOutputLimit = 24000

type tailWriter struct {
	mu sync.Mutex
	b  []byte
}

func (t *tailWriter) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	t.b = append(t.b, p...)
	if len(t.b) > toolOutputLimit {
		t.b = t.b[len(t.b)-toolOutputLimit:]
	}
	return n, nil
}
func (t *tailWriter) String() string { t.mu.Lock(); defer t.mu.Unlock(); return string(t.b) }

func LocalTools(root string) ([]Tool, map[string]Executor) {
	stringProp := map[string]any{"type": "string"}
	schema := func(props map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	tools := []Tool{
		{Name: "bash", Description: "Run a shell command in the workspace. Builds and deploys use builder__skaffold_run.", InputSchema: schema(map[string]any{"command": stringProp}, "command")},
		{Name: "read_file", Description: "Read a UTF-8 file in the workspace.", InputSchema: schema(map[string]any{"path": stringProp}, "path")},
		{Name: "write_file", Description: "Write a UTF-8 file, creating its parent directories.", InputSchema: schema(map[string]any{"path": stringProp, "content": stringProp}, "path", "content")},
		{Name: "edit_file", Description: "Replace exactly one occurrence of old_text in a UTF-8 file.", InputSchema: schema(map[string]any{"path": stringProp, "old_text": stringProp, "new_text": stringProp}, "path", "old_text", "new_text")},
	}
	execs := map[string]Executor{}
	for _, t := range tools {
		name := t.Name
		execs[name] = func(ctx context.Context, raw json.RawMessage) ToolResult {
			var args struct {
				Path, Content, Command string
				OldText                string `json:"old_text"`
				NewText                string `json:"new_text"`
			}
			if err := json.Unmarshal(raw, &args); err != nil {
				return ToolResult{Content: err.Error(), Failed: true}
			}
			fail := func(err error) ToolResult { return ToolResult{Content: err.Error(), Failed: true} }
			path := args.Path
			if !filepath.IsAbs(path) {
				path = filepath.Join(root, path)
			}
			switch name {
			case "bash":
				ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
				defer cancel()
				// A deleted checkout would otherwise fail every later command
				// with a misleading "fork/exec bash: no such file" error.
				note := ""
				if _, err := os.Stat(root); os.IsNotExist(err) {
					if err := os.MkdirAll(root, 0755); err != nil {
						return fail(err)
					}
					note = "[working directory " + root + " was missing and has been recreated empty]\n"
				}
				cmd := exec.CommandContext(ctx, "bash", "-lc", args.Command)
				cmd.Dir = root
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				cmd.Cancel = func() error {
					if cmd.Process == nil {
						return nil
					}
					return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				}
				cmd.WaitDelay = 2 * time.Second
				out := &tailWriter{}
				cmd.Stdout = out
				cmd.Stderr = out
				err := processes.Run(cmd)
				text := note + out.String()
				if err != nil {
					text += "\n" + err.Error()
				}
				return ToolResult{Content: text, Failed: err != nil}
			case "read_file":
				f, err := os.Open(path)
				if err != nil {
					return fail(err)
				}
				defer f.Close()
				b, err := io.ReadAll(io.LimitReader(f, toolOutputLimit+1))
				if err != nil {
					return fail(err)
				}
				s := string(b)
				if len(b) > toolOutputLimit {
					s = s[:toolOutputLimit] + "\n[truncated]"
				}
				return ToolResult{Content: s}
			case "write_file":
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					return fail(err)
				}
				if err := os.WriteFile(path, []byte(args.Content), 0644); err != nil {
					return fail(err)
				}
			case "edit_file":
				b, err := os.ReadFile(path)
				if err != nil {
					return fail(err)
				}
				if args.OldText == "" || strings.Count(string(b), args.OldText) != 1 {
					return fail(fmt.Errorf("old_text must match exactly once"))
				}
				if err := os.WriteFile(path, []byte(strings.Replace(string(b), args.OldText, args.NewText, 1)), 0644); err != nil {
					return fail(err)
				}
			}
			return ToolResult{Content: "Saved " + args.Path}
		}
	}
	return tools, execs
}
