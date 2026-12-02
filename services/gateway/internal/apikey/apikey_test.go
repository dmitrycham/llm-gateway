package apikey

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"testing"
)

// "lgw_" plus 32 bytes in unpadded base64url (43 characters).
const wantKeyLen = len(Prefix) + 43

func TestGenerate(t *testing.T) {
	key, displayPrefix, hash := Generate()

	if !strings.HasPrefix(key, Prefix) {
		t.Errorf("key %q lacks the %q prefix", key, Prefix)
	}
	if len(key) != wantKeyLen {
		t.Errorf("len(key) = %d, want %d", len(key), wantKeyLen)
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(key, Prefix))
	if err != nil {
		t.Errorf("key body is not unpadded base64url: %v", err)
	} else if len(raw) != 32 {
		t.Errorf("key body decodes to %d bytes, want 32", len(raw))
	}

	if DisplayLen != 12 {
		t.Errorf("DisplayLen = %d, want 12", DisplayLen)
	}
	if displayPrefix != key[:DisplayLen] {
		t.Errorf("display prefix = %q, want the first %d characters of the key %q", displayPrefix, DisplayLen, key[:DisplayLen])
	}
	if !bytes.Equal(hash, Hash(key)) {
		t.Errorf("Generate hash = %x, want Hash(key) = %x", hash, Hash(key))
	}
}

func TestGenerateUnique(t *testing.T) {
	seen := make(map[string]bool)
	for range 100 {
		key, _, _ := Generate()
		if seen[key] {
			t.Fatalf("Generate returned %q twice", key)
		}
		seen[key] = true
	}
}

func TestHash(t *testing.T) {
	cases := map[string]string{
		"generated": func() string { k, _, _ := Generate(); return k }(),
		"fixed":     Prefix + "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"empty":     "",
	}
	for name, key := range cases {
		t.Run(name, func(t *testing.T) {
			h := Hash(key)
			if len(h) != sha256.Size {
				t.Errorf("len(Hash) = %d, want %d", len(h), sha256.Size)
			}
			if !bytes.Equal(h, Hash(key)) {
				t.Error("Hash is not deterministic")
			}
			want := sha256.Sum256([]byte(key))
			if !bytes.Equal(h, want[:]) {
				t.Errorf("Hash = %x, want SHA-256 %x", h, want)
			}
			if key != "" && bytes.Contains(h, []byte(key)) {
				t.Error("Hash contains the key bytes")
			}
		})
	}

	a, _, _ := Generate()
	b, _, _ := Generate()
	if bytes.Equal(Hash(a), Hash(b)) {
		t.Error("two different keys have the same hash")
	}
}
