package main

import (
	"strings"
	"testing"
)

func TestRedactCommandMasksCredentials(t *testing.T) {
	got := redactCommand(map[string]any{"command": "GH_TOKEN=ghp_abcdefghijklmnopqrstuvwx git clone https://x:secret@github.com/a/b && curl -H 'Authorization: Bearer abc' ls"}).(map[string]any)["command"]
	want := "GH_TOKEN=[masked] git clone https://[masked]@github.com/a/b && curl -H 'Authorization: Bearer [masked]' ls"
	if got != want {
		t.Fatalf("%q", got)
	}
}

func TestCommandSubstitutionIsNotMaskedAsSecret(t *testing.T) {
	got := redactCommand(map[string]any{"command": `TOKEN=$(curl -s "https://auth.example/token") && API_KEY=abc123 run`}).(map[string]any)["command"]
	if got != `TOKEN=$(curl -s "https://auth.example/token") && API_KEY=[masked] run` {
		t.Fatal(got)
	}
}

func TestToolArgumentsStayStructuredAndBounded(t *testing.T) {
	big := strings.Repeat("x", argBodyBytes+10)
	got := boundedArgs(map[string]any{"path": "a.go", "content": big, "mode": float64(420)}).(map[string]any)
	if got["path"] != "a.go" || got["mode"] != float64(420) || !strings.HasSuffix(got["content"].(string), "… [10 more bytes]") {
		t.Fatalf("%+v", got)
	}
}
