package loop

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Session appends completed messages before the next model call or tool execution.
// A tool_use without a result after interruption is resolved without rerunning it.
type Session struct {
	Path     string
	Messages []Message
	Seen     map[string]bool
	Model    *SessionModel
	// ThinkingBinding is the block binding every later request of this
	// session sends, recorded once the API refused replayed thinking.
	ThinkingBinding string
	// Truncated counts the torn bytes OpenSession cut after the last full line.
	Truncated int64
}

// SessionModel records request context without storing credentials or server URLs.
// Provider names must be resolved against the current trusted Agent configuration.
type SessionModel struct {
	Provider     string `json:"provider"`
	Name         string `json:"name"`
	Context      int64  `json:"context"`
	Tokens       int64  `json:"tokens"`
	MessageBytes int64  `json:"messageBytes"`
}

func (s *Session) CheckpointModel(model SessionModel) error {
	if s.Path != "" {
		f, err := os.OpenFile(s.Path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
		if err != nil {
			return err
		}
		err = json.NewEncoder(f).Encode(struct {
			Model SessionModel `json:"session_model"`
		}{model})
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	s.Model = &model
	return nil
}

// SetThinkingBinding records the block binding for every later request,
// including those of later turns and after a restart.
func (s *Session) SetThinkingBinding(binding string) error {
	if s.Path != "" {
		f, err := os.OpenFile(s.Path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
		if err != nil {
			return err
		}
		err = json.NewEncoder(f).Encode(struct {
			Binding string `json:"thinking_binding"`
		}{binding})
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	s.ThinkingBinding = binding
	return nil
}

// OpenSession loads the session and cuts a torn final append: bytes after the
// last newline are an interrupted write, never a saved message, so the file is
// truncated to its last full line before more lines are appended.
func OpenSession(path string) (*Session, error) {
	s := &Session{Path: path, Seen: map[string]bool{}}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	reader := bufio.NewReader(f)
	var offset int64
	for {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			if len(line) > 0 {
				if err := f.Truncate(offset); err != nil {
					return nil, fmt.Errorf("truncate torn session line: %w", err)
				}
				if err := f.Sync(); err != nil {
					return nil, err
				}
				s.Truncated = int64(len(line))
			}
			break
		}
		if err != nil {
			return nil, err
		}
		var disk struct {
			Message
			Receipts []string      `json:"receipts,omitempty"`
			Model    *SessionModel `json:"session_model,omitempty"`
			Binding  string        `json:"thinking_binding,omitempty"`
		}
		if err := json.Unmarshal(line, &disk); err != nil {
			return nil, fmt.Errorf("read session at byte %d: %w", offset, err)
		}
		offset += int64(len(line))
		if disk.Model != nil {
			s.Model = disk.Model
			continue
		}
		if disk.Binding != "" {
			s.ThinkingBinding = disk.Binding
			continue
		}
		disk.Message.Receipts = disk.Receipts
		for _, receipt := range disk.Receipts {
			s.Seen[receipt] = true
		}
		s.Messages = append(s.Messages, disk.Message)
	}
	if len(s.Messages) > 0 && s.Messages[len(s.Messages)-1].Role == "assistant" {
		var results []Block
		for _, b := range s.Messages[len(s.Messages)-1].Content {
			if b["type"] == "tool_use" {
				results = append(results, Block{"type": "tool_result", "tool_use_id": b["id"], "is_error": true, "content": "Execution was interrupted. Inspect current state before retrying; the operation may have completed."})
			}
		}
		if len(results) > 0 {
			if err := s.Append(Message{Role: "user", Content: results}); err != nil {
				return nil, err
			}
		}
	}
	return s, nil
}
func (s *Session) Append(m Message) error {
	if s.Path != "" {
		if err := os.MkdirAll(filepath.Dir(s.Path), 0700); err != nil {
			return err
		}
		f, err := os.OpenFile(s.Path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
		if err != nil {
			return err
		}
		err = json.NewEncoder(f).Encode(struct {
			Message
			Receipts []string `json:"receipts,omitempty"`
		}{m, m.Receipts})
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	s.Messages = append(s.Messages, m)
	if s.Seen == nil {
		s.Seen = map[string]bool{}
	}
	for _, receipt := range m.Receipts {
		s.Seen[receipt] = true
	}
	return nil
}
