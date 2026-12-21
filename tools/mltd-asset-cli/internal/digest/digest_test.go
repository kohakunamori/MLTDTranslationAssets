package digest

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestOrderedBoundedHashes(t *testing.T) {
	root := t.TempDir()
	paths := []string{}
	for i := 0; i < 35; i++ {
		p := filepath.Join(root, fmt.Sprintf("%02d", i))
		body := []byte(fmt.Sprintf("translated-%d-中文", i))
		if err := os.WriteFile(p, body, 0600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	paths = append(paths, paths[2])
	got, err := HashFiles(context.Background(), paths, 3)
	if err != nil {
		t.Fatal(err)
	}
	for i, value := range got {
		body, _ := os.ReadFile(paths[i])
		if value.Path != paths[i] || value.Size != int64(len(body)) || value.SHA256 != fmt.Sprintf("%x", sha256.Sum256(body)) {
			t.Fatalf("wrong hash/order: %+v", value)
		}
	}
	if _, err = HashFiles(context.Background(), paths, 65); err == nil {
		t.Fatal("unbounded workers accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = HashFiles(ctx, paths, 1); err == nil {
		t.Fatal("cancellation ignored")
	}
	if _, err = HashFiles(context.Background(), append(paths, filepath.Join(root, "missing")), 2); err == nil {
		t.Fatal("missing file accepted")
	}
	if _, err = HashFile(root); err == nil {
		t.Fatal("directory accepted")
	}
}
