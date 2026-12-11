package fsutil

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestWriteReadJSON(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	in := map[string]int{"a": 1}
	if err := WriteJSON(p, in, 0o600); err != nil {
		t.Fatal(err)
	}
	var out map[string]int
	if err := ReadJSON(p, &out); err != nil || out["a"] != 1 {
		t.Fatalf("got %v %v", out, err)
	}
	fi, _ := os.Stat(p)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("perm %v", fi.Mode())
	}
	entries, _ := os.ReadDir(filepath.Dir(p))
	if len(entries) != 1 {
		t.Fatalf("temp files left behind: %v", entries)
	}
	if err := os.WriteFile(p, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ReadJSON(p, &out); err == nil {
		t.Fatal("bad JSON accepted")
	}
}

func TestLockSerialises(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lock")
	counter, maxSeen, inside := 0, 0, 0
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := LockFile(p)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			inside++
			if inside > maxSeen {
				maxSeen = inside
			}
			counter++
			mu.Unlock()
			mu.Lock()
			inside--
			mu.Unlock()
			_ = l.Unlock()
		}()
	}
	wg.Wait()
	if counter != 8 || maxSeen != 1 {
		t.Fatalf("counter=%d maxInside=%d", counter, maxSeen)
	}
}
