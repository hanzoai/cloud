package git

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

// ssh_authorize.go exposes the lightweight Pure-PQ ZAP-native binary authorize
// endpoint (`POST /v1/ssh/authorize`) called by on-demand hanzo-vm
// `ssh-worker` microVMs before dispatching an ephemeral `git-worker` pack op.
//
// Wire codecs match `hanzoai/vm/crates/ssh-worker/src/zap.rs` byte-for-byte
// (zero JSON, zero shell execution, zero in-process SSH `:2222` listener).

func init() {
	spec.Register("/v1/ssh/authorize", http.MethodPost, spec.Binary{}, nil)
	spec.Describe("/v1/ssh/authorize", http.MethodPost,
		"Authorize an isolated ssh-worker Git operation",
		"Internal Pure-PQ ZAP binary authorization endpoint called by on-demand "+
			"hanzo-vm ssh-worker microVMs after verifying a caller's short-lived Hanzo IAM "+
			"SSH user certificate. Validates tenant org membership and repository existence, "+
			"and returns the canonical repo_key, default branch, and immutable S3 pack "+
			"endpoint for ephemeral per-op git-worker dispatch.")
}

// SSHAuthorizeRequest is the binary `0x82` payload sent by `hanzoai/vm`
// `crates/ssh-worker` to `POST /v1/ssh/authorize`:
//
//	[op_code: u8 (1=upload-pack, 2=receive-pack, 4=upload-archive)]
//	[actor_len: u16 LE][actor]
//	[key_id_len: u16 LE][key_id]
//	[org_len: u16 LE][org]
//	[project_len: u16 LE][project]
//	[repo_len: u16 LE][repo]
type SSHAuthorizeRequest struct {
	OpCode  uint8
	Actor   string
	KeyID   string
	Org     string
	Project string
	Repo    string
}

// SSHAuthorizeResponse is the binary `0x83` payload returned to `ssh-worker`:
//
//	[allowed: u8 (0|1)][flags: u8]
//	[repo_key_len: u16 LE][repo_key]
//	[default_branch_len: u16 LE][default_branch]
//	[s3_endpoint_len: u16 LE][s3_endpoint]
//	[refs_blob_len: u32 LE][refs_blob]
//	[pack_manifest_len: u32 LE][pack_manifest]
//	[reason_len: u16 LE][reason]
type SSHAuthorizeResponse struct {
	Allowed       bool
	Flags         uint8
	RepoKey       string
	DefaultBranch string
	S3Endpoint    string
	RefsBlob      []byte
	PackManifest  []byte
	Reason        string
}

// EncodeSSHAuthorizeRequest serializes r matching crates/ssh-worker byte-for-byte.
func EncodeSSHAuthorizeRequest(r SSHAuthorizeRequest) ([]byte, error) {
	if r.OpCode != VMOpUploadPack && r.OpCode != VMOpReceivePack && r.OpCode != VMOpArchive {
		return nil, fmt.Errorf("git ssh authorize: unsupported op_code %d", r.OpCode)
	}
	for _, pair := range []struct {
		name, val string
	}{
		{"actor", r.Actor},
		{"key_id", r.KeyID},
		{"org", r.Org},
		{"project", r.Project},
		{"repo", r.Repo},
	} {
		if len(pair.val) > 0xFFFF {
			return nil, fmt.Errorf("git ssh authorize: %s exceeds u16 length", pair.name)
		}
	}
	out := make([]byte, 0, 1+10+len(r.Actor)+len(r.KeyID)+len(r.Org)+len(r.Project)+len(r.Repo))
	out = append(out, r.OpCode)
	out = appendU16String(out, r.Actor)
	out = appendU16String(out, r.KeyID)
	out = appendU16String(out, r.Org)
	out = appendU16String(out, r.Project)
	out = appendU16String(out, r.Repo)
	return out, nil
}

