package receiptadoption

import (
	"crypto/ed25519"
	"time"
)

// PrepareConsume binds the exact Desktops-signed v2 effect to the consume-v2
// request, including workspace and generation through the binding digest. It
// creates no checkpoint and confers no authority to execute a local effect.
// A protected monotonic host gate and live-lease atomicity are still required.
func PrepareConsume(fence EffectFenceV2, signature []byte, authority ed25519.PublicKey, expected BindingV2, incarnation, previous, next string, now time.Time) (ConsumeRequest, error) {
	var zero ConsumeRequest
	if !VerifyEffectFenceV2(fence, signature, authority, expected, now) {
		return zero, ErrPending
	}
	digest, err := DigestV2(expected)
	if err != nil {
		return zero, ErrPending
	}
	request := ConsumeRequest{OperationID: expected.OperationID, BindingDigest: digest, EffectID: fence.EffectID, Action: fence.Action, HostIncarnation: incarnation, PreviousCheckpoint: previous, NextCheckpoint: next}
	if _, err := consumeBytes(request); err != nil {
		return zero, ErrPending
	}
	return request, nil
}
