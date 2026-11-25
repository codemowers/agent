package loop

import "encoding/json"

// estimateContext carries the last provider token count across turns and adds
// one token per new byte as headroom for tool results and newly queued inputs.
// Without a provider measurement use a conservative byte budget. This estimate
// never raises the hard context window reported by the provider.
func (l *Loop) estimateContext() int64 {
	data, _ := json.Marshal(l.Session.Messages)
	size := int64(len(data))
	if previous := l.Session.Model; previous != nil && previous.MessageBytes > 0 && previous.Tokens > 0 {
		if size >= previous.MessageBytes {
			return previous.Tokens + size - previous.MessageBytes
		}
		return previous.Tokens * size / previous.MessageBytes
	}
	data, _ = json.Marshal(struct {
		System []Block
		Tools  []Tool
	}{l.Request.System, l.Request.Tools})
	return size + int64(len(data))
}
