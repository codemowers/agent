package loop

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestModelContextUsesLiveSlotThenAdvertisedMetadata(t *testing.T) {
	for _, live := range []bool{true, false} {
		t.Run(fmt.Sprintf("live=%t", live), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer configured-key" {
					t.Error("metadata request lost provider credential")
				}
				switch r.URL.Path {
				case "/model-props/selected.gguf":
					if !live {
						http.Error(w, "backend stopped", http.StatusServiceUnavailable)
						return
					}
					fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":131072},"total_slots":2}`)
				case "/model_group/info":
					if r.URL.Query().Get("model_group") != "selected.gguf" {
						t.Error("metadata not scoped to selected model")
					}
					fmt.Fprint(w, `{"data":[{"model_group":"other","max_input_tokens":999999},{"model_group":"selected.gguf","max_input_tokens":65536}]}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			want := int64(65536)
			if live {
				want = 131072
			}
			if got := ModelContext(context.Background(), server.URL, "selected.gguf", "configured-key"); got != want {
				t.Fatalf("context = %d, want %d", got, want)
			}
		})
	}
}
