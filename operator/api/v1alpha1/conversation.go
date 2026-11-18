package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

const MaxConversationMessages = 64

// AppendMessage keeps Task status small and makes replayed worker results idempotent.
func (s *TaskStatus) AppendMessage(message TaskMessage) bool {
	for i, existing := range s.Conversation {
		if existing.ID == message.ID {
			if existing.Partial {
				s.Conversation[i] = message
				if !message.Partial {
					at := message.CreatedAt
					s.LastMessageAt = &at
				}
				return true
			}
			return false
		}
	}
	if len(message.Content) > 8000 {
		message.Content = message.Content[:8000]
	}
	s.Conversation = append(s.Conversation, message)
	if (message.Role == "user" || message.Role == "external" || message.Role == "agent") &&
		!message.CreatedAt.IsZero() && (s.LastMessageAt == nil || message.CreatedAt.After(s.LastMessageAt.Time)) {
		at := metav1.NewTime(message.CreatedAt.Time)
		s.LastMessageAt = &at
	}
	if len(s.Conversation) > MaxConversationMessages {
		s.Conversation = s.Conversation[len(s.Conversation)-MaxConversationMessages:]
	}
	return true
}

// CheckpointTurn preserves the visible turn before a worker can be stopped.
func (s *TaskStatus) CheckpointTurn(progress *TaskTurnProgress) {
	s.TurnProgress = progress
	if progress.Content == "" {
		return
	}
	at := progress.UpdatedAt
	if s.TurnStartedAt != nil {
		at = *s.TurnStartedAt
	}
	s.AppendMessage(TaskMessage{ID: progress.ID, Role: "agent", Source: "worker", Partial: true,
		Backend: progress.Backend, Model: progress.Model, Content: progress.Content, CreatedAt: at})
}
