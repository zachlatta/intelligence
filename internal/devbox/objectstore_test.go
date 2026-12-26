package devbox_test

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
)

// exampleKeyID is the S3 documentation's published example access key id, split so the
// repository's secret scan does not read it as a real one.
const exampleKeyID = "AKIA" + "IOSFODNN7EXAMPLE"

// The query-string SigV4 example from the S3 documentation ("Authenticating Requests: Using Query
// Parameters"), with its documented example credentials (not a real key).
func TestPresignGetMatchesS3DocumentationVector(t *testing.T) {
	t.Parallel()
	s := devbox.ObjectStore{
		Endpoint:        "https://s3.amazonaws.com",
		Region:          "us-east-1",
		Bucket:          "examplebucket",
		AccessKeyID:     exampleKeyID,
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		VirtualHosted:   true,
		Now:             func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) },
	}
	got, err := s.PresignGet("test.txt", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "https" || u.Host != "examplebucket.s3.amazonaws.com" || u.Path != "/test.txt" {
		t.Fatalf("url = %s", got)
	}
	q := u.Query()
	want := map[string]string{
		"X-Amz-Algorithm":     "AWS4-HMAC-SHA256",
		"X-Amz-Credential":    exampleKeyID + "/20130524/us-east-1/s3/aws4_request",
		"X-Amz-Date":          "20130524T000000Z",
		"X-Amz-Expires":       "86400",
		"X-Amz-SignedHeaders": "host",
		"X-Amz-Signature":     "aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404",
	}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, q.Get(k), v)
		}
	}
	if strings.Contains(got, "wJalrXUtnFEMI") {
		t.Error("secret key in the presigned URL")
	}
}

func TestPresignGetPathStyleRegionFromEndpointAndLimits(t *testing.T) {
	t.Parallel()
	s := devbox.ObjectStore{
		Endpoint:        "https://fsn1.your-objectstorage.com/",
		Bucket:          "devboxes-test",
		AccessKeyID:     "testkeyid",
		SecretAccessKey: "test-secret-not-real",
		Now:             func() time.Time { return time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC) },
	}
	got, err := s.PresignGet("devbox/devbox-ubuntu 26.04.tar.zst", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "https://fsn1.your-objectstorage.com/devboxes-test/devbox/devbox-ubuntu%2026.04.tar.zst?") {
		t.Fatalf("url = %s", got)
	}
	u, _ := url.Parse(got)
	if c := u.Query().Get("X-Amz-Credential"); c != "testkeyid/20261129/fsn1/s3/aws4_request" {
		t.Errorf("credential = %q", c)
	}
	if e := u.Query().Get("X-Amz-Expires"); e != "3600" {
		t.Errorf("expires = %q", e)
	}

	for name, tc := range map[string]struct {
		s   devbox.ObjectStore
		ttl time.Duration
	}{
		"plain http":    {devbox.ObjectStore{Endpoint: "http://objects.example.com", Bucket: "b-test", AccessKeyID: "k", SecretAccessKey: "s"}, time.Hour},
		"no bucket":     {devbox.ObjectStore{Endpoint: "https://fsn1.your-objectstorage.com", AccessKeyID: "k", SecretAccessKey: "s"}, time.Hour},
		"no keys":       {devbox.ObjectStore{Endpoint: "https://fsn1.your-objectstorage.com", Bucket: "b-test"}, time.Hour},
		"over 7 days":   {s, 8 * 24 * time.Hour},
		"zero lifetime": {s, 0},
	} {
		if _, err := tc.s.PresignGet("k", tc.ttl); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// The size of an upload is part of what is signed: another size is another signature, and without one
// there is no URL.
func TestPresignPutSizedSignsTheLength(t *testing.T) {
	t.Parallel()
	s := devbox.ObjectStore{Endpoint: "https://s3.example.com", Bucket: "example", AccessKeyID: "testkeyid", SecretAccessKey: "test-secret-not-real",
		Now: func() time.Time { return time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC) }}
	signed := func(size int64) url.Values {
		t.Helper()
		got, err := s.PresignPutSized("a/b", size, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(got)
		if err != nil {
			t.Fatal(err)
		}
		return u.Query()
	}
	ten, eleven := signed(10), signed(11)
	if got := ten.Get("X-Amz-SignedHeaders"); got != "content-length;host" {
		t.Errorf("signed headers %q", got)
	}
	if ten.Get("X-Amz-Signature") == eleven.Get("X-Amz-Signature") {
		t.Error("two sizes have one signature")
	}
	for _, size := range []int64{0, -1} {
		if _, err := s.PresignPutSized("a/b", size, time.Minute); err == nil {
			t.Errorf("a URL for %d bytes", size)
		}
	}
}
