package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	"github.com/codemowers/agent/operator/internal/loop"
)

// Resolve only a provider still declared by the namespace administrator. Session
// metadata never supplies a URL, credential key, or credential value.
func prepareModelSwitch(ctx context.Context, l *loop.Loop) error {
	previous := l.Session.Model
	if previous == nil || (previous.Provider == l.Provider && previous.Name == l.Request.Model) {
		return nil
	}
	if l.ContextWindow <= 0 {
		return fmt.Errorf("cannot switch models without the destination model's context limit")
	}
	if previous.Context > 0 && previous.Context <= l.ContextWindow {
		return nil
	}
	var providers []agentsv1alpha1.ModelProvider
	if err := json.Unmarshal([]byte(os.Getenv("AGENT_MODEL_PROVIDERS")), &providers); err != nil {
		return fmt.Errorf("read configured model providers: %w", err)
	}
	for i, provider := range providers {
		if provider.Name != previous.Provider {
			continue
		}
		key := os.Getenv(fmt.Sprintf("AGENT_MODEL_PROVIDER_KEY_%d", i))
		if key == "" {
			return fmt.Errorf("previous model provider %s credential unavailable", provider.Name)
		}
		// Refresh the prior model's advertised capacity when it was not recorded.
		capacity := previous.Context
		if capacity <= 0 {
			capacity = loop.ModelContext(ctx, provider.BaseURL, previous.Name, key)
		}
		if capacity > 0 && capacity <= l.ContextWindow {
			return nil
		}
		l.CompactionClient = &loop.MessagesClient{BaseURL: provider.BaseURL, APIKey: key}
		l.CompactionRequest = &loop.Request{Model: previous.Name, MaxTokens: l.Request.MaxTokens}
		l.CompactionHostedAPI = loop.HostedAPI(provider.BaseURL)
		l.CompactBeforeRun = true
		l.SummaryTokens = max(256, min(8192, int(l.ContextTokens/4)))
		return nil
	}
	return fmt.Errorf("cannot compact before switching models: previous provider %q is no longer configured", previous.Provider)
}
