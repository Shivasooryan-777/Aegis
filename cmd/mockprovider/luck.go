package main

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
)

// luck returns a number from 0 up to, but not including, 1.
//
// It depends on its inputs alone, never on arrival order, so the same request
// has the same luck in every run with the same seed. The purpose keeps separate
// questions apart: a request that fails is not also more likely to be slow.
func luck(seed uint64, purpose, requestID string, accepted int) float64 {
	sum := sha256.Sum256(fmt.Appendf(nil, "%d|%s|%d|%s", seed, purpose, accepted, requestID))
	return float64(binary.BigEndian.Uint64(sum[:8])>>11) / (1 << 53)
}
