package cas

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestCASDedupeAndLegacyIntegrity(t *testing.T) {
	root, source := t.TempDir(), filepath.Join(t.TempDir(), "input")
	body := []byte("artifact")
	hash := fmt.Sprintf("%x", sha256.Sum256(body))
	if err := os.WriteFile(source, body, 0600); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(root, "objects", "sha256", hash[:2], hash)
	if err := os.MkdirAll(filepath.Dir(legacy), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, []byte("wrong"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Put(root, source); err == nil {
		t.Fatal("corrupt legacy adopted")
	}
	flat := filepath.Join(root, "objects", "sha256", hash)
	if _, err := os.Stat(flat); !os.IsNotExist(err) {
		t.Fatal("bad flat name published")
	}
	if err := os.WriteFile(legacy, body, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := Put(root, source)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Deduped || got.Size != int64(len(body)) {
		t.Fatalf("bad legacy result %+v", got)
	}
	if b, _ := os.ReadFile(flat); !bytes.Equal(body, b) {
		t.Fatal("wrong flat bytes")
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatal("legacy removed")
	}
	first, _ := os.Stat(flat)
	got, err = Put(root, source)
	if err != nil || !got.Deduped {
		t.Fatal(got, err)
	}
	second, _ := os.Stat(flat)
	if !os.SameFile(first, second) || !first.ModTime().Equal(second.ModTime()) {
		t.Fatal("dedupe rewrote file")
	}
	if err := os.WriteFile(flat, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Put(root, source); err == nil {
		t.Fatal("corrupt CAS replaced")
	}
}

func TestCASEmptyIsZeroWrite(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "empty")
	if err := os.WriteFile(source, nil, 0600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "never-created")
	if _, err := Put(root, source); err == nil {
		t.Fatal("empty accepted")
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("empty created store")
	}
}
