package container

import (
	"testing"

	"github.com/mananbatraa/mini-container-runtime/internal/digest"
	"github.com/mananbatraa/mini-container-runtime/internal/initproc"
	"github.com/mananbatraa/mini-container-runtime/internal/procfs"
)

type (
	initprocMount = initproc.Mount
	digestT       = digest.Digest
)

func startTime(t *testing.T, pid int) uint64 {
	t.Helper()
	st, err := procfs.StartTime(pid)
	if err != nil {
		t.Fatal(err)
	}
	return st
}
