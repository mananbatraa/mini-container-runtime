package cli

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestReadmeDocumentsTheCLI keeps README.md in step with `mcr --help`: every
// command, every run flag and every MCR_* variable the binary knows about
// must appear in the README's usage section or variable table.
func TestReadmeDocumentsTheCLI(t *testing.T) {
	b, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	readme := string(b)
	start := strings.Index(readme, "## Usage")
	end := strings.Index(readme, "## Build and run")
	if start < 0 || end < start {
		t.Fatal("README has no Usage section before Build and run")
	}
	usageDoc := readme[start:end]

	cmds := regexp.MustCompile(`(?m)^  ([a-z]+) `).FindAllStringSubmatch(usage, -1)
	if len(cmds) < 15 {
		t.Fatalf("found only %d commands in the usage text", len(cmds))
	}
	for _, m := range cmds {
		if !regexp.MustCompile(`(?m)^  ` + m[1] + `\b`).MatchString(usageDoc) {
			t.Errorf("command %q is missing from the README usage block", m[1])
		}
	}

	for _, v := range regexp.MustCompile(`MCR_[A-Z_]+`).FindAllString(usage, -1) {
		if !strings.Contains(usageDoc, "| `"+v+"` |") {
			t.Errorf("variable %s is missing from the README table", v)
		}
	}

	// Every flag of every command, as its -h lists them.
	flagRe := regexp.MustCompile(`(?m)^  (-[a-z-]+)`)
	n := 0
	for _, m := range cmds {
		var errOut strings.Builder
		Main([]string{m[1], "-h"}, Env{Stdin: strings.NewReader(""), Stdout: &strings.Builder{}, Stderr: &errOut, Getenv: func(string) string { return "" }})
		for _, f := range flagRe.FindAllStringSubmatch(errOut.String(), -1) {
			n++
			name := f[1]
			if len(name) > 2 {
				name = "-" + name // documented in the long form, --name
			}
			if !regexp.MustCompile(`(^|[\s\[|])` + regexp.QuoteMeta(name) + `([\s\]=|]|$)`).MatchString(usageDoc) {
				t.Errorf("%s flag %s is missing from the README usage block", m[1], name)
			}
		}
	}
	if n < 30 {
		t.Fatalf("found only %d flags across the commands' -h output", n)
	}
}
