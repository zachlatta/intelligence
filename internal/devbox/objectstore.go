package devbox

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// ObjectStore is a private bucket in S3-compatible object storage (Hetzner Object Storage on the
// devboxes account) that holds the devbox image. It only presigns: a box in Rescue fetches the
// image with a short-lived URL, so the keys never leave Intelligence.
type ObjectStore struct {
	Endpoint        string // https://<location>.your-objectstorage.com
	Region          string // SigV4 region; default the endpoint's first label (fsn1)
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
	VirtualHosted   bool // https://<bucket>.<endpoint host>/<key>; default path style, as deploy/devbox/upload
	Now             func() time.Time
}

// MaxPresignTTL: S3 rejects a SigV4 query-string signature valid for longer than 7 days.
const MaxPresignTTL = 7 * 24 * time.Hour

// PresignGet returns a GET URL for key valid for ttl (SigV4 query-string authentication,
// UNSIGNED-PAYLOAD, signed header host only).
func (s ObjectStore) PresignGet(key string, ttl time.Duration) (string, error) {
	if ttl <= 0 || ttl > MaxPresignTTL {
		return "", fmt.Errorf("presign lifetime %s is outside (0, 7 days]", ttl)
	}
	endpoint := strings.TrimRight(s.Endpoint, "/")
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("object storage endpoint must be an https URL with no path")
	}
	if s.Bucket == "" || strings.ContainsAny(s.Bucket, "/?#") {
		return "", errors.New("object storage bucket is not set")
	}
	if s.AccessKeyID == "" || s.SecretAccessKey == "" {
		return "", errors.New("object storage credentials are not set")
	}
	region := s.Region
	if region == "" {
		region = strings.SplitN(u.Hostname(), ".", 2)[0]
	}
	now := time.Now().UTC()
	if s.Now != nil {
		now = s.Now().UTC()
	}
	amzDate := now.Format("20060102T150405Z")
	day := now.Format("20060102")
	scope := day + "/" + region + "/s3/aws4_request"

	host := u.Host
	path := "/" + s3Escape(s.Bucket) + "/" + s3EscapePath(key)
	if s.VirtualHosted {
		host = s.Bucket + "." + u.Host
		path = "/" + s3EscapePath(key)
	}
	q := []string{
		"X-Amz-Algorithm=AWS4-HMAC-SHA256",
		"X-Amz-Credential=" + s3Escape(s.AccessKeyID+"/"+scope),
		"X-Amz-Date=" + amzDate,
		"X-Amz-Expires=" + fmt.Sprint(int64(ttl/time.Second)),
		"X-Amz-SignedHeaders=host",
	}
	query := strings.Join(q, "&") // already in byte order
	canonical := strings.Join([]string{"GET", path, query, "host:" + host + "\n", "host", "UNSIGNED-PAYLOAD"}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(sum[:])

	k := hmacSHA256([]byte("AWS4"+s.SecretAccessKey), day)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, "s3")
	k = hmacSHA256(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(k, toSign))
	return "https://" + host + path + "?" + query + "&X-Amz-Signature=" + sig, nil
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// s3Escape is SigV4 URI encoding: everything but unreserved characters is %XX (uppercase).
func s3Escape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// s3EscapePath encodes each segment of an object key, keeping the slashes.
func s3EscapePath(key string) string {
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = s3Escape(p)
	}
	return strings.Join(parts, "/")
}
