package services

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

func authorizedKey(t *testing.T, pub any) string {
	t.Helper()
	k, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))
}

func newEd25519Key(t *testing.T) (string, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return authorizedKey(t, pub), priv
}

func TestParseSSHPublicKey(t *testing.T) {
	ed, _ := newEd25519Key(t)
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rsaSmall, _ := rsa.GenerateKey(rand.Reader, 1024)
	rsaOK, _ := rsa.GenerateKey(rand.Reader, 2048)

	norm, typ, fp, err := ParseSSHPublicKey("  " + ed + " lukas@laptop\n")
	if err != nil || norm != ed || typ != ssh.KeyAlgoED25519 || !strings.HasPrefix(fp, "SHA256:") {
		t.Fatalf("ed25519: %q %q %q %v", norm, typ, fp, err)
	}
	if _, typ, _, err := ParseSSHPublicKey(authorizedKey(t, &ec.PublicKey)); err != nil || typ != ssh.KeyAlgoECDSA256 {
		t.Fatalf("ecdsa: %q %v", typ, err)
	}
	if _, _, _, err := ParseSSHPublicKey(authorizedKey(t, &rsaOK.PublicKey)); err != nil {
		t.Fatalf("rsa 2048: %v", err)
	}
	if _, _, _, err := ParseSSHPublicKey(authorizedKey(t, &rsaSmall.PublicKey)); !errors.Is(err, ErrSSHKeyType) {
		t.Fatalf("rsa 1024 accepted: %v", err)
	}

	for name, raw := range map[string]string{
		"empty":        "",
		"garbage":      "hello world",
		"private key":  "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAA\n-----END OPENSSH PRIVATE KEY-----",
		"options":      `command="rm -rf /" ` + ed,
		"two keys":     ed + "\n" + ed,
		"truncated":    ed[:len(ed)-10],
		"huge comment": ed + " " + strings.Repeat("x", 20000),
	} {
		if _, _, _, err := ParseSSHPublicKey(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSplitSFTPUsername(t *testing.T) {
	cases := []struct {
		in, user, short string
		ok              bool
	}{
		{"lukas.1a2b3c4d", "lukas", "1a2b3c4d", true},
		{"Lukas.1A2B3C4D", "Lukas", "1a2b3c4d", true},
		{"lukas", "", "", false},
		{".1a2b3c4d", "", "", false},
		{"lukas.", "", "", false},
		{"lukas.1a2b3c4", "", "", false},
		{"lukas.1a2b3c4g", "", "", false},
		{"lukas.1a2b3c4d5", "", "", false},
	}
	for _, c := range cases {
		u, s, ok := SplitSFTPUsername(c.in)
		if ok != c.ok || u != c.user || s != c.short {
			t.Errorf("%q: got (%q, %q, %v)", c.in, u, s, ok)
		}
	}
	id := uuid.MustParse("1a2b3c4d-0000-4000-8000-000000000000")
	if got := SFTPUsername("lukas", id); got != "lukas.1a2b3c4d" {
		t.Errorf("SFTPUsername = %q", got)
	}
}

func TestRandomSFTPPassword(t *testing.T) {
	a, err := randomSFTPPassword()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := randomSFTPPassword()
	if len(a) != sftpPasswordLength || a == b {
		t.Fatalf("passwords %q %q", a, b)
	}
	for _, c := range a {
		if !strings.ContainsRune(sftpPasswordAlphabet, c) {
			t.Fatalf("unexpected character %q", c)
		}
	}
}
