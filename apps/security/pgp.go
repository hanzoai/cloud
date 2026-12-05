package security

import (
	"bytes"
	"context"
	"crypto"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/geo"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/secret"
	"zap-proto.io/zip"
)

// maxPGPBytes bounds every PGP input/output body (2 MiB — ample for security
// reports, advisories, and email bodies without letting a caller OOM the process).
const maxPGPBytes = 2 << 20

// KMS secret names under orgs/<org>/security/*@prod. The revocation certificate
// is intentionally never read by this service.
const (
	pgpPrivateKeySecret = "SECURITY_PGP_PRIVATE_KEY"
	pgpPassphraseSecret = "SECURITY_PGP_PASSPHRASE"
	pgpSecretEnv        = "prod"
)

// ---- request/response shapes ----

// pgpPublicKeyView is the organization's public OpenPGP identity derived from
// its KMS-custodied key. It never carries private key material.
type pgpPublicKeyView struct {
	// PublicKey is the ASCII-armored OpenPGP public key block.
	PublicKey string `json:"publicKey"`
	// KeyID is the 16-character uppercase hex primary key ID.
	KeyID string `json:"keyId"`
	// Fingerprint is the 40-character uppercase hex primary key fingerprint.
	Fingerprint string `json:"fingerprint"`
	// UIDs lists the user IDs bound to the primary key.
	UIDs []string `json:"uids"`
}

// pgpDecryptReq is an ASCII-armored OpenPGP message to decrypt with the
// organization's KMS-sealed key.
type pgpDecryptReq struct {
	// Ciphertext is the ASCII-armored OpenPGP message block (at most 2 MiB).
	Ciphertext string `json:"ciphertext" validate:"required"`
	// SignerPublicKey is an optional ASCII-armored public key used to verify an
	// embedded signature on the decrypted message.
	SignerPublicKey string `json:"signerPublicKey,omitempty"`
}

// pgpDecryptView is the decrypted message together with signature verification
// metadata. The private key and passphrase never leave the server.
type pgpDecryptView struct {
	// Plaintext is the decrypted UTF-8 message body.
	Plaintext string `json:"plaintext"`
	// KeyID is the 16-character hex ID of the organization key that decrypted it.
	KeyID string `json:"keyId"`
	// Fingerprint is the 40-character hex fingerprint of the organization key.
	Fingerprint string `json:"fingerprint"`
	// Signed reports whether the decrypted message carried an embedded signature.
	Signed bool `json:"signed"`
	// Verified reports whether the embedded signature verified against a known
	// public key (the supplied SignerPublicKey or the org's own public key).
	Verified bool `json:"verified"`
	// SignerFingerprint is the uppercase hex fingerprint of the verified signer,
	// omitted when the message was unsigned or unverified.
	SignerFingerprint string `json:"signerFingerprint,omitempty"`
}

// pgpSignReq is a message to sign with the organization's KMS-sealed key.
type pgpSignReq struct {
	// Message is the plaintext content to sign (at most 2 MiB).
	Message string `json:"message" validate:"required"`
	// Detached produces an ASCII-armored detached signature when true, or a
	// clearsigned message block when false (default).
	Detached bool `json:"detached,omitempty"`
}

// pgpSignView is the signed output produced by the organization's KMS key.
type pgpSignView struct {
	// SignedMessage is the ASCII-armored clearsigned message or detached signature.
	SignedMessage string `json:"signedMessage"`
	// Detached mirrors whether SignedMessage is a detached signature block.
	Detached bool `json:"detached"`
	// KeyID is the 16-character hex ID of the signing key.
	KeyID string `json:"keyId"`
	// Fingerprint is the 40-character hex fingerprint of the signing key.
	Fingerprint string `json:"fingerprint"`
}

