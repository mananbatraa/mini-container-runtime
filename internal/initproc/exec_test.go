package initproc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLookPath(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	sbin := filepath.Join(dir, "sbin")
	for _, d := range []string{bin, sbin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p string, mode os.FileMode) {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(bin, "tool"), 0o755)
	write(filepath.Join(bin, "data"), 0o644) // not executable
	write(filepath.Join(sbin, "data"), 0o755)
	if err := os.Mkdir(filepath.Join(bin, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := bin + ":" + sbin

	if got, err := LookPath("tool", path); err != nil || got != filepath.Join(bin, "tool") {
		t.Errorf("tool: %q %v", got, err)
	}
	// A non-executable earlier match is skipped, like a shell does.
	if got, err := LookPath("data", path); err != nil || got != filepath.Join(sbin, "data") {
		t.Errorf("data: %q %v", got, err)
	}
	for _, missing := range []string{"nope", "dir"} {
		if _, err := LookPath(missing, path); err == nil || !strings.Contains(err.Error(), "not found in $PATH") {
			t.Errorf("%s: %v", missing, err)
		}
	}
	// Paths with a slash are used as given, but must be executable files.
	if got, err := LookPath(filepath.Join(bin, "tool"), ""); err != nil || got != filepath.Join(bin, "tool") {
		t.Errorf("absolute: %q %v", got, err)
	}
	if _, err := LookPath(filepath.Join(bin, "data"), path); err == nil {
		t.Error("non-executable absolute path accepted")
	}
	if _, err := LookPath(filepath.Join(bin, "gone"), path); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Errorf("missing absolute path: %v", err)
	}
}

func TestEnvValue(t *testing.T) {
	env := []string{"PATH=/a", "X=1", "PATH=/b"}
	if got := envValue(env, "PATH"); got != "/b" {
		t.Errorf("last PATH wins: %q", got)
	}
	if got := envValue(env, "NOPE"); got != "" {
		t.Errorf("missing: %q", got)
	}
}
