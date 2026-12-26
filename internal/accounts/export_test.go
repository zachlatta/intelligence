package accounts

import (
	"crypto/sha256"
	"sync/atomic"
)

var AddressSubject = addressSubject

// CountHashes gives s password slots of its own, whose hashes are cheap, and counts them.
func (s *Store) CountHashes() *atomic.Int64 {
	n, h := &atomic.Int64{}, newPasswordHasher(maxHashes)
	h.key = func(pw, salt []byte, _, _ uint32, _ uint8, _ uint32) []byte {
		n.Add(1)
		sum := sha256.Sum256(append(append([]byte{}, salt...), pw...))
		return sum[:]
	}
	s.hasher = h
	return n
}

// FillHashSlots takes every password slot of s until the returned function is called.
func (s *Store) FillHashSlots() (free func()) {
	for range cap(s.hasher.slots) {
		s.hasher.slots <- struct{}{}
	}
	return func() {
		for range cap(s.hasher.slots) {
			<-s.hasher.slots
		}
	}
}
