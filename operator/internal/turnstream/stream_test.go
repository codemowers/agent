package turnstream

import (
	"strings"
	"testing"
)

func TestToolStatusUpdatesPreserveTranscriptOrder(t *testing.T) {
	stream := New("token")
	stream.Delta("text", "I will read the file.")
	stream.Tool("read-1", "read_file", "", "queued")
	stream.Delta("thinking", "Compare the result")
	stream.Tool("read-1", "read_file", `{"path":"README.md"}`, "running")
	stream.Tool("read-1", "read_file", "", "done")
	stream.Delta("text", "Here is what I found.")
	state := stream.Snapshot()
	if len(state.Items) != 4 {
		t.Fatal(state.Items)
	}
	want := []string{"text", "tool", "thinking", "text"}
	for i, item := range state.Items {
		if item.Type != want[i] {
			t.Fatalf("item %d: %s, expected %s", i, item.Type, want[i])
		}
	}
	if state.Items[1].State != "done" || state.Items[1].Args == "" {
		t.Fatal(state.Items[1])
	}
}

func TestRepeatedArgumentUpdatesOnlyConsumeRetainedBytes(t *testing.T) {
	stream := New("token")
	args := `{"path":"src/menu.c"}`
	for _, status := range []string{"queued", "queued", "running", "done"} {
		stream.Tool("read", "read_file", args, status)
	}
	if stream.textBytes != len(args) || stream.Snapshot().Items[0].Args != args {
		t.Fatal("repeated argument updates consumed the live budget")
	}
}

func TestPatchesCarryOnlyChangesAndNeverClipText(t *testing.T) {
	stream := New("")
	long := strings.Repeat("thinking ", 20000)
	stream.Delta("thinking", long)
	stream.Tool("t", "bash", `{"command":"ls"}`, "running")
	sub := &subscriber{}
	first := stream.patch(sub)
	if len(first.Items) != 2 || first.Items[0].Text != long {
		t.Fatalf("first patch lost text: %d items, %d bytes", len(first.Items), len(first.Items[0].Text))
	}
	stream.Tool("t", "bash", "", "done")
	stream.Delta("text", "Done.")
	next := stream.patch(sub)
	if len(next.Items) != 2 || next.Items[0].I != 1 || next.Items[0].State != "done" || next.Items[0].Append != "" || next.Items[1].Text != "Done." {
		t.Fatalf("second patch: %+v", next.Items)
	}
	if empty := stream.patch(sub); len(empty.Items) != 0 {
		t.Fatalf("unchanged stream sent %+v", empty.Items)
	}
	stream.Update(func(s *Snapshot) { s.Build = []string{"a", "b"} })
	stream.patch(sub)
	stream.Update(func(s *Snapshot) { s.Build = []string{"c"} })
	if p := stream.patch(sub); !p.BuildReset || len(p.Build) != 1 || p.Build[0] != "c" {
		t.Fatalf("new build did not reset: %+v", p)
	}
}
