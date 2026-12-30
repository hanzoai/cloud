// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package ai

import (
	"fmt"
	"net/url"
	"os"
	"strings"

	aiupstream "hanzo.ai/ai/upstream"
	"hanzo.ai/cloud/internal/driver/pq"
	"zap-proto.io/go/transport"
)

// pqAIURLEnvs lists internal AI / Engine / Speech backend URLs enforced to use
// Pure Native Binary PQ ZAP (zap+pq://, zap+purepq://, zap+native+pq://,
// zap+pq+zt://, zap+purepq+zt://, zap+native+pq+zt://, or in-process plugin://)
// when HANZO_ZAP_REQUIRE_PQ=true.
var pqAIURLEnvs = []string{
	"ENSO_URL",
	"ZEN_URL",
	"SPEECH_URL",
}

// ValidatePQEndpoints enforces fail-closed Pure-PQ ZAP endpoint schemes for
// ENSO_URL, ZEN_URL, and SPEECH_URL whenever HANZO_ZAP_REQUIRE_PQ=true.
// Plaintext http://, legacy zap-http*://, and ambiguous zap:// URLs are refused.
func ValidatePQEndpoints() error {
	if !pq.RequirePQ() {
		return nil
	}
	for _, key := range pqAIURLEnvs {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			continue
		}
		if err := validatePurePQEndpointURL(key, raw); err != nil {
			return err
		}
	}
	return nil
}

func validatePurePQEndpointURL(envKey, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return fmt.Errorf("%w: %s=%q must be a valid Pure-PQ ZAP URL (e.g. zap+pq://ai-ha.hanzo.svc.cluster.local:4110) when %s=true",
			transport.ErrPurePQRequired, envKey, raw, pq.RequirePQEnv)
	}
	scheme := strings.ToLower(u.Scheme)
	if aiupstream.IsZapHTTPScheme(scheme) {
		return fmt.Errorf("%w: %w: %s=%q refuses legacy scheme %q when %s=true",
			transport.ErrPurePQRequired, aiupstream.ErrZapHTTPForbidden, envKey, u.Redacted(), u.Scheme, pq.RequirePQEnv)
	}
	switch scheme {
	case "zap+pq", "zap+purepq", "zap+native+pq", "zap+pq+zt", "zap+purepq+zt", "zap+native+pq+zt", "plugin":
		if u.Host == "" {
			return fmt.Errorf("%w: %s=%q missing host", transport.ErrPurePQRequired, envKey, u.Redacted())
		}
		return nil
	default:
		return fmt.Errorf("%w: %s=%q refuses scheme %q when %s=true (use zap+pq://, zap+native+pq://, zap+purepq://, zap+pq+zt://, or plugin://)",
			transport.ErrPurePQRequired, envKey, u.Redacted(), u.Scheme, pq.RequirePQEnv)
	}
}
