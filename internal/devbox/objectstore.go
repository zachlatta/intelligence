package devbox

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ObjectStore is a private bucket in S3-compatible object storage (Hetzner Object Storage on the
// devboxes account) that holds the devbox image. It presigns: a box in Rescue fetches the image,
// and the image builder uploads one, with short-lived URLs, so the keys never leave Intelligence.
// Intelligence itself checks (Head, GetSmall) and prunes (Delete) images the same way.
type ObjectStore struct {
	Endpoint        string // https://<location>.your-objectstorage.com
	Region          string // SigV4 region; default the endpoint's first label (fsn1)
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
	VirtualHosted   bool // https://<bucket>.<endpoint host>/<key>; default path style, as deploy/devbox/upload
	Now             func() time.Time
	HTTP            *http.Client // for Head, GetSmall and Delete; default a client with a 60 s timeout
}

// MaxPresignTTL: S3 rejects a SigV4 query-string signature valid for longer than 7 days.
const MaxPresignTTL = 7 * 24 * time.Hour

// PresignGet returns a GET URL for key valid for ttl (SigV4 query-string authentication,
// UNSIGNED-PAYLOAD, signed header host only).
func (s ObjectStore) PresignGet(key string, ttl time.Duration) (string, error) {
	return s.Presign(http.MethodGet, key, ttl)
}

// PresignPut returns a PUT URL for key valid for ttl: the holder can write that one object (a
// single PUT, so under 5 GiB) and nothing else.
func (s ObjectStore) PresignPut(key string, ttl time.Duration) (string, error) {
	return s.Presign(http.MethodPut, key, ttl)
}

// PresignPutSized is PresignPut for an object of exactly size bytes: the length is signed too, so the
// store refuses a PUT whose Content-Length is another, or that has none.
func (s ObjectStore) PresignPutSized(key string, size int64, ttl time.Duration) (string, error) {
	if size <= 0 {
		return "", errors.New("an upload needs its size")
	}
	return s.presign(http.MethodPut, key, ttl, fmt.Sprintf("content-length:%d\n", size), "content-length;")
}

// Presign returns a URL for method on key valid for ttl (SigV4 query-string authentication,
// UNSIGNED-PAYLOAD, signed header host only).
func (s ObjectStore) Presign(method, key string, ttl time.Duration) (string, error) {
	return s.presign(method, key, ttl, "", "")
}

// presign signs the headers given too: their canonical lines and names, which come before host.
func (s ObjectStore) presign(method, key string, ttl time.Duration, headers, names string) (string, error) {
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
		"X-Amz-SignedHeaders=" + s3Escape(names+"host"),
	}
	query := strings.Join(q, "&") // already in byte order
	canonical := strings.Join([]string{method, path, query, headers + "host:" + host + "\n", names + "host", "UNSIGNED-PAYLOAD"}, "\n")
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

func (s ObjectStore) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return &http.Client{Timeout: 60 * time.Second}
}

func (s ObjectStore) do(ctx context.Context, method, key string) (*http.Response, error) {
	u, err := s.Presign(method, key, 15*time.Minute)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	res, err := s.client().Do(req)
	if err != nil {
		// The error names the presigned URL; keep only the method and key.
		return nil, fmt.Errorf("%s %s: request failed", method, key)
	}
	return res, nil
}

// Head returns the size of the object at key, and false (no error) when there is none.
func (s ObjectStore) Head(ctx context.Context, key string) (int64, bool, error) {
	res, err := s.do(ctx, http.MethodHead, key)
	if err != nil {
		return 0, false, err
	}
	_ = res.Body.Close()
	switch {
	case res.StatusCode == http.StatusNotFound:
		return 0, false, nil
	case res.StatusCode/100 != 2:
		return 0, false, fmt.Errorf("HEAD %s: %s", key, res.Status)
	}
	return res.ContentLength, true, nil
}

// GetSmall returns the object at key, refusing one larger than max bytes.
func (s ObjectStore) GetSmall(ctx context.Context, key string, max int64) ([]byte, error) {
	res, err := s.do(ctx, http.MethodGet, key)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return nil, fmt.Errorf("GET %s: %s", key, res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, max+1))
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", key, err)
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("GET %s: larger than %d bytes", key, max)
	}
	return b, nil
}

// Delete removes the object at key; one that is not there counts as deleted.
func (s ObjectStore) Delete(ctx context.Context, key string) error {
	res, err := s.do(ctx, http.MethodDelete, key)
	if err != nil {
		return err
	}
	_ = res.Body.Close()
	if res.StatusCode/100 != 2 && res.StatusCode != http.StatusNotFound {
		return fmt.Errorf("DELETE %s: %s", key, res.Status)
	}
	return nil
}
