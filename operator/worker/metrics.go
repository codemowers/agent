package main

import (
	"github.com/codemowers/agent/operator/internal/loop"
	"github.com/prometheus/client_golang/prometheus"
)

// Fixed ranges keep context labels bounded while making the ratio comparable
// across requests at different stages of a long conversation.
func contextBand(tokens int64) string {
	for _, band := range []struct {
		ceiling int64
		name    string
	}{
		{8192, "0-8k"}, {16384, "8-16k"}, {32768, "16-32k"},
		{65536, "32-64k"}, {131072, "64-128k"}, {262144, "128-256k"},
		{524288, "256-512k"},
	} {
		if tokens <= band.ceiling {
			return band.name
		}
	}
	return "512k+"
}

func requestObserver(registry prometheus.Registerer, tokens *prometheus.CounterVec, logEvent func(any)) func(loop.RequestUsage) {
	labels := []string{"model", "kind", "context_band"}
	ratio := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "agent_worker_output_input_ratio",
		Help:    "Output tokens divided by full input context tokens, including cached input, for successful model requests.",
		Buckets: []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 5},
	}, labels)
	latency := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "agent_worker_model_request_duration_seconds",
		Help:    "Model request duration by model, request kind and input context range.",
		Buckets: []float64{1, 5, 10, 30, 60, 120, 300, 600, 1800},
	}, append(append([]string{}, labels...), "outcome"))
	registry.MustRegister(ratio, latency)
	return func(request loop.RequestUsage) {
		u := request.Usage
		input := u.Input + u.CacheRead + u.CacheWrite
		band, outcome := contextBand(input), "success"
		if !request.Success {
			outcome = "error"
		}
		for kind, count := range map[string]int64{"input": u.Input, "output": u.Output, "cache_read": u.CacheRead, "cache_write": u.CacheWrite} {
			if count > 0 {
				tokens.WithLabelValues(request.Model, kind).Add(float64(count))
			}
		}
		latency.WithLabelValues(request.Model, request.Kind, band, outcome).Observe(request.Duration.Seconds())
		event := map[string]any{"type": "request_usage", "model": request.Model, "kind": request.Kind, "context_band": band, "input_tokens": input, "output_tokens": u.Output, "cache_read_tokens": u.CacheRead, "cache_write_tokens": u.CacheWrite, "duration_ms": request.Duration.Milliseconds(), "outcome": outcome}
		if request.Success && input > 0 && u.Output >= 0 {
			value := float64(u.Output) / float64(input)
			ratio.WithLabelValues(request.Model, request.Kind, band).Observe(value)
			event["output_input_ratio"] = value
		}
		logEvent(event)
	}
}
