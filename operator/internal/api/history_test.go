package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
)

func TestHistoryScopesLokiToTaskAndPreservesUsage(t *testing.T) {
	h, task := apiFixture(t)
	loki := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("query")
		for _, scope := range []string{`namespace="team"`, `container="worker"`, agentsv1alpha1.WorkerPodStem(task), `task_uid="task-uid"`} {
			if !strings.Contains(query, scope) {
				t.Errorf("missing history scope %q in %s", scope, query)
			}
		}
		if r.Header.Get("X-Scope-OrgID") != "tenant" || r.URL.Query().Get("limit") != "1000" {
			t.Error("missing tenant or query bound")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"success","data":{"result":[{"values":[["2","{\"type\":\"result\",\"turn\":{\"metrics\":{\"contextTokens\":1234,\"cacheReadTokens\":900}}}"],["1","{\"type\":\"assistant\",\"text\":\"Hello\"}"]]}]}}`)
	}))
	defer loki.Close()
	h.HistoryURL, h.HistoryTenant = loki.URL, "tenant"
	w := perform(h, "GET", "/api/tasks/team/task/history", "", "valid")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"contextTokens":1234`) || !strings.Contains(w.Body.String(), `"cacheReadTokens":900`) {
		t.Fatalf("history: %d %s", w.Code, w.Body.String())
	}
	if strings.Index(w.Body.String(), `"at":"1"`) > strings.Index(w.Body.String(), `"at":"2"`) {
		t.Fatal("history is not chronological")
	}
}

func TestHistoryLokiFailureIsVisibleAndNotEmptyHistory(t *testing.T) {
	h, _ := apiFixture(t)
	loki := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer loki.Close()
	h.HistoryURL = loki.URL
	w := perform(h, "GET", "/api/tasks/team/task/history", "", "valid")
	if w.Code != 502 || !strings.Contains(w.Body.String(), "Loki history returned HTTP 503") {
		t.Fatalf("Loki failure hidden: %d %s", w.Code, w.Body.String())
	}
}
