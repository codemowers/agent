package loop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBashRecreatesDeletedCheckout(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	_, execs := LocalTools(root)
	run := func(cmd string) ToolResult {
		raw, _ := json.Marshal(map[string]string{"command": cmd})
		return execs["bash"](context.Background(), raw)
	}
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	run("rm -rf " + root)
	res := run("pwd")
	if res.Failed || !strings.Contains(res.Content, "recreated empty") || !strings.Contains(res.Content, root) {
		t.Fatal(res)
	}
}
