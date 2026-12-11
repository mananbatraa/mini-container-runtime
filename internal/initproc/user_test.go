package initproc

import (
	"reflect"
	"strings"
	"testing"
)

const passwd = `root:x:0:0:root:/root:/bin/sh
# comment line
daemon:x:1:1:daemon:/usr/sbin:/usr/sbin/nologin
app:x:1000:1000:App:/home/app:/bin/sh
broken:x:notanumber:0::/:/bin/sh
`

const group = `root:x:0:
wheel:x:10:app,other
app:x:1000:
docker:x:999:app
`

func resolve(t *testing.T, spec string) (Identity, error) {
	t.Helper()
	return ResolveUser(spec, strings.NewReader(passwd), strings.NewReader(group))
}

func TestResolveUser(t *testing.T) {
	cases := map[string]Identity{
		"":          {UID: 0, GID: 0, Home: "/root"},
		"root":      {UID: 0, GID: 0, Home: "/root"},
		"app":       {UID: 1000, GID: 1000, Home: "/home/app", Groups: []int{10, 999}},
		"1000":      {UID: 1000, GID: 1000, Home: "/home/app", Groups: []int{10, 999}},
		"app:wheel": {UID: 1000, GID: 10, Home: "/home/app"},
		"app:42":    {UID: 1000, GID: 42, Home: "/home/app"},
		"4242":      {UID: 4242, GID: 4242, Home: "/"},
		"4242:4243": {UID: 4242, GID: 4243, Home: "/"},
		"daemon":    {UID: 1, GID: 1, Home: "/usr/sbin"},
	}
	for spec, want := range cases {
		got, err := resolve(t, spec)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("ResolveUser(%q) = %+v, %v; want %+v", spec, got, err, want)
		}
	}
}

func TestResolveUserErrors(t *testing.T) {
	for _, spec := range []string{"nobody-here", "app:nogroup", "-1", "1:-5"} {
		if _, err := resolve(t, spec); err == nil {
			t.Errorf("ResolveUser(%q) succeeded", spec)
		}
	}
}

func TestResolveUserWithoutFiles(t *testing.T) {
	id, err := ResolveUser("1234:5678", nil, nil)
	if err != nil || id.UID != 1234 || id.GID != 5678 {
		t.Fatalf("numeric without passwd: %+v %v", id, err)
	}
	if _, err := ResolveUser("app", nil, nil); err == nil {
		t.Fatal("named user without passwd succeeded")
	}
}

func TestWithDefaults(t *testing.T) {
	got := withDefaults([]string{"PATH=/custom", "A=1"}, "/root", "box")
	want := []string{"PATH=/custom", "A=1", "HOME=/root", "HOSTNAME=box"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	got = withDefaults(nil, "/home/app", "h")
	if len(got) != 3 || !strings.HasPrefix(got[0], "PATH=/usr/local/sbin") {
		t.Fatalf("got %v", got)
	}
}
