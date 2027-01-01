package secret

import (
	"bytes"
	"strings"
	"testing"
)

func TestAPIKeys(t *testing.T) {
	a, err := NewAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := NewAPIKey()
	if a == b || !strings.HasPrefix(a, APIKeyPrefix) || len(a) < 40 {
		t.Fatalf("weak keys: %q %q", a, b)
	}
	if !bytes.Equal(HashAPIKey(a), HashAPIKey(a)) || bytes.Equal(HashAPIKey(a), HashAPIKey(b)) {
		t.Error("hash is not a stable function of the key")
	}
	if hint := Hint(a); strings.Contains(hint, a[10:]) || len(hint) > 12 {
		t.Errorf("hint %q reveals too much", hint)
	}
}

func TestBox(t *testing.T) {
	box, err := NewBox(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := box.Seal("refresh-example", "conn1/refresh")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("refresh-example")) {
		t.Fatal("plaintext in the sealed value")
	}
	again, _ := box.Seal("refresh-example", "conn1/refresh")
	if bytes.Equal(sealed, again) {
		t.Error("nonce reuse")
	}
	if got, err := box.Open(sealed, "conn1/refresh"); err != nil || got != "refresh-example" {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := box.Open(sealed, "conn2/refresh"); err == nil {
		t.Error("a value sealed for one row opened in another")
	}
	flipped := bytes.Clone(sealed)
	flipped[len(flipped)-1] ^= 1
	for name, bad := range map[string][]byte{"tampered": flipped, "short": {1, 2}, "empty": nil} {
		if _, err := box.Open(bad, "conn1/refresh"); err == nil {
			t.Errorf("%s value opened", name)
		}
	}
	other, err := NewBox(bytes.Repeat([]byte{8}, 32))
	if err != nil || other == nil {
		t.Fatal(err)
	}
	if _, err := other.Open(sealed, "conn1/refresh"); err == nil {
		t.Error("opened with the wrong key")
	}
	if _, err := NewBox([]byte("short")); err == nil {
		t.Error("short key accepted")
	}
}
