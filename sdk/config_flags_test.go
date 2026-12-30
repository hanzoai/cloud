package cloud

import (
	"flag"
	"sync"
	"testing"
)

func TestLoadConfig_DoesNotPanicWhenFlagsPreRegistered(t *testing.T) {
	origCmdLine := flag.CommandLine
	t.Cleanup(func() {
		flag.CommandLine = origCmdLine
		flagsOnce = sync.Once{}
	})

	fs := flag.NewFlagSet("cloud", flag.ContinueOnError)
	fs.String("brand", "", "white-label brand")
	fs.String("domain", "", "primary domain")
	fs.String("iam-issuer", "", "OIDC issuer")
	fs.String("data-dir", "", "data dir")
	fs.String("listen", ":8080", "listen")
	if err := fs.Parse([]string{"-brand=hanzo", "-domain=api-test.hanzo.ai"}); err != nil {
		t.Fatalf("parse pre-registered flags: %v", err)
	}

	flag.CommandLine = fs
	flagsOnce = sync.Once{}

	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_DOMAIN", "api-test.hanzo.ai")
	t.Setenv("CLOUD_DATA_DIR", "/tmp/cloud-flag-test")
	t.Setenv("CLOUD_IAM_ISSUER", "https://iam.example.test")

	cfg := LoadConfig()
	if cfg.Brand != "hanzo" {
		t.Errorf("Brand = %q, want %q", cfg.Brand, "hanzo")
	}
	if cfg.Domain != "api-test.hanzo.ai" {
		t.Errorf("Domain = %q, want %q", cfg.Domain, "api-test.hanzo.ai")
	}
	if cfg.DataDir != "/tmp/cloud-flag-test" {
		t.Errorf("DataDir = %q, want %q", cfg.DataDir, "/tmp/cloud-flag-test")
	}
	if cfg.IAMIssuer != "https://iam.example.test" {
		t.Errorf("IAMIssuer = %q, want %q", cfg.IAMIssuer, "https://iam.example.test")
	}
}
