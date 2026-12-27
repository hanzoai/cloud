package network

import (
	"encoding/hex"
	"errors"
	"strings"
	"unicode"
)

const (
	maxCommunityWorkloadClasses = 32
	maxCommunityWorkloadClass   = 64
)

func normalizeCommunityTeeTier(raw string) (string, error) {
	t := strings.ToLower(strings.TrimSpace(raw))
	switch t {
	case "", "confidential-tee-io", "confidential-cc", "confidential-cpu", "public", "unattested":
		return t, nil
	default:
		return "", errors.New("tee_tier must be one of confidential-tee-io, confidential-cc, confidential-cpu, public, unattested")
	}
}

func normalizeCommunityAttestationRoot(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	hexPart := s
	has0x := strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X")
	if has0x {
		hexPart = s[2:]
	}
	if len(hexPart) != 64 {
		return "", errors.New("composite_attestation_root must be a 32-byte (64-hex) LP-5626 digest")
	}
	if _, err := hex.DecodeString(hexPart); err != nil {
		return "", errors.New("composite_attestation_root must be valid hex")
	}
	return strings.ToLower(s), nil
}

func normalizeCommunityWorkloadClasses(in []string) ([]string, error) {
	if in == nil {
		return nil, nil
	}
	if len(in) > maxCommunityWorkloadClasses {
		return nil, errors.New("too many workload_classes")
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		c := strings.ToLower(strings.TrimSpace(raw))
		if c == "" || len(c) > maxCommunityWorkloadClass || strings.IndexFunc(c, unicode.IsControl) >= 0 {
			return nil, errors.New("workload_classes entries must be 1..64 non-control characters")
		}
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	return out, nil
}
