package platform

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"hanzo.ai/cloud/k8s"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/protobuf"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
)

// Exercise the actual negotiated Kubernetes API, including ListMeta and the
// label selector used for the final startup check. No live cluster required.
func podInventory(t testing.TB, n int) ([]byte, []byte) {
	t.Helper()
	list := &corev1.PodList{
		TypeMeta: metav1.TypeMeta{Kind: "PodList", APIVersion: "v1"},
		ListMeta: metav1.ListMeta{ResourceVersion: "471"},
	}
	for i := 0; i < n; i++ {
		p := capacityPod(t)
		p.Name = fmt.Sprintf("runner-%d", i)
		p.Namespace = "ci"
		p.Spec.NodeName = "evo"
		p.Status.Phase = corev1.PodRunning
		list.Items = append(list.Items, *p)
	}
	var binary bytes.Buffer
	if err := protobuf.NewSerializer(scheme.Scheme, scheme.Scheme).Encode(list, &binary); err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	return binary.Bytes(), wire
}

func TestCapacityPodsNegotiatesProtobuf(t *testing.T) {
	binary, _ := podInventory(t, 2)
	const selector = "batch.kubernetes.io/controller-uid=job-1"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces/ci/pods" || r.URL.Query().Get("labelSelector") != selector {
			t.Errorf("inventory scope changed: %s", r.URL)
		}
		if !strings.HasPrefix(r.Header.Get("Accept"), runtime.ContentTypeProtobuf) {
			t.Errorf("typed client did not prefer protobuf: %s", r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", runtime.ContentTypeProtobuf)
		_, _ = w.Write(binary)
	}))
	defer server.Close()
	k := &k8sClient{clientset: kubernetes.NewForConfigOrDie(&rest.Config{Host: server.URL})}
	list, err := k.capacityPods(t.Context(), "ci", metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		t.Fatal(err)
	}
	if list.ResourceVersion != "471" || len(list.Items) != 2 || list.Items[1].Name != "runner-1" || podShape(&list.Items[1].Spec).lim.mem != 8*gi+384*mi {
		t.Fatal("typed inventory lost pod fields")
	}
}

func BenchmarkFactoryPodInventory(b *testing.B) {
	const count = 128
	binary, text := podInventory(b, count)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Accept"), runtime.ContentTypeProtobuf) {
			w.Header().Set("Content-Type", runtime.ContentTypeProtobuf)
			_, _ = w.Write(binary)
			return
		}
		w.Header().Set("Content-Type", runtime.ContentTypeJSON)
		_, _ = w.Write(text)
	}))
	defer server.Close()
	cfg := &rest.Config{Host: server.URL, QPS: -1}
	k := &k8sClient{clientset: kubernetes.NewForConfigOrDie(cfg), dyn: dynamic.NewForConfigOrDie(cfg)}
	b.Run("DynamicJSON", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(text)))
		for b.Loop() {
			list, err := k.dyn.Resource(k8s.Pods).List(b.Context(), metav1.ListOptions{})
			if err != nil || len(list.Items) != count {
				b.Fatalf("dynamic list failed: %v", err)
			}
		}
	})
	b.Run("TypedProtobuf", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(binary)))
		for b.Loop() {
			list, err := k.capacityPods(b.Context(), "", metav1.ListOptions{})
			if err != nil || len(list.Items) != count {
				b.Fatalf("typed list failed: %v", err)
			}
		}
	})
}
