package digest

import (
	"errors"
	"strings"
	"testing"
)

func TestFromBytesAndValidate(t *testing.T) {
	d := FromBytes([]byte("hello"))
	if want := "sha256:2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"; string(d) != want {
		t.Fatalf("FromBytes = %s, want %s", d, want)
	}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	if d.Short() != "2cf24dba5fb0" {
		t.Fatalf("Short = %s", d.Short())
	}
}

func TestValidateRejects(t *testing.T) {
	for _, s := range []string{
		"",
		"2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824",
		"sha512:2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824",
		"sha256:2cf24d",
		"sha256:" + strings.Repeat("G", 64),
		"sha256:" + strings.Repeat("A", 64),
		"sha256:../../../../etc/passwd" + strings.Repeat("a", 39),
	} {
		if _, err := Parse(s); err == nil {
			t.Errorf("Parse(%q) succeeded, want error", s)
		}
	}
}

func TestVerifier(t *testing.T) {
	want := FromBytes([]byte("hello world"))
	v := NewVerifier(want)
	_, _ = v.Write([]byte("hello "))
	_, _ = v.Write([]byte("world"))
	if err := v.Verify(11); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if err := v.Verify(-1); err != nil {
		t.Fatalf("Verify without size: %v", err)
	}
	if err := v.Verify(12); !errors.Is(err, ErrMismatch) {
		t.Fatalf("size mismatch: got %v", err)
	}
	bad := NewVerifier(want)
	_, _ = bad.Write([]byte("hello there"))
	if err := bad.Verify(11); !errors.Is(err, ErrMismatch) {
		t.Fatalf("content mismatch: got %v", err)
	}
}
