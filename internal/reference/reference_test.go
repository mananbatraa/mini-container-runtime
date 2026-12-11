package reference

import "testing"

const dgst = "sha256:2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"

func TestParse(t *testing.T) {
	cases := []struct {
		in                        string
		domain, repo, tag, digest string
		familiar                  string
	}{
		{"alpine", "docker.io", "library/alpine", "latest", "", "alpine:latest"},
		{"alpine:3.20", "docker.io", "library/alpine", "3.20", "", "alpine:3.20"},
		{"library/busybox:musl", "docker.io", "library/busybox", "musl", "", "busybox:musl"},
		{"grafana/grafana:12.1.1", "docker.io", "grafana/grafana", "12.1.1", "", "grafana/grafana:12.1.1"},
		{"index.docker.io/library/alpine", "docker.io", "library/alpine", "latest", "", "alpine:latest"},
		{"ghcr.io/org/team/app:v1", "ghcr.io", "org/team/app", "v1", "", "ghcr.io/org/team/app:v1"},
		{"localhost:5000/probe", "localhost:5000", "probe", "latest", "", "localhost:5000/probe:latest"},
		{"localhost/probe:x", "localhost", "probe", "x", "", "localhost/probe:x"},
		{"127.0.0.1:41234/test/probe:latest", "127.0.0.1:41234", "test/probe", "latest", "", "127.0.0.1:41234/test/probe:latest"},
		{"alpine@" + dgst, "docker.io", "library/alpine", "", dgst, "alpine@" + dgst},
		{"mirror.gcr.io/library/alpine:3.20@" + dgst, "mirror.gcr.io", "library/alpine", "3.20", dgst, "mirror.gcr.io/library/alpine:3.20@" + dgst},
		{"a/b__c/d-e.f", "docker.io", "a/b__c/d-e.f", "latest", "", "a/b__c/d-e.f:latest"},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			r, err := Parse(c.in)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if r.Domain != c.domain || r.Repository != c.repo || r.Tag != c.tag || string(r.Digest) != c.digest {
				t.Fatalf("got %+v", r)
			}
			if r.Familiar() != c.familiar {
				t.Fatalf("Familiar = %q, want %q", r.Familiar(), c.familiar)
			}
			// The canonical form must round-trip.
			again, err := Parse(r.String())
			if err != nil || again != r {
				t.Fatalf("round trip of %q: %+v, %v", r.String(), again, err)
			}
		})
	}
}

func TestIdentifier(t *testing.T) {
	r, _ := Parse("alpine:3.20@" + dgst)
	if r.Identifier() != dgst {
		t.Fatalf("Identifier prefers digest, got %q", r.Identifier())
	}
	r, _ = Parse("alpine:3.20")
	if r.Identifier() != "3.20" {
		t.Fatalf("Identifier = %q", r.Identifier())
	}
}

func TestParseRejects(t *testing.T) {
	for _, in := range []string{
		"",
		"Alpine",
		"alpine:",
		"alpine:bad tag",
		"alpine@sha256:abc",
		"alpine@md5:" + dgst[7:],
		"-alpine",
		"a//b",
		"alpine/",
		"localhost:5000/",
		"bad_domain.io:x/app",
		"alpine:" + string(make([]byte, 0)) + "-starts-with-dash",
	} {
		if r, err := Parse(in); err == nil {
			t.Errorf("Parse(%q) = %+v, want error", in, r)
		}
	}
}
