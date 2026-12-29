package cloud_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk/kit"
	"zap-proto.io/zip"
)

// Use zip.Dial directly: a co-resident plane.Call skips the encoder entirely.
func TestDeployApplyCrossesNativePlane(t *testing.T) {
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	const name = "deploy-wire"
	app := zip.New(zip.Config{AppName: name, ReadBufferSize: 32 << 10})
	app.Post("/deploy/apply", func(ctx context.Context, in *client.DeployApplyPeerIn) (*client.DeployApplyPeerIn, error) {
		if _, err := in.ApplyRequest(); err != nil {
			return nil, zip.ErrBadRequest(err.Error())
		}
		return in, nil
	}, zip.WithOperationID(client.DeployApply))
	addr := zip.SocketPath(name)
	go func() { _ = app.Listen(addr) }()
	t.Cleanup(func() { _ = app.Shutdown() })
	waitFor(t, name)
	conn, err := zip.Dial(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	call := func(in *client.DeployApplyPeerIn) (*client.DeployApplyPeerIn, error) {
		return zip.Call[client.DeployApplyPeerIn, client.DeployApplyPeerIn](ctx, conn, client.DeployApply, in)
	}
	for _, raw := range []string{
		`{"app":"api","namespace":"tenant-test","project":"demo","kind":"chart","chart":{"chart":"web","values":"image: web\n","templates":{"values.yaml":"name: café\n","templates/app.yaml":"{{ .Values.name }}\n","Chart.yaml":"name: web\n"},"archive":"YWJj","releaseName":"sample"},"probe":["https://example.test/ready"],"note":"rollout","commit":"abc123"}`,
		`{"app":"app","kind":"image","image":{"image":"repo:v1","replicas":3,"env":[{"name":"KEY","secretName":"reference","secretKey":"field"}],"args":["one","two"]}}`,
		`{"app":"fn","kind":"fn","fn":{"image":"repo:fn","handler":"main","timeoutSeconds":120}}`,
		`{"app":"compose","kind":"compose","compose":"services: {}\n"}`,
		`{"app":"k8s","kind":"k8s","manifests":"kind: ConfigMap\n"}`,
	} {
		var in client.DeployApplyIn
		if err := json.Unmarshal([]byte(raw), &in); err != nil {
			t.Fatal(err)
		}
		msg := in.PeerRequest()
		if in.Chart != nil {
			files := msg.Chart.Templates
			if len(files) != 3 || files[0].Path != "Chart.yaml" || files[1].Path != "templates/app.yaml" || files[2].Path != "values.yaml" {
				t.Fatal("template order is not canonical")
			}
		}
		echoed, err := call(msg)
		if err != nil {
			t.Fatalf("%s peer: %v", in.Kind, err)
		}
		got, err := echoed.ApplyRequest()
		if err != nil {
			t.Fatal(err)
		}
		before, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		after, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Errorf("%s changed HTTP payload after ZAP round trip: %s != %s", in.Kind, after, before)
		}
	}
	for _, paths := range [][]string{{"a", "a"}, {"b", "a"}} {
		in := &client.DeployApplyPeerIn{App: "api", Kind: "chart", Chart: &client.DeployPeerChart{Templates: []client.DeployTemplate{{Path: paths[0]}, {Path: paths[1]}}}}
		if _, err := call(in); err == nil {
			t.Fatalf("accepted non-canonical paths %v", paths)
		}
	}
}
