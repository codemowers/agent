package turnstream

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
)

type Activity struct {
	ID    string `json:"id,omitempty"`
	Type  string `json:"type"`
	Text  string `json:"text,omitempty"`
	Name  string `json:"name,omitempty"`
	Args  string `json:"args,omitempty"`
	State string `json:"state,omitempty"`
}
type Snapshot struct {
	Activity         string `json:"activity"`
	RuntimeStartedAt string `json:"runtimeStartedAt"`
	ContextLimit     int64  `json:"contextLimit,omitempty"`
	ContextRevision  uint64 `json:"contextRevision,omitempty"`
	// ModelContext is the model's maximum context, when the server reports it.
	ModelContext int64                       `json:"modelContext,omitempty"`
	Model        string                      `json:"model,omitempty"`
	Metrics      *agentsv1alpha1.TurnMetrics `json:"metrics,omitempty"`
	Items        []Activity                  `json:"items"`
	Build        []string                    `json:"build,omitempty"`
	BuildState   string                      `json:"buildState,omitempty"`
	Done         bool                        `json:"done,omitempty"`
}
type Stream struct {
	mu          sync.Mutex
	state       Snapshot
	subscribers map[chan struct{}]bool
	Token       string
	textBytes   int
	capped      bool
	buildGen    int
	buildLen    int
}

// maxTextBytes bounds the worker's memory for one turn's live text. Viewers
// receive appended text only, so nothing below it is clipped.
const maxTextBytes = 16 << 20

// maxBuildLines bounds the live build log; the turn history keeps every line.
const maxBuildLines = 5000

func New(token string) *Stream {
	return &Stream{Token: token, state: Snapshot{Activity: "starting_runtime", RuntimeStartedAt: time.Now().UTC().Format(time.RFC3339Nano)}, subscribers: map[chan struct{}]bool{}}
}

func (s *Stream) Update(fn func(*Snapshot)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.state)
	if len(s.state.Build) > maxBuildLines {
		s.state.Build = s.state.Build[len(s.state.Build)-maxBuildLines:]
		s.buildGen++
	} else if len(s.state.Build) < s.buildLen {
		s.buildGen++
	}
	s.buildLen = len(s.state.Build)
	for ch := range s.subscribers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
func (s *Stream) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshot()
}
func (s *Stream) snapshot() Snapshot {
	state := s.state
	state.Items = append([]Activity(nil), state.Items...)
	state.Build = append([]string(nil), state.Build...)
	return state
}

// ItemPatch is a new item, or appended text and changed fields of item I.
type ItemPatch struct {
	I int `json:"i"`
	Activity
	Append string `json:"append,omitempty"`
}

// Patch carries the current scalar fields and what changed since the
// subscriber's previous event.
type Patch struct {
	Snapshot
	Items      []ItemPatch `json:"items"`
	BuildReset bool        `json:"buildReset,omitempty"`
}

// subscriber remembers what one viewer has already received.
type subscriber struct {
	text            []int
	state, args     []string
	buildGen, build int
}

func (s *Stream) patch(sub *subscriber) Patch {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := Patch{Snapshot: s.state, Items: []ItemPatch{}}
	p.Snapshot.Items, p.Snapshot.Build = nil, nil
	for i, item := range s.state.Items {
		if i >= len(sub.text) {
			p.Items = append(p.Items, ItemPatch{I: i, Activity: item})
			sub.text, sub.state, sub.args = append(sub.text, len(item.Text)), append(sub.state, item.State), append(sub.args, item.Args)
			continue
		}
		change := ItemPatch{I: i}
		if len(item.Text) > sub.text[i] {
			change.Append = item.Text[sub.text[i]:]
			sub.text[i] = len(item.Text)
		}
		if item.State != sub.state[i] {
			change.State, sub.state[i] = item.State, item.State
		}
		if item.Args != sub.args[i] {
			change.Args, sub.args[i] = item.Args, item.Args
		}
		if change.Append != "" || change.State != "" || change.Args != "" {
			p.Items = append(p.Items, change)
		}
	}
	if sub.buildGen != s.buildGen {
		sub.buildGen, sub.build, p.BuildReset = s.buildGen, 0, true
	}
	p.Snapshot.Build = append([]string(nil), s.state.Build[sub.build:]...)
	sub.build = len(s.state.Build)
	return p
}

func (s *Stream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.Token != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.Token)) != 1 {
		http.Error(w, "unauthorized", 401)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unavailable", 503)
		return
	}
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	s.subscribers[ch] = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.subscribers, ch); s.mu.Unlock() }()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	// The first event has every item; later events only what changed.
	sub := &subscriber{}
	send := func() bool {
		data, _ := json.Marshal(s.patch(sub))
		_, err := fmt.Fprintf(w, "event: patch\ndata: %s\n\n", data)
		flusher.Flush()
		return err == nil
	}
	if !send() {
		return
	}
	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()
	throttle := time.NewTicker(250 * time.Millisecond)
	defer throttle.Stop()
	dirty := false
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ch:
			dirty = true
		case <-throttle.C:
			if dirty {
				dirty = false
				if !send() {
					return
				}
			}
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Stream) Delta(kind, text string) {
	s.Update(func(state *Snapshot) {
		if s.capped {
			return
		}
		if s.textBytes += len(text); s.textBytes > maxTextBytes {
			s.capped = true
			state.Items = append(state.Items, Activity{Type: "text", Text: "[Live view limit reached; the turn history shows the rest after the turn.]"})
			return
		}
		n := len(state.Items)
		if n == 0 || state.Items[n-1].Type != kind {
			state.Items = append(state.Items, Activity{Type: kind})
		}
		state.Items[len(state.Items)-1].Text += text
	})
}
func (s *Stream) Tool(id, name, args, status string) {
	s.Update(func(state *Snapshot) {
		for i := range state.Items {
			if state.Items[i].Type == "tool" && state.Items[i].ID == id {
				state.Items[i].State = status
				if args != "" {
					added := len(args) - len(state.Items[i].Args)
					if s.textBytes+added <= maxTextBytes {
						s.textBytes += added
						state.Items[i].Args = args
					}
				}
				return
			}
		}
		// Count retained argument bytes, rather than charging repeated status
		// and streaming updates for the same arguments again.
		if s.textBytes+len(args) > maxTextBytes {
			args = ""
		}
		s.textBytes += len(args)
		state.Items = append(state.Items, Activity{ID: id, Type: "tool", Name: name, Args: args, State: status})
	})
}
