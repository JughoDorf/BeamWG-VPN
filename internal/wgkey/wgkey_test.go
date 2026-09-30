package wgkey

import (
	"encoding/json"
	"testing"
)

// Test vector from RFC 7748 section 6.1.
func TestPublicVector(t *testing.T) {
	priv, err := Parse("77076d0a7318a57d3c16c17251b26645df4c2f87ebc0992ab177fba51db92c2a")
	if err != nil {
		t.Fatal(err)
	}
	want := "8520f0098930a754748b7ddcb43ef75a0dbf3a0d26381af4eba4a98eaa9b4e6a"
	if got := priv.Public().Hex(); got != want {
		t.Fatalf("public key %s, want %s", got, want)
	}
}

func TestFormats(t *testing.T) {
	k := MustNewPrivate()
	if k[0]&7 != 0 || k[31]&128 != 0 || k[31]&64 == 0 {
		t.Fatal("private key not clamped")
	}
	for _, s := range []string{k.String(), k.URLString(), k.Hex(), k.URLString() + "="} {
		p, err := Parse(s)
		if err != nil || p != k {
			t.Fatalf("parse %q: %v", s, err)
		}
	}
	if _, err := Parse("AAAA"); err == nil {
		t.Fatal("accepted short key")
	}
	b, _ := json.Marshal(struct{ K Key }{k})
	var out struct{ K Key }
	if err := json.Unmarshal(b, &out); err != nil || out.K != k {
		t.Fatalf("json round trip: %v", err)
	}
	if len(k.String()) != 44 {
		t.Fatal("unexpected base64 length")
	}
}
