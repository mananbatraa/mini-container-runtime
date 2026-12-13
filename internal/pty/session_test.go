package pty

import (
	"bytes"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestSessionRelaysBothWays(t *testing.T) {
	master, slave := openPair(t)
	// The "container" side reads raw so the test sees exactly the bytes.
	if _, err := MakeRaw(int(slave.Fd())); err != nil {
		t.Fatal(err)
	}
	var out syncBuffer
	s := Attach(master, strings.NewReader("typed"), &out)

	readUntil(t, slave, "typed")
	if _, err := slave.WriteString("printed"); err != nil {
		t.Fatal(err)
	}
	// Output written before the slave closes is all delivered.
	_ = slave.Close()
	start := time.Now()
	s.Close(5 * time.Second)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("Close waited %v although the output had ended", elapsed)
	}
	if out.String() != "printed" {
		t.Errorf("output = %q", out.String())
	}
	s.Close(time.Second) // a second Close is harmless
}

func TestSessionCloseGivesUpAfterDrain(t *testing.T) {
	master, _ := openPair(t) // the slave stays open: output never ends
	s := Attach(master, nil, io.Discard)
	start := time.Now()
	s.Close(200 * time.Millisecond)
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond || elapsed > 3*time.Second {
		t.Errorf("Close took %v, want about the drain time", elapsed)
	}
}

func TestSessionMirrorsTheCallersTerminal(t *testing.T) {
	// The caller's own terminal is another pty; its slave is "stdin".
	callerMaster, callerTTY := openPair(t)
	if err := SetSize(callerMaster, Size{Rows: 40, Cols: 120}); err != nil {
		t.Fatal(err)
	}
	before, _ := unix.IoctlGetTermios(int(callerTTY.Fd()), unix.TCGETS)

	master, slave := openPair(t)
	s := Attach(master, callerTTY, io.Discard)

	if got, err := GetSize(int(slave.Fd())); err != nil || got != (Size{Rows: 40, Cols: 120}) {
		t.Errorf("container terminal size = %+v, %v; want the caller's", got, err)
	}
	during, _ := unix.IoctlGetTermios(int(callerTTY.Fd()), unix.TCGETS)
	if during.Lflag&(unix.ICANON|unix.ECHO|unix.ISIG) != 0 {
		t.Errorf("caller's terminal not raw during the session: lflag %#x", during.Lflag)
	}
	// A resize of the caller's window follows on SIGWINCH.
	if err := SetSize(callerMaster, Size{Rows: 50, Cols: 160}); err != nil {
		t.Fatal(err)
	}
	if err := unix.Kill(os.Getpid(), unix.SIGWINCH); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, _ := GetSize(int(slave.Fd()))
		if got == (Size{Rows: 50, Cols: 160}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("size after SIGWINCH = %+v", got)
		}
		time.Sleep(10 * time.Millisecond)
	}

	_ = slave.Close()
	s.Close(time.Second)
	after, _ := unix.IoctlGetTermios(int(callerTTY.Fd()), unix.TCGETS)
	if *after != *before {
		t.Errorf("caller's terminal not restored: %+v, want %+v", after, before)
	}
}
