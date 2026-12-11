package storage

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidKey(t *testing.T) {
	good := []string{"a", "t1/c2/2026/12/0193f1e2-aaaa-7bbb-8ccc-0123456789ab", "x.pdf", "a_b-c/d.e"}
	bad := []string{"", "/abs", "trail/", "a//b", "../x", "a/../b", "a/./b", ".", "..", `a\b`, "a b", "ü", strings.Repeat("a", 513)}
	for _, k := range good {
		if !ValidKey(k) {
			t.Errorf("ValidKey(%q) = false, want true", k)
		}
	}
	for _, k := range bad {
		if ValidKey(k) {
			t.Errorf("ValidKey(%q) = true, want false", k)
		}
	}
}

func read(t *testing.T, s Store, key string) string {
	t.Helper()
	rc, err := s.Open(context.Background(), key)
	if err != nil {
		t.Fatalf("open %s: %v", key, err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exercise(t *testing.T, s Store) {
	ctx := context.Background()
	key := "tenant/company/2026/12/file"
	n, err := s.Put(ctx, key, strings.NewReader("hello"))
	if err != nil || n != 5 {
		t.Fatalf("put: n=%d err=%v", n, err)
	}
	if got := read(t, s, key); got != "hello" {
		t.Fatalf("read %q", got)
	}
	if _, err := s.Put(ctx, key, strings.NewReader("replaced")); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s, key); got != "replaced" {
		t.Fatalf("after replace: %q", got)
	}
	if err := s.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("open after delete: %v, want ErrNotFound", err)
	}
	if err := s.Delete(ctx, key); err != nil {
		t.Fatalf("deleting a missing file: %v", err)
	}
	for _, k := range []string{"../escape", "/abs", "a//b"} {
		if _, err := s.Put(ctx, k, strings.NewReader("x")); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("put %q: %v, want ErrInvalidKey", k, err)
		}
		if _, err := s.Open(ctx, k); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("open %q: %v, want ErrInvalidKey", k, err)
		}
	}
}

func TestLocal(t *testing.T) {
	s, err := NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	exercise(t, s)
}

func TestMemory(t *testing.T) {
	s := NewMemory()
	exercise(t, s)
	if s.Len() != 0 {
		t.Fatalf("memory store keeps %d files after delete", s.Len())
	}
}

// failingReader returns some bytes, then an error.
type failingReader struct{ sent bool }

func (f *failingReader) Read(p []byte) (int, error) {
	if !f.sent {
		f.sent = true
		return copy(p, "partial"), nil
	}
	return 0, errors.New("connection reset")
}

func regularFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestLocalFailedPutLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	s, err := NewLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(context.Background(), "a/b/c", &failingReader{}); err == nil {
		t.Fatal("put with a failing reader succeeded")
	}
	if _, err := s.Open(context.Background(), "a/b/c"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("half-written file is visible: %v", err)
	}
	if files := regularFiles(t, dir); len(files) != 0 {
		t.Fatalf("temporary files left behind: %v", files)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Put(ctx, "a/b/d", strings.NewReader("data")); !errors.Is(err, context.Canceled) {
		t.Fatalf("put with a cancelled context: %v", err)
	}
	if files := regularFiles(t, dir); len(files) != 0 {
		t.Fatalf("cancelled put left files: %v", files)
	}
}