// DecodeSSHAuthorizeRequest parses the binary request sent by ssh-worker.
func DecodeSSHAuthorizeRequest(raw []byte) (SSHAuthorizeRequest, error) {
	if len(raw) < 1 {
		return SSHAuthorizeRequest{}, errors.New("git ssh authorize: empty request")
	}
	var req SSHAuthorizeRequest
	req.OpCode = raw[0]
	if req.OpCode != VMOpUploadPack && req.OpCode != VMOpReceivePack && req.OpCode != VMOpArchive {
		return SSHAuthorizeRequest{}, fmt.Errorf("git ssh authorize: unsupported op_code %d", req.OpCode)
	}
	pos := 1
	var err error
	if req.Actor, pos, err = readU16String(raw, pos, "actor"); err != nil {
		return SSHAuthorizeRequest{}, err
	}
	if req.KeyID, pos, err = readU16String(raw, pos, "key_id"); err != nil {
		return SSHAuthorizeRequest{}, err
	}
	if req.Org, pos, err = readU16String(raw, pos, "org"); err != nil {
		return SSHAuthorizeRequest{}, err
	}
	if req.Project, pos, err = readU16String(raw, pos, "project"); err != nil {
		return SSHAuthorizeRequest{}, err
	}
	if req.Repo, pos, err = readU16String(raw, pos, "repo"); err != nil {
		return SSHAuthorizeRequest{}, err
	}
	if pos != len(raw) {
		return SSHAuthorizeRequest{}, errors.New("git ssh authorize: trailing bytes in request")
	}
	return req, nil
}

// EncodeSSHAuthorizeResponse serializes r matching crates/ssh-worker byte-for-byte.
func EncodeSSHAuthorizeResponse(r SSHAuthorizeResponse) ([]byte, error) {
	if len(r.RepoKey) > 0xFFFF || len(r.DefaultBranch) > 0xFFFF || len(r.S3Endpoint) > 0xFFFF || len(r.Reason) > 0xFFFF {
		return nil, errors.New("git ssh authorize: response string exceeds u16 length")
	}
	allowed := uint8(0)
	if r.Allowed {
		allowed = 1
	}
	out := make([]byte, 0, 18+len(r.RepoKey)+len(r.DefaultBranch)+len(r.S3Endpoint)+len(r.RefsBlob)+len(r.PackManifest)+len(r.Reason))
	out = append(out, allowed, r.Flags)
	out = appendU16String(out, r.RepoKey)
	out = appendU16String(out, r.DefaultBranch)
	out = appendU16String(out, r.S3Endpoint)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(r.RefsBlob)))
	out = append(out, r.RefsBlob...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(r.PackManifest)))
	out = append(out, r.PackManifest...)
	out = appendU16String(out, r.Reason)
	return out, nil
}

// DecodeSSHAuthorizeResponse parses the binary response returned to ssh-worker.
func DecodeSSHAuthorizeResponse(raw []byte) (SSHAuthorizeResponse, error) {
	if len(raw) < 2 {
		return SSHAuthorizeResponse{}, errors.New("git ssh authorize: truncated response header")
	}
	var res SSHAuthorizeResponse
	res.Allowed = raw[0] == 1
	res.Flags = raw[1]
	pos := 2
	var err error
	if res.RepoKey, pos, err = readU16String(raw, pos, "repo_key"); err != nil {
		return SSHAuthorizeResponse{}, err
	}
	if res.DefaultBranch, pos, err = readU16String(raw, pos, "default_branch"); err != nil {
		return SSHAuthorizeResponse{}, err
	}
	if res.S3Endpoint, pos, err = readU16String(raw, pos, "s3_endpoint"); err != nil {
		return SSHAuthorizeResponse{}, err
	}
	if len(raw)-pos < 4 {
		return SSHAuthorizeResponse{}, errors.New("git ssh authorize: truncated refs_blob_len")
	}
	refsLen := int(binary.LittleEndian.Uint32(raw[pos : pos+4]))
	pos += 4
	if refsLen < 0 || len(raw)-pos < refsLen {
		return SSHAuthorizeResponse{}, errors.New("git ssh authorize: truncated refs_blob")
	}
	if refsLen > 0 {
		res.RefsBlob = append([]byte(nil), raw[pos:pos+refsLen]...)
	}
	pos += refsLen
	if len(raw)-pos < 4 {
		return SSHAuthorizeResponse{}, errors.New("git ssh authorize: truncated pack_manifest_len")
	}
	manLen := int(binary.LittleEndian.Uint32(raw[pos : pos+4]))
	pos += 4
	if manLen < 0 || len(raw)-pos < manLen {
		return SSHAuthorizeResponse{}, errors.New("git ssh authorize: truncated pack_manifest")
	}
	if manLen > 0 {
		res.PackManifest = append([]byte(nil), raw[pos:pos+manLen]...)
	}
	pos += manLen
	if res.Reason, pos, err = readU16String(raw, pos, "reason"); err != nil {
		return SSHAuthorizeResponse{}, err
	}
	if pos != len(raw) {
		return SSHAuthorizeResponse{}, errors.New("git ssh authorize: trailing bytes in response")
	}
	return res, nil
}

