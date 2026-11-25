package api

import (
	"context"
	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestMessagesModelsUseConfiguredServer(t *testing.T) {
	c := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://model.test/v1/models?limit=100" || r.Header.Get("x-api-key") != "key" {
			t.Error("wrong provider or credentials", r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gemma.gguf"}]}`))}, nil
	})}
	models, err := discoverModels(context.Background(), agentsv1alpha1.ModelProvider{Name: "test", BaseURL: "https://model.test"}, "key", c)
	if err != nil || len(models) != 1 || models[0].Name != "gemma.gguf" {
		t.Fatal(models, err)
	}
}
