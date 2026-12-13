package pty

import (
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// Session relays a container's terminal (its master) to the caller's
// streams: what the caller types goes to the container, what the
// container writes comes back. When the caller's input is itself a
// terminal it is switched to raw mode for the session, so line editing,
// echo and Ctrl-C are the container's business, and its window size is
// mirrored now and on every SIGWINCH.
type Session struct {
	master    *os.File
	outDone   chan struct{}
	restore   func() error
	stopWinch chan struct{}
	once      sync.Once
}

// Attach starts relaying between master and the caller's in and out. in
// may be nil (nothing is sent).
func Attach(master *os.File, in io.Reader, out io.Writer) *Session {
	s := &Session{master: master, outDone: make(chan struct{})}
	if f, ok := in.(*os.File); ok && IsTerminal(int(f.Fd())) {
		fd := int(f.Fd())
		if sz, err := GetSize(fd); err == nil {
			_ = SetSize(master, sz)
		}
		if restore, err := MakeRaw(fd); err == nil {
			s.restore = restore
		}
		s.stopWinch = make(chan struct{})
		winch := make(chan os.Signal, 1)
		signal.Notify(winch, syscall.SIGWINCH)
		go func() {
			defer signal.Stop(winch)
			for {
				select {
				case <-winch:
					if sz, err := GetSize(fd); err == nil {
						_ = SetSize(master, sz)
					}
				case <-s.stopWinch:
					return
				}
			}
		}()
	}
	if in != nil {
		go func() { _, _ = io.Copy(master, in) }()
	}
	go func() {
		defer close(s.outDone)
		// Ends with EIO once no process holds the slave any more.
		_, _ = io.Copy(out, master)
	}()
	return s
}

// Close waits up to drain for the container's output to end (the slave
// is closed when the last process holding it exits), then restores the
// caller's terminal and closes the master. It is safe to call twice.
func (s *Session) Close(drain time.Duration) {
	s.once.Do(func() {
		select {
		case <-s.outDone:
		case <-time.After(drain):
		}
		if s.stopWinch != nil {
			close(s.stopWinch)
		}
		if s.restore != nil {
			_ = s.restore()
		}
		_ = s.master.Close()
		<-s.outDone
	})
}