func appendU16String(dst []byte, s string) []byte {
	dst = binary.LittleEndian.AppendUint16(dst, uint16(len(s)))
	return append(dst, s...)
}

func writeSSHAuthorizeBinary(c *zip.Ctx, status int, resp SSHAuthorizeResponse) error {
	body, err := EncodeSSHAuthorizeResponse(resp)
	if err != nil {
		return zip.Errorf(http.StatusInternalServerError, "encode authorize response: %v", err)
	}
	c.SetHeader("Content-Type", "application/octet-stream")
	return c.Bytes(status, body)
}

func csvContainsOrg(raw, target string) bool {
	for part := range strings.SplitSeq(raw, ",") {
		if strings.TrimSpace(part) == target {
			return true
		}
	}
	return false
}

// sshAuthorize handles POST /v1/ssh/authorize for on-demand hanzo-vm
// ssh-worker microVMs over Pure-PQ ZAP (:9653).
func sshAuthorize(s *cloud.Service[state], c *zip.Ctx) error {
	req, err := DecodeSSHAuthorizeRequest(c.Body())
	if err != nil {
		return writeSSHAuthorizeBinary(c, http.StatusBadRequest, SSHAuthorizeResponse{
			Allowed: false,
			Reason:  err.Error(),
		})
	}

	req.Actor = strings.TrimSpace(req.Actor)
	req.KeyID = strings.TrimSpace(req.KeyID)
	req.Org = strings.TrimSpace(req.Org)
	req.Project = strings.TrimSpace(req.Project)
	req.Repo = normalizeName(req.Repo)

	if req.Actor == "" || req.KeyID == "" {
		return writeSSHAuthorizeBinary(c, http.StatusForbidden, SSHAuthorizeResponse{
			Allowed: false,
			Reason:  "missing verified actor or certificate key_id",
		})
	}
	if _, err := vmRepoKey(req.Org, req.Project, req.Repo); err != nil {
		return writeSSHAuthorizeBinary(c, http.StatusBadRequest, SSHAuthorizeResponse{
			Allowed: false,
			Reason:  err.Error(),
		})
	}

	// Enforce tenant org & actor boundary fail-closed against the request principal.
	callerOrg, ok := org(c)
	callerUser := strings.TrimSpace(c.User())
	if !ok || callerUser == "" || callerUser != req.Actor {
		return writeSSHAuthorizeBinary(c, http.StatusForbidden, SSHAuthorizeResponse{
			Allowed: false,
			Reason:  "caller principal does not match authorized tenant org",
		})
	}
	targetOrg := strings.ToLower(strings.TrimSpace(req.Org))
	if targetOrg == "" {
		targetOrg = callerOrg
	}
	if certOrgs := strings.TrimSpace(c.Header("X-Git-Orgs")); certOrgs != "" && !csvContainsOrg(certOrgs, targetOrg) {
		return writeSSHAuthorizeBinary(c, http.StatusForbidden, SSHAuthorizeResponse{
			Allowed: false,
			Reason:  "tenant org not listed in IAM SSH certificate claims",
		})
	}

	target, err := resolveRepoTarget(s, c, c.Context(), true, callerOrg, req.Org, req.Project, req.Repo)
	if err != nil {
		status := http.StatusForbidden
		reason := "caller principal does not match authorized tenant org"
		if he, ok := errors.AsType[*zip.HTTPError](err); ok {
			status = he.Status
			switch he.Status {
			case http.StatusNotFound:
				reason = "repository not found"
			case http.StatusInternalServerError:
				status = http.StatusForbidden
				reason = "org store unavailable"
			default:
				if strings.TrimSpace(he.Error()) != "" {
					reason = he.Error()
				}
			}
		}
		return writeSSHAuthorizeBinary(c, status, SSHAuthorizeResponse{
			Allowed: false,
			Reason:  reason,
		})
	}
	repoKey, err := vmRepoKey(target.org, target.project, target.repo)
	if err != nil {
		return writeSSHAuthorizeBinary(c, http.StatusBadRequest, SSHAuthorizeResponse{
			Allowed: false,
			Reason:  err.Error(),
		})
	}

	defBranch := target.row.DefaultBranch
	if defBranch == "" {
		defBranch = defaultBranchName
	}

	return writeSSHAuthorizeBinary(c, http.StatusOK, SSHAuthorizeResponse{
		Allowed:       true,
		RepoKey:       repoKey,
		DefaultBranch: defBranch,
		S3Endpoint:    strings.TrimSpace(env.Or("GIT_WORKER_S3_ENDPOINT", "")),
	})
}
