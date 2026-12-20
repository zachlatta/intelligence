package secretbroker

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// armour is a PEM line's dashes, kept apart so no line here reads as a key.
const armour = "-----"

// synthPublicKey is a fresh synthetic OpenSSH public key line (no comment) and its key.
func synthPublicKey(t *testing.T, ecdsaKey bool) (string, ssh.PublicKey) {
	t.Helper()
	var pub any
	if ecdsaKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		pub = &k.PublicKey
	} else {
		p, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		pub = p
	}
	pk, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pk))), pk
}

// A target's review is exactly what registering it would store: the defaults filled in, each
// pinned key's type and SHA256 fingerprint (as ssh-keygen -l shows it), comments dropped. It is
// computed from the input alone: nothing is fetched or learned over the network.
func TestReviewSSHTarget(t *testing.T) {
	t.Parallel()
	edLine, edKey := synthPublicKey(t, false)
	ecLine, ecKey := synthPublicKey(t, true)
	r, err := ReviewSSHTarget(SSHTarget{Name: "web-1", Address: "198.51.100.10", Login: "ops",
		HostKeys: []string{edLine + " root@web-1", "  " + ecLine + "  "}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Name != "web-1" || r.Address != "198.51.100.10" || r.Port != 22 || r.Login != "ops" || r.Principal != "ops" || r.MaxSessionSeconds != 3600 {
		t.Fatalf("review = %+v", r)
	}
	want := []SSHHostKeyReview{
		{Type: "ssh-ed25519", Fingerprint: ssh.FingerprintSHA256(edKey)},
		{Type: "ecdsa-sha2-nistp256", Fingerprint: ssh.FingerprintSHA256(ecKey)},
	}
	if len(r.HostKeys) != 2 || r.HostKeys[0] != want[0] || r.HostKeys[1] != want[1] {
		t.Fatalf("host keys = %+v, want %+v", r.HostKeys, want)
	}
	if fp := r.Fingerprints(); len(fp) != 2 || fp[0] != want[0].Fingerprint || fp[1] != want[1].Fingerprint {
		t.Fatalf("fingerprints = %v", fp)
	}
}

// Nothing secret is taken, even pasted by mistake into a field meant for public metadata: a
// private key (OpenSSH, PEM, encrypted or PuTTY), a token or password in any field or in a host
// key's comment. The refusal never repeats what was pasted.
func TestReviewSSHTargetRefusesSecrets(t *testing.T) {
	t.Parallel()
	edLine, _ := synthPublicKey(t, false)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	privPEM := string(pem.EncodeToMemory(block))
	encBlock, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("synthetic passphrase"))
	if err != nil {
		t.Fatal(err)
	}
	encPEM := string(pem.EncodeToMemory(encBlock))
	token := "ghp_" + strings.Repeat("A1b2C3", 6)
	base := func() SSHTarget {
		return SSHTarget{Name: "web-1", Address: "web-1.example.com", Login: "ops", HostKeys: []string{edLine}}
	}
	cases := map[string]struct {
		edit   func(*SSHTarget)
		secret string
	}{
		"private key as a host key":       {func(t *SSHTarget) { t.HostKeys = []string{privPEM} }, privPEM},
		"private key line by line":        {func(t *SSHTarget) { t.HostKeys = strings.Split(strings.TrimSpace(privPEM), "\n")[:3] }, strings.Split(privPEM, "\n")[1]},
		"encrypted private key":           {func(t *SSHTarget) { t.HostKeys = []string{edLine, encPEM} }, encPEM},
		"PEM RSA private key header":      {func(t *SSHTarget) { t.HostKeys = []string{armour + "BEGIN RSA PRIVATE KEY" + armour} }, "BEGIN RSA"},
		"PuTTY private key":               {func(t *SSHTarget) { t.HostKeys = []string{"PuTTY-User-Key-File-3: ssh-ed25519"} }, "PuTTY"},
		"token as the principal":          {func(t *SSHTarget) { t.Principal = token }, token},
		"token in a host key comment":     {func(t *SSHTarget) { t.HostKeys = []string{edLine + " " + token} }, token},
		"Intelligence token as principal": {func(t *SSHTarget) { t.Principal = "igt_" + strings.Repeat("a", 40) }, "igt_"},
		"password in a host key comment":  {func(t *SSHTarget) { t.HostKeys = []string{edLine + " password=hunter2hunter2"} }, "hunter2"},
	}
	for name, c := range cases {
		tg := base()
		c.edit(&tg)
		_, err := ReviewSSHTarget(tg)
		var in *InputError
		if !errors.As(err, &in) {
			t.Fatalf("%s: %v, want an input error", name, err)
		}
		if strings.Contains(err.Error(), c.secret) || strings.Contains(err.Error(), "AAAA") {
			t.Fatalf("%s: the refusal repeats the input: %q", name, err)
		}
	}
}

// Each pinned key once: the same key twice (with or without a comment) is a mistake.
func TestReviewSSHTargetRefusesADuplicateHostKey(t *testing.T) {
	t.Parallel()
	edLine, _ := synthPublicKey(t, false)
	var in *InputError
	if _, err := ReviewSSHTarget(SSHTarget{Name: "web-1", Address: "web-1.example.com", Login: "ops",
		HostKeys: []string{edLine, edLine + " again"}}); !errors.As(err, &in) {
		t.Fatalf("duplicate host key: %v", err)
	}
}

// A review's digest covers every field the owner confirms: any change makes another digest.
func TestSSHTargetReviewDigest(t *testing.T) {
	t.Parallel()
	edLine, _ := synthPublicKey(t, false)
	ecLine, _ := synthPublicKey(t, true)
	base := SSHTarget{Name: "web-1", Address: "web-1.example.com", Port: 2222, Login: "ops", Principal: "p-1",
		HostKeys: []string{edLine}, MaxSessionSeconds: 1800}
	digest := func(tg SSHTarget) string {
		r, err := ReviewSSHTarget(tg)
		if err != nil {
			t.Fatal(err)
		}
		return r.Digest()
	}
	want := digest(base)
	commented := base
	commented.HostKeys = []string{edLine + " a comment"}
	if digest(commented) != want || !strings.HasPrefix(want, "sha256:") {
		t.Fatalf("a key comment, which is not stored, changed the digest (or it is %q)", want)
	}
	for name, edit := range map[string]func(*SSHTarget){
		"name":      func(x *SSHTarget) { x.Name = "web-2" },
		"address":   func(x *SSHTarget) { x.Address = "198.51.100.10" },
		"port":      func(x *SSHTarget) { x.Port = 22 },
		"login":     func(x *SSHTarget) { x.Login = "root" },
		"principal": func(x *SSHTarget) { x.Principal = "p-2" },
		"session":   func(x *SSHTarget) { x.MaxSessionSeconds = 3600 },
		"keys":      func(x *SSHTarget) { x.HostKeys = []string{edLine, ecLine} },
		"key order": func(x *SSHTarget) { x.HostKeys = []string{ecLine} },
	} {
		x := base
		x.HostKeys = slices.Clone(base.HostKeys)
		edit(&x)
		if digest(x) == want {
			t.Errorf("%s: same digest", name)
		}
	}
}
