package fileio

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestImmutablePublicationAndConcurrentWriters(t *testing.T) {
	root, body := t.TempDir(), []byte("immutable 中文")
	hash := fmt.Sprintf("%x", sha256.Sum256(body))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := Publish(root, "objects/"+hash, hash, bytes.NewReader(body)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	p := filepath.Join(root, "objects", hash)
	if got, _ := os.ReadFile(p); !bytes.Equal(got, body) {
		t.Fatal("publication damaged")
	}
	if err := os.WriteFile(p, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Publish(root, "objects/"+hash, hash, bytes.NewReader(body)); err == nil {
		t.Fatal("corruption overwritten")
	}
	if got, _ := os.ReadFile(p); string(got) != "corrupt" {
		t.Fatal("corrupt destination changed")
	}
	entries, _ := os.ReadDir(filepath.Dir(p))
	if len(entries) != 1 {
		t.Fatal("temporary files leaked")
	}
}

func TestConfinementAndWrongDigest(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{"../escape", "/absolute", "a/../escape", "a//b", "a\\b", "a:b", "."} {
		if _, err := Resolve(root, p); err == nil {
			t.Fatalf("unsafe path accepted: %q", p)
		}
	}
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("expected")))
	if _, err := Publish(root, "bad", hash, bytes.NewReader([]byte("actual"))); err == nil {
		t.Fatal("mismatch published")
	}
	if _, err := os.Stat(filepath.Join(root, "bad")); !os.IsNotExist(err) {
		t.Fatal("bad final file exists")
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "link")); err == nil {
		if _, err := Resolve(root, "link/escape"); err == nil {
			t.Fatal("symlink escape accepted")
		}
	}
}