// pgpEncryptReq is plaintext to encrypt to a recipient's OpenPGP public key.
type pgpEncryptReq struct {
	// Plaintext is the message body to encrypt (at most 2 MiB).
	Plaintext string `json:"plaintext" validate:"required"`
	// RecipientPublicKey is the recipient's ASCII-armored OpenPGP public key.
	// Omit it to encrypt to the caller organization's own security key.
	RecipientPublicKey string `json:"recipientPublicKey,omitempty"`
	// Sign embeds a signature from the caller organization's KMS key when true
	// (requires org admin, SuperAdmin, or org machine-client authority).
	Sign bool `json:"sign,omitempty"`
}

// pgpEncryptView is the ASCII-armored encrypted OpenPGP message.
type pgpEncryptView struct {
	// Ciphertext is the ASCII-armored encrypted OpenPGP message block.
	Ciphertext string `json:"ciphertext"`
	// RecipientKeyIDs lists the 16-character hex key IDs the message was encrypted to.
	RecipientKeyIDs []string `json:"recipientKeyIds"`
	// Signed reports whether the encrypted payload carries an org signature.
	Signed bool `json:"signed"`
}

// pgpVerifyReq is a clearsigned message or detached signature to verify.
type pgpVerifyReq struct {
	// Message is either a full ASCII-armored clearsigned block (when Signature is
	// empty) or the original plaintext body (when Signature is provided).
	Message string `json:"message" validate:"required"`
	// Signature is an optional ASCII-armored detached signature block.
	Signature string `json:"signature,omitempty"`
	// PublicKey is an optional ASCII-armored public key to verify against. Omit
	// it to verify against the caller organization's own security key.
	PublicKey string `json:"publicKey,omitempty"`
}

// pgpVerifyView is the signature verification outcome.
type pgpVerifyView struct {
	// Valid is true only when the cryptographic signature verified against the
	// trusted public key.
	Valid bool `json:"valid"`
	// SignerKeyID is the 16-character hex key ID of the verified signer.
	SignerKeyID string `json:"signerKeyId,omitempty"`
	// SignerFingerprint is the 40-character hex fingerprint of the verified signer.
	SignerFingerprint string `json:"signerFingerprint,omitempty"`
	// Plaintext is the canonical signed text extracted from a clearsigned block.
	Plaintext string `json:"plaintext,omitempty"`
	// Reason describes why verification failed when Valid is false.
	Reason string `json:"reason,omitempty"`
}

// ---- KMS + authority helpers ----

func pgpSecretRef(org, name string) string {
	return "orgs/" + org + "/security/" + name + "@" + pgpSecretEnv
}

// admitPGPOperator requires a validated org principal that is either a platform
// SuperAdmin, an admin of that org, or an IAM machine client owned by that org
// (e.g. hanzo-grok-bot, hanzo-cyber-security). Ordinary org members are refused
// so private vulnerability reports cannot be opened by unprivileged accounts.
func admitPGPOperator(ctx context.Context) (org, actor string, err error) {
	org, ok := principal.OrgFrom(ctx)
	if !ok {
		return "", "", zip.ErrUnauthorized("authenticated org principal required")
	}
	c, ok := cloud.Request(ctx)
	if !ok {
		return "", "", zip.ErrForbidden("PGP private key operations require an authenticated request")
	}
	if !(principal.Super(c) || principal.IsOrgAdmin(c) || principal.IsApp(c)) {
		return "", "", zip.ErrForbidden("org admin, SuperAdmin, or org machine client required for PGP private key operations")
	}
	return org, c.User(), nil
}

func (o ops) getSecret(ctx context.Context, org, name string) ([]byte, error) {
	ref := pgpSecretRef(org, name)
	if o.s.State.kms != nil {
		kctx := cloud.For(ctx, org)
		return o.s.State.kms.GetSecret(kctx, ref)
	}
	return cloud.KMSPeer{}.GetSecret(ctx, ref)
}

