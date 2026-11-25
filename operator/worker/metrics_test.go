package main

import (
	"testing"
	"time"

	"github.com/codemowers/agent/operator/internal/loop"
	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestTurnMetricsRetainEffectiveCompactionThreshold(t *testing.T) {
	metrics := turnMetrics(metav1.Now(), loop.Result{ContextLimit: 157286, ModelContext: 262144})
	if metrics.ContextLimit == nil || *metrics.ContextLimit != 157286 || metrics.ModelContext == nil || *metrics.ModelContext != 262144 {
		t.Fatalf("threshold or capacity missing from saved metrics: %+v", metrics)
	}
	unknown := turnMetrics(metav1.Now(), loop.Result{})
	if unknown.ContextLimit != nil || unknown.ModelContext != nil {
		t.Fatal("unknown context metadata presented as a measured value")
	}
}

func TestRequestHistogramsUseCachedContextAndSeparateCompaction(t *testing.T) {
	registry := prometheus.NewRegistry()
	tokens := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_tokens_total", Help: "Test tokens."}, []string{"model", "kind"})
	registry.MustRegister(tokens)
	var events []any
	observe := requestObserver(registry, tokens, func(event any) { events = append(events, event) })
	observe(loop.RequestUsage{Model: "small", Kind: "normal", Success: true, Duration: time.Second, Usage: loop.Usage{Input: 100, CacheRead: 800, CacheWrite: 100, Output: 100}})
	observe(loop.RequestUsage{Model: "large", Kind: "compaction", Success: true, Duration: time.Minute, Usage: loop.Usage{Input: 20000, Output: 2000}})
	observe(loop.RequestUsage{Model: "small", Kind: "normal", Success: false, Usage: loop.Usage{Input: 100, Output: 50}})
	observe(loop.RequestUsage{Model: "small", Kind: "normal", Success: true})
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	seenRatio, seenLatency := 0, uint64(0)
	for _, family := range families {
		for _, metric := range family.Metric {
			if family.GetName() == "agent_worker_output_input_ratio" {
				seenRatio++
				if metric.Histogram.GetSampleCount() != 1 || metric.Histogram.GetSampleSum() != 0.1 {
					t.Fatalf("wrong per-request ratio, cached context or failed requests counted: %s", metric)
				}
			}
			if family.GetName() == "agent_worker_model_request_duration_seconds" {
				seenLatency += metric.Histogram.GetSampleCount()
			}
		}
	}
	if seenRatio != 2 || seenLatency != 4 || len(events) != 4 {
		t.Fatalf("missing metrics: ratio=%d latency=%d events=%d", seenRatio, seenLatency, len(events))
	}
	first := events[0].(map[string]any)
	if first["input_tokens"] != int64(1000) || first["output_input_ratio"] != 0.1 {
		t.Fatal(first)
	}
	if _, exists := events[2].(map[string]any)["output_input_ratio"]; exists {
		t.Fatal("failed request recorded a ratio")
	}
}
