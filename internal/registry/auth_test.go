package registry

import "testing"

func TestParseChallenge(t *testing.T) {
	c, err := ParseChallenge(`Bearer realm="https://auth.docker.io/token",service="registry.docker.io",scope="repository:library/alpine:pull"`)
	if err != nil {
		t.Fatal(err)
	}
	if c.Scheme != "bearer" || c.Params["realm"] != "https://auth.docker.io/token" ||
		c.Params["service"] != "registry.docker.io" || c.Params["scope"] != "repository:library/alpine:pull" {
		t.Fatalf("got %+v", c)
	}
}

func TestParseChallengeQuotingAndCase(t *testing.T) {
	c, err := ParseChallenge(`BEARER Realm="https://x/token" , scope="repository:a:pull,push", error=insufficient_scope, note="say \"hi\""`)
	if err != nil {
		t.Fatal(err)
	}
	if c.Params["realm"] != "https://x/token" || c.Params["scope"] != "repository:a:pull,push" ||
		c.Params["error"] != "insufficient_scope" || c.Params["note"] != `say "hi"` {
		t.Fatalf("got %#v", c.Params)
	}
	b, err := ParseChallenge(`Basic realm="Registry"`)
	if err != nil || b.Scheme != "basic" {
		t.Fatalf("basic: %+v %v", b, err)
	}
}

func TestParseChallengeErrors(t *testing.T) {
	for _, h := range []string{"", `Bearer realm="unterminated`, `Bearer =x`} {
		if _, err := ParseChallenge(h); err == nil {
			t.Errorf("ParseChallenge(%q) succeeded", h)
		}
	}
}
