package password_test

import (
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/password"
)

// encode builds a stored hash with the given iterations, without the cost of password.Hash.
func encode(t *testing.T, given string, iterations int) string {
	t.Helper()
	salt := []byte("0123456789abcdef")
	key, err := pbkdf2.Key(sha256.New, given, salt, iterations, 32)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", iterations,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))
}

func TestHashAndVerify(t *testing.T) {
	const given = "correct horse"
	first, err := password.Hash(given)
	if err != nil {
		t.Fatal(err)
	}
	second, err := password.Hash(given)
	if err != nil {
		t.Fatal(err)
	}
	format := regexp.MustCompile(`^pbkdf2-sha256\$600000\$[A-Za-z0-9+/]{22}\$[A-Za-z0-9+/]{43}$`)
	if !format.MatchString(first) {
		t.Errorf("Hash() = %q, want %s", first, format)
	}
	if first == second {
		t.Error("two hashes of one password are equal: the salt is not random")
	}
	if strings.Contains(first, given) {
		t.Error("the hash holds the password")
	}
	for name, tc := range map[string]struct {
		given string
		want  bool
	}{
		"right": {given, true},
		"wrong": {"correct horsf", false},
		"empty": {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := password.Verify(tc.given, first)
			if err != nil || got != tc.want {
				t.Errorf("Verify() = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// A later change of the iterations must keep the old hashes valid.
func TestVerifyReadsTheIterationsOfTheText(t *testing.T) {
	for _, iterations := range []int{1, 2, 1000} {
		t.Run(fmt.Sprint(iterations), func(t *testing.T) {
			encoded := encode(t, "pw", iterations)
			if got, err := password.Verify("pw", encoded); err != nil || !got {
				t.Errorf("Verify() = %v, %v; want true", got, err)
			}
			if got, err := password.Verify("other", encoded); err != nil || got {
				t.Errorf("Verify(wrong) = %v, %v; want false", got, err)
			}
		})
	}
}

func TestVerifyMalformed(t *testing.T) {
	const marker = "HASHMARKER"
	salt := base64.RawStdEncoding.EncodeToString([]byte("0123456789abcdef"))
	key := base64.RawStdEncoding.EncodeToString(make([]byte, 32))
	cases := map[string]string{
		"empty":                "",
		"plain text":           marker,
		"parts missing":        "pbkdf2-sha256$1$" + marker,
		"too many parts":       "pbkdf2-sha256$1$" + salt + "$" + key + "$" + marker,
		"unknown algorithm":    marker + "$1$" + salt + "$" + key,
		"iterations not a num": "pbkdf2-sha256$" + marker + "$" + salt + "$" + key,
		"iterations 0":         "pbkdf2-sha256$0$" + salt + "$" + key,
		"iterations negative":  "pbkdf2-sha256$-1$" + salt + "$" + key,
		"iterations too large": "pbkdf2-sha256$10000001$" + salt + "$" + key,
		"iterations overflow":  "pbkdf2-sha256$99999999999999999999$" + salt + "$" + key,
		"bad salt base64":      "pbkdf2-sha256$1$!" + marker + "$" + key,
		"empty salt":           "pbkdf2-sha256$1$$" + key,
		"bad key base64":       "pbkdf2-sha256$1$" + salt + "$!" + marker,
		"padded key":           "pbkdf2-sha256$1$" + salt + "$" + key + "=",
		"short key":            "pbkdf2-sha256$1$" + salt + "$" + salt,
		"empty key":            "pbkdf2-sha256$1$" + salt + "$",
	}
	for name, encoded := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := password.Verify("pw", encoded)
			if err == nil || got {
				t.Fatalf("Verify() = %v, %v; want false and an error", got, err)
			}
			for _, secret := range []string{marker, salt, key} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error %q quotes the stored text", err)
				}
			}
		})
	}
}

func TestGenerate(t *testing.T) {
	format := regexp.MustCompile(`^[A-Za-z0-9_-]{32}$`)
	first, second := password.Generate(), password.Generate()
	if !format.MatchString(first) || !format.MatchString(second) {
		t.Errorf("Generate() = %q, %q; want 32 characters of base64url", first, second)
	}
	if first == second {
		t.Error("two calls gave the same password")
	}
}

func TestDummy(t *testing.T) {
	first, err := password.Dummy()
	if err != nil {
		t.Fatal(err)
	}
	second, err := password.Dummy()
	if err != nil || first != second {
		t.Errorf("Dummy() changed between calls: %v", err)
	}
	// It must cost as much as the hash of a real password.
	if !strings.HasPrefix(first, "pbkdf2-sha256$600000$") {
		t.Error("Dummy() has not the cost of Hash()")
	}
	if got, err := password.Verify("", first); err != nil || got {
		t.Errorf("Verify() = %v, %v; want false", got, err)
	}
}
