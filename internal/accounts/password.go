package accounts

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// argon2id with OWASP's parameters (19 MiB, 2 passes, 1 lane), stored as a PHC string, which
// carries them, so they can be raised later without breaking older hashes.
const (
	argonTime    = 2
	argonMemory  = 19 * 1024
	argonThreads = 1
	argonKeyLen  = 32
)

// maxHashes is how many passwords the server hashes at once: each takes argonMemory while it runs.
const maxHashes = 4

// passwordHasher makes and checks password hashes, a few at a time.
type passwordHasher struct {
	slots chan struct{} // one held for each hash that runs
	key   func(password, salt []byte, time, memory uint32, threads uint8, keyLen uint32) []byte
}

func newPasswordHasher(atOnce int) *passwordHasher {
	return &passwordHasher{slots: make(chan struct{}, atOnce), key: argon2.IDKey}
}

// sharedHasher is every Store's, so the limit is the process's.
var sharedHasher = newPasswordHasher(maxHashes)

// derive runs argon2id once it has a slot. A caller whose ctx ends stops waiting and hashes nothing;
// a hash that has begun cannot be stopped, so it keeps its slot for the few milliseconds it takes.
func (h *passwordHasher) derive(ctx context.Context, pw string, salt []byte, time, memory uint32, threads uint8, keyLen uint32) ([]byte, error) {
	select {
	case h.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-h.slots }()
	if err := ctx.Err(); err != nil { // both were ready
		return nil, err
	}
	return h.key([]byte(pw), salt, time, memory, threads, keyLen), nil
}

// dummyHash is checked against for an unknown username, so its answer takes as long as a known one's.
// No password is known to match it.
var dummyHash = phc(make([]byte, 16), make([]byte, argonKeyLen))

// phc is a hash as it is stored, with the parameters it was made with.
func phc(salt, key []byte) string {
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads,
		b64.EncodeToString(salt), b64.EncodeToString(key))
}

func (h *passwordHasher) hash(ctx context.Context, pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := h.derive(ctx, pw, salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	if err != nil {
		return "", err
	}
	return phc(salt, key), nil
}

// verify says whether pw is hash's password; an error is ctx's, and says nothing about pw.
func (h *passwordHasher) verify(ctx context.Context, hash, pw string) (bool, error) {
	parts := strings.Split(hash, "$") // "", argon2id, v=19, m=..,t=..,p=.., salt, key
	if len(parts) != 6 || parts[1] != "argon2id" || parts[2] != fmt.Sprintf("v=%d", argon2.Version) {
		return false, nil
	}
	var m, t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil || m == 0 || m > 1<<20 || t == 0 || t > 16 || p == 0 {
		return false, nil
	}
	b64 := base64.RawStdEncoding
	salt, err1 := b64.DecodeString(parts[4])
	want, err2 := b64.DecodeString(parts[5])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false, nil
	}
	got, err := h.derive(ctx, pw, salt, t, m, p, uint32(len(want)))
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}
