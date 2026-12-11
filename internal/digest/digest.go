// Package digest implements the subset of OCI content digests the runtime
// needs: sha256 digests in "sha256:<64 hex>" form, validation, and a writer
// that verifies content while it streams.
package digest

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strings"
)

// Digest is an OCI content digest such as
// "sha256:6c3c624b58dbbcd3c0dd82b4c53f04194d1247c6eebdaab7c610cf7d66709b3b".
type Digest string

// Algorithm is the only digest algorithm supported.
const Algorithm = "sha256"

// ErrMismatch is returned when content does not hash to the expected digest.
var ErrMismatch = errors.New("digest mismatch")

// Parse validates s and returns it as a Digest.
func Parse(s string) (Digest, error) {
	d := Digest(s)
	return d, d.Validate()
}

// FromBytes returns the sha256 digest of b.
func FromBytes(b []byte) Digest {
	sum := sha256.Sum256(b)
	return Digest(Algorithm + ":" + hex.EncodeToString(sum[:]))
}

// Validate reports whether d is a well-formed sha256 digest.
func (d Digest) Validate() error {
	alg, hexPart, ok := strings.Cut(string(d), ":")
	if !ok {
		return fmt.Errorf("invalid digest %q: missing algorithm", string(d))
	}
	if alg != Algorithm {
		return fmt.Errorf("invalid digest %q: unsupported algorithm %q", string(d), alg)
	}
	if len(hexPart) != sha256.Size*2 {
		return fmt.Errorf("invalid digest %q: want %d hex characters", string(d), sha256.Size*2)
	}
	for _, c := range hexPart {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fmt.Errorf("invalid digest %q: non-lowercase-hex character %q", string(d), c)
		}
	}
	return nil
}

// Hex returns the hex part of the digest.
func (d Digest) Hex() string {
	_, h, _ := strings.Cut(string(d), ":")
	return h
}

// Short returns the first 12 hex characters, as `docker images` shows them.
func (d Digest) Short() string {
	h := d.Hex()
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

func (d Digest) String() string { return string(d) }

// Verifier hashes everything written to it and checks the result against an
// expected digest and size.
type Verifier struct {
	want Digest
	h    hash.Hash
	n    int64
}

// NewVerifier returns a Verifier for want.
func NewVerifier(want Digest) *Verifier {
	return &Verifier{want: want, h: sha256.New()}
}

func (v *Verifier) Write(p []byte) (int, error) {
	n, _ := v.h.Write(p)
	v.n += int64(n)
	return n, nil
}

// Written returns the number of bytes hashed so far.
func (v *Verifier) Written() int64 { return v.n }

// Verify returns nil if the content hashed so far matches the expected digest
// and, when size >= 0, the expected size.
func (v *Verifier) Verify(size int64) error {
	if size >= 0 && v.n != size {
		return fmt.Errorf("%w: %s: got %d bytes, want %d", ErrMismatch, v.want, v.n, size)
	}
	got := Digest(Algorithm + ":" + hex.EncodeToString(v.h.Sum(nil)))
	if got != v.want {
		return fmt.Errorf("%w: got %s, want %s", ErrMismatch, got, v.want)
	}
	return nil
}
