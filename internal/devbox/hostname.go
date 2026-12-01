package devbox

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// A devbox's host name is <prefix>-YYYYMMDD-<6 hex>, the UTC date it was approved and three random
// bytes. It is the Robot server_name, /etc/hostname and the box's fleet host name, so the whole
// name must be one RFC 1123 DNS label (at most 63 characters).
const (
	// DefaultHostNamePrefix names boxes when DEVBOXES_NAME_PREFIX is unset.
	DefaultHostNamePrefix = "devbox"
	// hostNameSuffixLen is len("-YYYYMMDD-") plus six hex digits.
	hostNameSuffixLen = 16
	// MaxHostNamePrefixLen keeps <prefix>-YYYYMMDD-<6 hex> within a 63-character DNS label.
	MaxHostNamePrefixLen = 63 - hostNameSuffixLen
)

var (
	hostNamePrefixRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	hostNameSuffixRE = regexp.MustCompile(`^-[0-9]{8}-[0-9a-f]{6}$`)
)

// ValidateHostNamePrefix reports whether prefix can start a devbox host name: lowercase letters,
// digits and hyphens, starting and ending with a letter or digit, at most MaxHostNamePrefixLen.
func ValidateHostNamePrefix(prefix string) error {
	switch {
	case prefix == "":
		return fmt.Errorf("devbox host name prefix is empty")
	case len(prefix) > MaxHostNamePrefixLen:
		return fmt.Errorf("devbox host name prefix %q is %d characters; at most %d keep <prefix>-YYYYMMDD-<6 hex> a 63-character DNS label",
			prefix, len(prefix), MaxHostNamePrefixLen)
	case !hostNamePrefixRE.MatchString(prefix):
		return fmt.Errorf("devbox host name prefix %q: use lowercase letters, digits and hyphens, starting and ending with a letter or digit", prefix)
	}
	return nil
}

func hostNamePrefixOrDefault(prefix string) string {
	if prefix == "" {
		return DefaultHostNamePrefix
	}
	return prefix
}

// NewHostName returns a fresh <prefix>-YYYYMMDD-<6 hex> name for a box approved at now (UTC date).
// An empty prefix means DefaultHostNamePrefix.
func NewHostName(prefix string, now time.Time) string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%s-%s", hostNamePrefixOrDefault(prefix), now.UTC().Format("20060102"), hex.EncodeToString(b[:]))
}

// IsHostName reports whether name is one NewHostName(prefix, …) could have made: exactly the
// prefix, then -YYYYMMDD-<6 hex>. A server another prefix named, or one named by hand, is not.
// An empty prefix means DefaultHostNamePrefix; an invalid prefix matches nothing.
func IsHostName(prefix, name string) bool {
	prefix = hostNamePrefixOrDefault(prefix)
	if ValidateHostNamePrefix(prefix) != nil {
		return false
	}
	rest, ok := strings.CutPrefix(name, prefix)
	return ok && hostNameSuffixRE.MatchString(rest)
}
