package deploy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/client-go/rest"
)

// A start that is refused one kind closes the watches it opened on the others.
func TestFailedStartClosesItsWatches(t *testing.T) {
	opened, closed := make(chan struct{}), make(chan struct{})
	reply := func(w http.ResponseWriter, code int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
	}
	type obj = map[string]any
	verbs := []string{"get", "list", "watch"}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			reply(w, 200, obj{"major": "1", "minor": "35", "gitVersion": "v1.35.3"})
		case "/api":
			reply(w, 200, obj{"kind": "APIVersions", "versions": []string{"v1"}})
		case "/apis":
			reply(w, 200, obj{"kind": "APIGroupList", "apiVersion": "v1", "groups": []any{}})
		case "/api/v1":
			reply(w, 200, obj{"kind": "APIResourceList", "groupVersion": "v1", "resources": []obj{
				{"name": "configmaps", "namespaced": true, "kind": "ConfigMap", "verbs": verbs},
				{"name": "services", "namespaced": true, "kind": "Service", "verbs": verbs},
			}})
		case "/openapi/v2":
			w.Header().Set("Content-Type", "application/octet-stream")
		case "/api/v1/namespaces/hanzo/configmaps", "/api/v1/configmaps":
			if r.URL.Query().Get("watch") == "" {
				reply(w, 200, obj{"kind": "ConfigMapList", "apiVersion": "v1", "metadata": obj{"resourceVersion": "7"}, "items": []any{}})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.(http.Flusher).Flush()
			close(opened)
			<-r.Context().Done()
			close(closed)
		case "/api/v1/namespaces/hanzo/services", "/api/v1/services":
			select {
			case <-opened:
			case <-time.After(10 * time.Second):
				t.Error("no watch was opened on the kind that may be listed")
			}
			reply(w, 403, obj{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "Forbidden", "code": 403, "message": "services is forbidden"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	defer api.CloseClientConnections()

	_, err := newReconciler(&rest.Config{Host: api.URL}, []string{"hanzo"}, "test", logr.Discard()).run()
	if err == nil {
		t.Fatal("the start succeeded although one kind was refused")
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatalf("the watch is still open after the start failed: %v", err)
	}
}
