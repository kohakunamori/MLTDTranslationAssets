// Package digest provides bounded streaming hashes for local immutable assets.
package digest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"sync"
)

const BufferBytes = 256 * 1024

type File struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

func Valid(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, c := range value {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func Workers(count int) (int, error) {
	if count == 0 {
		return 8, nil
	}
	if count < 1 || count > 64 {
		return 0, fmt.Errorf("workers must be between 1 and 64")
	}
	return count, nil
}

func HashFile(path string) (File, error) {
	return hashFile(context.Background(), path, make([]byte, BufferBytes))
}

type contextReader struct {
	context.Context
	io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func hashFile(ctx context.Context, path string, buffer []byte) (File, error) {
	result := File{Path: path}
	f, err := os.Open(path)
	if err != nil {
		return result, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return result, err
	}
	if !before.Mode().IsRegular() {
		return result, fmt.Errorf("source is not a regular file: %s", path)
	}
	hash := sha256.New()
	n, err := io.CopyBuffer(hash, contextReader{ctx, f}, buffer)
	if err != nil {
		return result, err
	}
	after, err := f.Stat()
	if err != nil {
		return result, err
	}
	if n != before.Size() || n != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return result, fmt.Errorf("source changed while hashing: %s", path)
	}
	result.Size, result.SHA256 = n, hex.EncodeToString(hash.Sum(nil))
	return result, nil
}

// HashFiles preserves input order, including repeated paths, and stops scheduling
// work after the first error. Each worker owns one fixed-size buffer.
func HashFiles(ctx context.Context, paths []string, workers int) ([]File, error) {
	workers, err := Workers(workers)
	if err != nil {
		return nil, err
	}
	results := make([]File, len(paths))
	if len(paths) == 0 {
		return results, nil
	}
	if workers > len(paths) {
		workers = len(paths)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int)
	var wg sync.WaitGroup
	var first error
	var once sync.Once
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buffer := make([]byte, BufferBytes)
			for index := range jobs {
				value, err := hashFile(ctx, paths[index], buffer)
				if err != nil {
					once.Do(func() { first = err; cancel() })
					continue
				}
				results[index] = value
			}
		}()
	}
schedule:
	for i := range paths {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break schedule
		}
	}
	close(jobs)
	wg.Wait()
	if first != nil {
		return nil, first
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}
