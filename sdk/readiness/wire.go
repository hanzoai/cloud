package readiness

import zap "zap-proto.io/go"

// VerdictMedia is an explicit opt-in to the one-bit native /readyz reply.
// A failed check discloses no subsystem names or dependency errors.
const VerdictMedia = "application/vnd.hanzo.ready.v1+zap"

// Verdict encodes the whole v1 wire contract, one boolean at root offset 0.
// A probe can compare the complete expected frame and reject truncated,
// oversized or noncanonical replies without decoding arbitrary payloads.
func Verdict(ready bool) []byte {
	b := zap.NewBuilder(zap.HeaderSize + 1)
	obj := b.StartObject(1)
	obj.SetBool(0, ready)
	obj.FinishAsRoot()
	return b.Finish()
}
