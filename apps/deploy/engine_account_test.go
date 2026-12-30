package deploy

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"hanzo.ai/cloud/client"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// The engine's calls carry the deploy account; the config they were made from, which the
// rest of the process uses, does not.
func TestEngineActsAsTheDeployAccount(t *testing.T) {
	var users []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		users = append(users, r.Header.Get("Impersonate-User"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"ServiceList","metadata":{},"items":[]}`))
	}))
	defer api.Close()
	own := &rest.Config{Host: api.URL}
	services := schema.GroupVersionResource{Version: "v1", Resource: "services"}
	for _, cfg := range []*rest.Config{asEngineAccount(own), own} {
		c, err := dynamic.NewForConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Resource(services).Namespace("hanzo").List(t.Context(), metav1.ListOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(users) != 2 || users[0] != engineAccount || users[1] != "" {
		t.Fatalf("calls were made as %q, want the deploy account, then this process itself", users)
	}
}

func TestTenantEngineActsAsTenantDeployAccount(t *testing.T) {
	var users []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		users = append(users, r.Header.Get("Impersonate-User"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"ServiceList","metadata":{},"items":[]}`))
	}))
	defer api.Close()
	own := &rest.Config{Host: api.URL}
	services := schema.GroupVersionResource{Version: "v1", Resource: "services"}
	for _, cfg := range []*rest.Config{asTenantEngineAccount(own), asEngineAccount(own), own} {
		c, err := dynamic.NewForConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Resource(services).Namespace("tenant-acme").List(t.Context(), metav1.ListOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(users) != 3 || users[0] != tenantEngineAccount || users[1] != engineAccount || users[2] != "" {
		t.Fatalf("calls were made as %q, want [tenantEngineAccount, engineAccount, self]", users)
	}
}

func TestEngineClusterForIsolatesTenantNamespaces(t *testing.T) {
	var platformCalls, tenantCalls int
	e := &engine{
		cluster:       func() (live, error) { platformCalls++; return nil, nil },
		tenantCluster: func() (live, error) { tenantCalls++; return nil, nil },
	}
	if _, err := e.clusterFor("hanzo"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.clusterFor("tenant-acme"); err != nil {
		t.Fatal(err)
	}
	if platformCalls != 1 || tenantCalls != 1 {
		t.Fatalf("got platformCalls=%d tenantCalls=%d, want 1 and 1", platformCalls, tenantCalls)
	}
}

func TestEngineClusterForFailsClosedWithoutTenantClient(t *testing.T) {
	var platformCalls int
	e := &engine{
		cluster: func() (live, error) { platformCalls++; return nil, nil },
	}
	if _, err := e.clusterFor("tenant-acme"); err == nil {
		t.Fatal("expected error when tenantCluster is nil for tenant-* namespace")
	}
	if platformCalls != 0 {
		t.Fatalf("platform cluster called %d times for tenant-* namespace, want 0", platformCalls)
	}
}

func TestConfineObjectsStampsMicroVMRuntimeClass(t *testing.T) {
	objs, err := CompileRelease(CompileInput{
		CDApp:     "acme-api",
		App:       "api",
		Namespace: "tenant-acme",
		Org:       "acme",
		Project:   "default",
		Kind:      KindImage,
		Image:     &client.DeployImageSpec{Image: "ghcr.io/acme/api:v1", Port: 8080, Replicas: 1},
	})
	if err != nil {
		t.Fatalf("CompileRelease: %v", err)
	}
	var got string
	for _, o := range objs {
		if o.GetKind() == "Deployment" {
			spec, _ := o.Object["spec"].(map[string]any)
			tmpl, _ := spec["template"].(map[string]any)
			ps, _ := tmpl["spec"].(map[string]any)
			got, _ = ps["runtimeClassName"].(string)
		}
	}
	if got != "vm" {
		t.Fatalf("tenant Deployment runtimeClassName = %q, want %q", got, "vm")
	}
}