// loadOrgPGPEntity opens the org's private OpenPGP entity from KMS in memory.
// If unlock is true, decrypts the primary private key and all private subkeys
// using SECURITY_PGP_PASSPHRASE (when present). Raw key and passphrase buffers
// are zeroed before returning.
func (o ops) loadOrgPGPEntity(ctx context.Context, org string, unlock bool) (*openpgp.Entity, error) {
	rawKey, err := o.getSecret(ctx, org, pgpPrivateKeySecret)
	if err != nil {
		if errors.Is(err, secret.ErrNone) || errors.Is(err, cloud.ErrNoPeer) {
			return nil, zip.Errorf(http.StatusServiceUnavailable, "organization security PGP key is not configured in KMS")
		}
		return nil, zip.Errorf(http.StatusServiceUnavailable, "unable to load organization security PGP key from KMS")
	}
	defer clear(rawKey)

	el, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(rawKey))
	if err != nil || len(el) == 0 {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "organization security PGP key in KMS is malformed")
	}
	ent := el[0]

	if !unlock {
		return ent, nil
	}

	var pass []byte
	p, perr := o.getSecret(ctx, org, pgpPassphraseSecret)
	if perr == nil {
		pass = bytes.TrimRight(p, "\r\n")
		defer clear(p)
		defer clear(pass)
	} else if !errors.Is(perr, secret.ErrNone) {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "unable to load organization security PGP passphrase from KMS")
	}

	if ent.PrivateKey != nil && ent.PrivateKey.Encrypted {
		if len(pass) == 0 {
			return nil, zip.Errorf(http.StatusServiceUnavailable, "organization security PGP key requires a passphrase in KMS")
		}
		if err := ent.PrivateKey.Decrypt(pass); err != nil {
			return nil, zip.Errorf(http.StatusServiceUnavailable, "unable to unlock organization security PGP private key")
		}
	}
	for i := range ent.Subkeys {
		sk := ent.Subkeys[i].PrivateKey
		if sk != nil && sk.Encrypted {
			if len(pass) == 0 {
				return nil, zip.Errorf(http.StatusServiceUnavailable, "organization security PGP subkey requires a passphrase in KMS")
			}
			if err := sk.Decrypt(pass); err != nil {
				return nil, zip.Errorf(http.StatusServiceUnavailable, "unable to unlock organization security PGP subkey")
			}
		}
	}
	return ent, nil
}

func entityFingerprint(ent *openpgp.Entity) string {
	return strings.ToUpper(hex.EncodeToString(ent.PrimaryKey.Fingerprint))
}

func entityKeyID(ent *openpgp.Entity) string {
	return ent.PrimaryKey.KeyIdString()
}

