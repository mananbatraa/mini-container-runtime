package overlay

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOptionsOrderAndValidation(t *testing.T) {
	l := Layout{Lower: []string{"/l/base", "/l/mid", "/l/top"}, Upper: "/c/upper", Work: "/c/work"}
	got, err := l.Options()
	if err != nil {
		t.Fatal(err)
	}
	if want := "lowerdir=/l/top:/l/mid:/l/base,upperdir=/c/upper,workdir=/c/work"; got != want {
		t.Fatalf("Options = %q, want %q", got, want)
	}
	if l.Lower[0] != "/l/base" {
		t.Fatal("Options must not reorder the caller's slice")
	}
	bad := []Layout{
		{Upper: "/u", Work: "/w"},
		{Lower: []string{"/a"}},
		{Lower: []string{"relative"}, Upper: "/u", Work: "/w"},
		{Lower: []string{"/a:b"}, Upper: "/u", Work: "/w"},
		{Lower: []string{"/a"}, Upper: "/u,x", Work: "/w"},
	}
	for _, b := range bad {
		if _, err := b.Options(); err == nil {
			t.Errorf("Options(%+v) succeeded", b)
		}
	}
}

func TestOptionsTooLong(t *testing.T) {
	var lower []string
	for i := 0; i < 60; i++ {
		lower = append(lower, "/var/lib/mcr/layers/"+strings.Repeat("a", 64)+"/diff")
	}
	_, err := Layout{Lower: lower, Upper: "/u", Work: "/w"}.Options()
	if err == nil || !strings.Contains(err.Error(), "kernel limit") {
		t.Fatalf("want length error, got %v", err)
	}
}

func TestMountAndUnmount(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("mounting overlayfs needs root")
	}
	dir := t.TempDir()
	lower := filepath.Join(dir, "lower")
	if err := os.MkdirAll(lower, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lower, "base.txt"), []byte("base"), 0o644); err != nil {
		t.Fatal(err)
	}
	l := Layout{Lower: []string{lower}, Upper: filepath.Join(dir, "upper"), Work: filepath.Join(dir, "work")}
	target := filepath.Join(dir, "merged")
	if err := l.Mount(target); err != nil {
		t.Skipf("overlayfs unavailable here: %v", err)
	}
	defer func() { _ = Unmount(target) }()
	if b, err := os.ReadFile(filepath.Join(target, "base.txt")); err != nil || string(b) != "base" {
		t.Fatalf("lower content not visible: %q %v", b, err)
	}
	if err := os.WriteFile(filepath.Join(target, "base.txt"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(lower, "base.txt")); string(b) != "base" {
		t.Fatal("write reached the lower layer")
	}
	if b, _ := os.ReadFile(filepath.Join(l.Upper, "base.txt")); string(b) != "changed" {
		t.Fatal("copy-up missing from upper")
	}
	if err := Unmount(target); err != nil {
		t.Fatal(err)
	}
	if err := Unmount(target); err != nil {
		t.Fatalf("second unmount: %v", err)
	}
}
