package deploy

import "testing"

func TestEngineResourceFilterMatchesLeastPrivilegeRBAC(t *testing.T) {
	f := engineResourceFilter{}

	included := [][2]string{
		{"", "ConfigMap"},
		{"", "Service"},
		{"", "ServiceAccount"},
		{"apps", "Deployment"},
		{"apps", "DaemonSet"},
		{"apps", "StatefulSet"},
		{"apps.hanzo.ai", "Application"},
		{"kms.hanzo.ai", "KMSSecret"},
		{"cert-manager.io", "Certificate"},
		{"networking.k8s.io", "Ingress"},
		{"admissionregistration.k8s.io", "ValidatingAdmissionPolicy"},
	}
	for _, gk := range included {
		if f.IsExcludedResource(gk[0], gk[1], "https://kubernetes.default.svc") {
			t.Errorf("expected %s/%s to be included in informer cache", gk[0], gk[1])
		}
	}

	excluded := [][2]string{
		{"", "Event"},
		{"", "Secret"},
		{"", "Node"},
		{"", "ReplicationController"},
		{"sparkoperator.k8s.io", "SparkApplication"},
		{"sparkoperator.k8s.io", "ScheduledSparkApplication"},
		{"sparkoperator.k8s.io", "SparkConnect"},
		{"bootno.de", "Indexer"},
		{"cert-manager.io", "CertificateRequest"},
		{"admissionregistration.k8s.io", "ValidatingWebhookConfiguration"},
	}
	for _, gk := range excluded {
		if !f.IsExcludedResource(gk[0], gk[1], "https://kubernetes.default.svc") {
			t.Errorf("expected %s/%s to be excluded from informer cache", gk[0], gk[1])
		}
	}
}
