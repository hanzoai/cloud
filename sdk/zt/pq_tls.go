// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zt

import (
	"crypto/x509"
	"os"
	"strconv"
	"strings"

	"hanzo.ai/fabric"
	"zap-proto.io/go/transport"
)

const (
	DefaultPQTLSPath       = fabric.DefaultPQTLSPath
	DefaultPQTLSServerName = fabric.DefaultPQTLSServerName

	// RequirePQEnv is the process-wide fail-closed post-quantum enforcement switch.
	RequirePQEnv = "HANZO_ZAP_REQUIRE_PQ"

	envHanzoZAPTLSCert  = "HANZO_ZAP_TLS_CERT"
	envHanzoZAPTLSKey   = "HANZO_ZAP_TLS_KEY"
	envHanzoZAPTLSCA    = "HANZO_ZAP_TLS_CA"
	envZAPTLSServerName = "ZAP_TLS_SERVER_NAME"
	envHanzoPQTLSDir    = "HANZO_PQ_TLS_DIR"
)

// ErrPQRequired is returned fail-closed when post-quantum transport is required
// (HANZO_ZAP_REQUIRE_PQ=true) but a caller attempts a plaintext or classical hop.
var ErrPQRequired = transport.ErrPQRequired

// RequirePQ reports whether HANZO_ZAP_REQUIRE_PQ is enabled.
func RequirePQ() bool {
	v := strings.TrimSpace(os.Getenv(RequirePQEnv))
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	return err == nil && b
}

// PQTLSFiles describes resolved Pure-PQ mTLS 1.3 bundle file paths.
type PQTLSFiles = fabric.PQTLSFiles

// SetDefaultPQTLSPathForTest overrides the canonical default PQ TLS directory
// for the duration of a test and returns a restore function.
func SetDefaultPQTLSPathForTest(dir string) func() {
	return fabric.SetDefaultPQTLSPathForTest(dir)
}

// ResolvePQTLSFiles resolves Pure-PQ mTLS 1.3 bundle paths.
func ResolvePQTLSFiles(opts PQTLSFiles) (PQTLSFiles, error) {
	if strings.TrimSpace(opts.ServerName) == "" {
		opts.ServerName = strings.TrimSpace(os.Getenv(envZAPTLSServerName))
	}
	return fabric.ResolvePQTLSFiles(opts)
}

// SystemCertPool returns the dual-trust (public OS roots + Pure-PQ CA) pool.
func SystemCertPool() (*x509.CertPool, error) {
	return fabric.SystemCertPool()
}
