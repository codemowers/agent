package main

import (
	"context"
	"testing"

	"github.com/codemowers/agent/operator/internal/loop"
)

func TestSmallerModelCompactsWithPreviousDeclaredProvider(t *testing.T) {
	t.Setenv("AGENT_MODEL_PROVIDERS", `[{"name":"local","baseURL":"http://configured-provider"}]`)
	t.Setenv("AGENT_MODEL_PROVIDER_KEY_0", "configured-key")
	for _, size := range []int64{65536, 524288} {
		l := &loop.Loop{Provider: "local", ContextWindow: size, ContextTokens: size * 6 / 10,
			Request: loop.Request{Model: "new", MaxTokens: 16000},
			Session: &loop.Session{Model: &loop.SessionModel{Provider: "local", Name: "previous", Context: 262144}}}
		if err := prepareModelSwitch(context.Background(), l); err != nil {
			t.Fatal(err)
		}
		if size < 262144 {
			if !l.CompactBeforeRun || l.CompactionRequest.Model != "previous" || l.SummaryTokens > int(l.ContextTokens/4) {
				t.Fatalf("smaller model did not prepare bounded summary: %+v", l)
			}
		} else if l.CompactBeforeRun {
			t.Fatal("larger model unnecessarily forced compaction")
		}
	}
}

func TestModelSwitchRejectsUnknownDestinationCapacity(t *testing.T) {
	l := &loop.Loop{Provider: "local", Request: loop.Request{Model: "new"}, Session: &loop.Session{Model: &loop.SessionModel{Provider: "local", Name: "previous"}}}
	if err := prepareModelSwitch(context.Background(), l); err == nil {
		t.Fatal("switched with unknown destination capacity")
	}
}