func armorPublicKey(ent *openpgp.Entity) (string, error) {
	var buf bytes.Buffer
	w, err := armor.Encode(&buf, openpgp.PublicKeyType, nil)
	if err != nil {
		return "", err
	}
	if err := ent.Serialize(w); err != nil {
		_ = w.Close()
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func (o ops) recordPGPAudit(ctx context.Context, org, actor, action, fp string) {
	if o.s.State.audit == nil {
		return
	}
	rec := audit.Record{
		Actor:    audit.Actor{Org: org, Sub: actor},
		Action:   action,
		Resource: audit.Resource{Type: "security.pgp", ID: fp},
		Outcome:  audit.Outcome{Result: "ok", Status: http.StatusOK},
	}
	if c, ok := cloud.Request(ctx); ok {
		rec.Actor.Email = c.UserEmail()
		rec.Auth = audit.AuthContext{Method: "gateway", IsAdmin: principal.Super(c)}
		rec.Method = c.Method()
		rec.Path = c.Path()
		rec.SourceIP = geo.IP(c)
		rec.RequestID = c.RequestID()
	}
	if _, err := o.s.State.audit.Append(ctx, rec); err != nil {
		o.s.Log.Warn("pgp audit append failed", "err", err, "action", action, "fingerprint", fp)
	}
}

// ---- handlers ----

// pgpPublicKey returns the caller organization's ASCII-armored OpenPGP public
// key, key ID, fingerprint, and user IDs derived from its KMS-custodied key.
// Private key material is never unlocked or returned.
func (o ops) pgpPublicKey(ctx context.Context, _ *noIn) (*pgpPublicKeyView, error) {
	org, ok := principal.OrgFrom(ctx)
	if !ok {
		return nil, zip.ErrUnauthorized("authenticated org principal required")
	}
	ent, err := o.loadOrgPGPEntity(ctx, org, false)
	if err != nil {
		return nil, err
	}
	armored, err := armorPublicKey(ent)
	if err != nil {
		return nil, zip.ErrInternal("serialize public key")
	}
	uids := make([]string, 0, len(ent.Identities))
	for name := range ent.Identities {
		uids = append(uids, name)
	}
	return &pgpPublicKeyView{
		PublicKey:   armored,
		KeyID:       entityKeyID(ent),
		Fingerprint: entityFingerprint(ent),
		UIDs:        uids,
	}, nil
}

// pgpDecrypt decrypts an ASCII-armored OpenPGP message using the organization's
// KMS-sealed security key inside the server process, so private key material
// never leaves KMS/cloud or enters an agent prompt.
//
// Requires org admin, SuperAdmin, or org machine-client authority (such as
// hanzo-grok-bot or hanzo-cyber-security). Every call is recorded in the
// organization's audit trail without storing plaintext or ciphertext.
func (o ops) pgpDecrypt(ctx context.Context, in *pgpDecryptReq) (*pgpDecryptView, error) {
	org, actor, err := admitPGPOperator(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Ciphertext) == "" {
		return nil, zip.ErrBadRequest("ciphertext is required")
	}
	if len(in.Ciphertext) > maxPGPBytes {
		return nil, zip.ErrBadRequest("ciphertext exceeds 2 MiB limit")
	}

	ent, err := o.loadOrgPGPEntity(ctx, org, true)
	if err != nil {
		return nil, err
	}

	keyring := openpgp.EntityList{ent}
	if s := strings.TrimSpace(in.SignerPublicKey); s != "" {
		if len(s) > maxPGPBytes {
			return nil, zip.ErrBadRequest("signerPublicKey exceeds 2 MiB limit")
		}
		extra, err := openpgp.ReadArmoredKeyRing(strings.NewReader(s))
		if err != nil || len(extra) == 0 {
			return nil, zip.ErrBadRequest("signerPublicKey is not a valid ASCII-armored OpenPGP key")
		}
		keyring = append(keyring, extra...)
	}

	block, err := armor.Decode(strings.NewReader(in.Ciphertext))
	if err != nil {
		return nil, zip.ErrBadRequest("ciphertext is not a valid ASCII-armored OpenPGP message")
	}
	md, err := openpgp.ReadMessage(block.Body, keyring, nil, nil)
	if err != nil {
		return nil, zip.ErrBadRequest("unable to decrypt OpenPGP message with organization key")
	}
	plain, err := io.ReadAll(io.LimitReader(md.UnverifiedBody, maxPGPBytes+1))
	if err != nil {
		return nil, zip.ErrBadRequest("failed reading decrypted OpenPGP payload")
	}
	if len(plain) > maxPGPBytes {
		return nil, zip.ErrBadRequest("decrypted plaintext exceeds 2 MiB limit")
	}

	fp := entityFingerprint(ent)
	o.recordPGPAudit(ctx, org, actor, "security.pgp.decrypt", fp)

	out := &pgpDecryptView{
		Plaintext:   string(plain),
		KeyID:       entityKeyID(ent),
		Fingerprint: fp,
		Signed:      md.IsSigned,
	}
	if md.IsSigned && md.SignatureError == nil && md.SignedBy != nil && md.SignedBy.Entity != nil {
		out.Verified = true
		out.SignerFingerprint = entityFingerprint(md.SignedBy.Entity)
	}
	return out, nil
}

// pgpSign signs a message with the organization's KMS-sealed security key
// inside the server process, returning either a clearsigned block (default) or an
// ASCII-armored detached signature.
//
// Requires org admin, SuperAdmin, or org machine-client authority. Every
// signature is recorded in the audit trail.
func (o ops) pgpSign(ctx context.Context, in *pgpSignReq) (*pgpSignView, error) {
	org, actor, err := admitPGPOperator(ctx)
	if err != nil {
		return nil, err
	}
	if in.Message == "" {
		return nil, zip.ErrBadRequest("message is required")
	}
	if len(in.Message) > maxPGPBytes {
		return nil, zip.ErrBadRequest("message exceeds 2 MiB limit")
	}

	ent, err := o.loadOrgPGPEntity(ctx, org, true)
	if err != nil {
		return nil, err
	}

	cfg := &packet.Config{DefaultHash: crypto.SHA256}
	var out bytes.Buffer
	if in.Detached {
		if err := openpgp.ArmoredDetachSign(&out, ent, strings.NewReader(in.Message), cfg); err != nil {
			return nil, zip.ErrInternal("create detached OpenPGP signature")
		}
	} else {
		w, err := clearsign.Encode(&out, ent.PrivateKey, cfg)
		if err != nil {
			return nil, zip.ErrInternal("initialize OpenPGP clearsign")
		}
		if _, err := io.WriteString(w, in.Message); err != nil {
			_ = w.Close()
			return nil, zip.ErrInternal("write OpenPGP clearsign payload")
		}
		if err := w.Close(); err != nil {
			return nil, zip.ErrInternal("finalize OpenPGP clearsign")
		}
	}

	fp := entityFingerprint(ent)
	o.recordPGPAudit(ctx, org, actor, "security.pgp.sign", fp)

	return &pgpSignView{
		SignedMessage: out.String(),
		Detached:      in.Detached,
		KeyID:         entityKeyID(ent),
		Fingerprint:   fp,
	}, nil
}

// pgpEncrypt encrypts plaintext to a recipient's ASCII-armored OpenPGP public
// key (or the caller organization's own public key when RecipientPublicKey is
// omitted), optionally embedding a signature from the organization's KMS key.
func (o ops) pgpEncrypt(ctx context.Context, in *pgpEncryptReq) (*pgpEncryptView, error) {
	org, ok := principal.OrgFrom(ctx)
	if !ok {
		return nil, zip.ErrUnauthorized("authenticated org principal required")
	}
	if in.Plaintext == "" {
		return nil, zip.ErrBadRequest("plaintext is required")
	}
	if len(in.Plaintext) > maxPGPBytes {
		return nil, zip.ErrBadRequest("plaintext exceeds 2 MiB limit")
	}

	var signer *openpgp.Entity
	var actor string
	if in.Sign {
		var err error
		org, actor, err = admitPGPOperator(ctx)
		if err != nil {
			return nil, err
		}
		signer, err = o.loadOrgPGPEntity(ctx, org, true)
		if err != nil {
			return nil, err
		}
	}

	var recipients []*openpgp.Entity
	if raw := strings.TrimSpace(in.RecipientPublicKey); raw != "" {
		if len(raw) > maxPGPBytes {
			return nil, zip.ErrBadRequest("recipientPublicKey exceeds 2 MiB limit")
		}
		el, err := openpgp.ReadArmoredKeyRing(strings.NewReader(raw))
		if err != nil || len(el) == 0 {
			return nil, zip.ErrBadRequest("recipientPublicKey is not a valid ASCII-armored OpenPGP key")
		}
		recipients = el
	} else {
		ent := signer
		if ent == nil {
			var err error
			ent, err = o.loadOrgPGPEntity(ctx, org, false)
			if err != nil {
				return nil, err
			}
		}
		recipients = []*openpgp.Entity{ent}
	}

	var armoredBuf bytes.Buffer
	aw, err := armor.Encode(&armoredBuf, "PGP MESSAGE", nil)
	if err != nil {
		return nil, zip.ErrInternal("initialize OpenPGP armor")
	}
	cfg := &packet.Config{DefaultHash: crypto.SHA256}
	pw, err := openpgp.Encrypt(aw, recipients, signer, &openpgp.FileHints{IsBinary: false}, cfg)
	if err != nil {
		_ = aw.Close()
		return nil, zip.ErrBadRequest("recipient public key cannot be used for OpenPGP encryption")
	}
	if _, err := io.WriteString(pw, in.Plaintext); err != nil {
		_ = pw.Close()
		_ = aw.Close()
		return nil, zip.ErrInternal("write OpenPGP encrypted payload")
	}
	if err := pw.Close(); err != nil {
		_ = aw.Close()
		return nil, zip.ErrInternal("finalize OpenPGP encryption")
	}
	if err := aw.Close(); err != nil {
		return nil, zip.ErrInternal("finalize OpenPGP armor")
	}

	ids := make([]string, 0, len(recipients))
	for _, r := range recipients {
		ids = append(ids, entityKeyID(r))
	}
	if signer != nil {
		o.recordPGPAudit(ctx, org, actor, "security.pgp.encrypt_signed", entityFingerprint(signer))
	}

	return &pgpEncryptView{
		Ciphertext:      armoredBuf.String(),
		RecipientKeyIDs: ids,
		Signed:          signer != nil,
	}, nil
}

// pgpVerify verifies either an ASCII-armored clearsigned message or a plaintext
// message paired with a detached ASCII-armored signature against a supplied
// public key or the caller organization's own KMS key.
func (o ops) pgpVerify(ctx context.Context, in *pgpVerifyReq) (*pgpVerifyView, error) {
	org, ok := principal.OrgFrom(ctx)
	if !ok {
		return nil, zip.ErrUnauthorized("authenticated org principal required")
	}
	if in.Message == "" {
		return nil, zip.ErrBadRequest("message is required")
	}
	if len(in.Message) > maxPGPBytes || len(in.Signature) > maxPGPBytes {
		return nil, zip.ErrBadRequest("input exceeds 2 MiB limit")
	}

	var keyring openpgp.EntityList
	if raw := strings.TrimSpace(in.PublicKey); raw != "" {
		if len(raw) > maxPGPBytes {
			return nil, zip.ErrBadRequest("publicKey exceeds 2 MiB limit")
		}
		el, err := openpgp.ReadArmoredKeyRing(strings.NewReader(raw))
		if err != nil || len(el) == 0 {
			return nil, zip.ErrBadRequest("publicKey is not a valid ASCII-armored OpenPGP key")
		}
		keyring = el
	} else {
		ent, err := o.loadOrgPGPEntity(ctx, org, false)
		if err != nil {
			return nil, err
		}
		keyring = openpgp.EntityList{ent}
	}

	if sig := strings.TrimSpace(in.Signature); sig != "" {
		signer, err := openpgp.CheckArmoredDetachedSignature(keyring, strings.NewReader(in.Message), strings.NewReader(sig), nil)
		if err != nil || signer == nil {
			return &pgpVerifyView{Valid: false, Reason: fmt.Sprintf("signature verification failed: %v", err)}, nil
		}
		return &pgpVerifyView{
			Valid:             true,
			SignerKeyID:       entityKeyID(signer),
			SignerFingerprint: entityFingerprint(signer),
		}, nil
	}

	block, _ := clearsign.Decode([]byte(in.Message))
	if block == nil {
		return &pgpVerifyView{Valid: false, Reason: "message is not a valid OpenPGP clearsigned block"}, nil
	}
	signer, err := openpgp.CheckDetachedSignature(keyring, bytes.NewReader(block.Bytes), block.ArmoredSignature.Body, nil)
	if err != nil || signer == nil {
		return &pgpVerifyView{Valid: false, Reason: fmt.Sprintf("signature verification failed: %v", err)}, nil
	}
	return &pgpVerifyView{
		Valid:             true,
		SignerKeyID:       entityKeyID(signer),
		SignerFingerprint: entityFingerprint(signer),
		Plaintext:         string(block.Plaintext),
	}, nil
}
