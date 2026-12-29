package platform

// cd_client.go — delegates customer PaaS deploys, scaling, ingress updates,
// deletion, and observation onto the ONE canonical SQL-backed /v1/cd release
// engine (apps/deploy) over the ZAP peer plane (client/cd).
//
// Legacy hanzo-operator hanzo.ai/v1 App CR writes are retired: every PaaS deploy
// compiles cleanly into standard Kubernetes workloads inside tenant-<org> via /v1/cd.

import (
	"context"
	"errors"
	"net/http"

	"hanzo.ai/cloud/client"
	cdpeer "hanzo.ai/cloud/client/cd"
	"hanzo.ai/cloud/sdk/plane"
	"zap-proto.io/zip"
)

// cdReleaseClient is the narrow release-engine contract apps/platform calls.
// Production wires peerCDClient (ZAP peer plane to apps/deploy); hermetic unit
// tests wire an in-memory fakeCDClient.
type cdReleaseClient interface {
	Apply(ctx context.Context, org string, in *client.DeployApplyIn) (*client.DeployApplyOut, error)
	Scale(ctx context.Context, org string, in *client.DeployScaleIn) error
	Delete(ctx context.Context, org string, in *client.DeployDeleteIn) error
	Ingress(ctx context.Context, org string, in *client.DeployIngressIn) error
	Observe(ctx context.Context, org string, in *client.DeployObserveIn) (*client.DeployObserveOut, error)
}

type peerCDClient struct{}

func (peerCDClient) Apply(ctx context.Context, org string, in *client.DeployApplyIn) (*client.DeployApplyOut, error) {
	return cdpeer.DeployApply(plane.For(ctx, org), in.PeerRequest())
}

func (peerCDClient) Scale(ctx context.Context, org string, in *client.DeployScaleIn) error {
	_, err := cdpeer.DeployScale(plane.For(ctx, org), in)
	var he *zip.HTTPError
	if errors.As(err, &he) && he.Status == http.StatusNotFound {
		return errNotFound
	}
	return err
}

func (peerCDClient) Delete(ctx context.Context, org string, in *client.DeployDeleteIn) error {
	_, err := cdpeer.DeployDelete(plane.For(ctx, org), in)
	return err
}

func (peerCDClient) Ingress(ctx context.Context, org string, in *client.DeployIngressIn) error {
	_, err := cdpeer.DeployIngress(plane.For(ctx, org), in)
	return err
}

func (peerCDClient) Observe(ctx context.Context, org string, in *client.DeployObserveIn) (*client.DeployObserveOut, error) {
	return cdpeer.DeployObserve(plane.For(ctx, org), in)
}

func (k *k8sClient) releaseEngine() cdReleaseClient {
	if k.cd != nil {
		return k.cd
	}
	return peerCDClient{}
}

// buildDeployApplyIn converts a platform Application into the canonical /v1/cd
// front-door request. Secret environment variables are passed ONLY as KMS-synced
// SecretKeyRef coordinates (never inline Secret objects).
func buildDeployApplyIn(project string, a Application, image, apex string) *client.DeployApplyIn {
	spec := &client.DeployImageSpec{
		Image:            image,
		Port:             portOr(a.Port),
		Replicas:         max1(a.Replicas),
		Env:              buildDeployEnv(managedSecretName(a.Slug), a.EnvJSON),
		ImagePullSecrets: []string{tenantPullSecretName},
		Hosts:            activeHosts(a.DomainsJSON),
		Apex:             apex,
	}
	if a.StorageGB > 0 {
		spec.StoragePVC = volumeName(a.Slug)
		spec.Strategy = "Recreate"
	}
	if a.MaxScale > 0 {
		spec.MinScale = max1(a.MinScale)
		spec.MaxScale = a.MaxScale
	}
	return &client.DeployApplyIn{
		App:     a.Slug,
		Project: project,
		Kind:    "image",
		Image:   spec,
	}
}

func buildDeployEnv(secretName, envJSON string) []client.DeployEnvSpec {
	kvs := parseEnv(envJSON)
	if len(kvs) == 0 {
		return nil
	}
	out := make([]client.DeployEnvSpec, 0, len(kvs))
	for _, kv := range kvs {
		if kv.Secret {
			out = append(out, client.DeployEnvSpec{
				Name:       kv.Key,
				SecretName: secretName,
				SecretKey:  kv.Key,
			})
			continue
		}
		out = append(out, client.DeployEnvSpec{Name: kv.Key, Value: kv.Value})
	}
	return out
}
