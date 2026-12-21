package r2

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"time"

	"mltd.local/assetcli/internal/digest"
	"mltd.local/assetcli/internal/fileio"
)

type Error struct {
	Message   string
	Transient bool
}

func (e *Error) Error() string { return e.Message }
func (e *Error) Kind() string {
	if e.Transient {
		return "transient"
	}
	return "validation"
}

type Client struct {
	base  string
	token string
	http  *http.Client
}

func NewClient(endpoint, token string) (*Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("invalid publisher endpoint")
	}
	if u.Scheme != "https" {
		ip := net.ParseIP(u.Hostname())
		if u.Scheme != "http" || (u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback())) {
			return nil, fmt.Errorf("publisher endpoint requires HTTPS (HTTP is allowed only for loopback fixtures)")
		}
	}
	if token == "" || strings.ContainsAny(token, "\r\n") {
		return nil, fmt.Errorf("invalid publisher credential")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	return &Client{strings.TrimRight(endpoint, "/"), token, &http.Client{Transport: transport, Timeout: 180 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (c *Client) Close() { c.http.CloseIdleConnections() }

func (c *Client) request(ctx context.Context, method, key string, body io.Reader, length int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/"+key, body)
	if err != nil {
		return nil, fmt.Errorf("invalid publisher request")
	}
	if body != nil {
		req.ContentLength = length
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("User-Agent", "mltd-r2-publisher/1")
	req.Header.Set("Accept-Encoding", "identity")
	if method == "PUT" {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	if method == "POST" {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(req)
	if err != nil {
		return nil, &Error{"R2 transport failed", true}
	}
	if response.StatusCode != 200 && response.StatusCode != 201 {
		response.Body.Close()
		transient := response.StatusCode == 408 || response.StatusCode == 429 || response.StatusCode == 500 || response.StatusCode == 502 || response.StatusCode == 503 || response.StatusCode == 504
		return nil, &Error{fmt.Sprintf("R2 %s: HTTP %d", method, response.StatusCode), transient}
	}
	return response, nil
}

func readJSON(reader io.Reader, value any) error {
	limited := io.LimitReader(reader, 16*1024*1024+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return &Error{"R2 JSON transport failed", true}
	}
	if len(body) > 16*1024*1024 {
		return fmt.Errorf("R2 JSON response is too large")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(value); err != nil {
		return fmt.Errorf("invalid R2 JSON response")
	}
	if decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("unexpected trailing R2 JSON")
	}
	return nil
}

// RequestOnce performs a single metered HTTP operation. Python retains its
// existing retry and Class B budget gates when using the compatibility adapter.
func (c *Client) RequestOnce(ctx context.Context, key, path string, put bool) (any, error) {
	if strings.HasPrefix(key, "inventory?") {
		if put || path != "" {
			return nil, fmt.Errorf("invalid inventory operation")
		}
		u, err := url.Parse(key)
		if err != nil || u.Path != "inventory" {
			return nil, fmt.Errorf("invalid inventory query")
		}
		prefix := u.Query().Get("prefix")
		if prefix != "objects/sha256/" && prefix != "packs/sha256/" && prefix != "build-cache/sha256/" {
			return nil, fmt.Errorf("invalid inventory prefix")
		}
		response, err := c.request(ctx, "GET", key, nil, 0)
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		var result any
		if err := readJSON(response.Body, &result); err != nil {
			return nil, err
		}
		return result, nil
	}
	if !ValidKey(key) || path == "" {
		return nil, fmt.Errorf("invalid content address or destination")
	}
	expected := key[strings.LastIndex(key, "/")+1:]
	if put {
		verified, err := digest.HashFile(path)
		if err != nil {
			return nil, err
		}
		if verified.SHA256 != expected {
			return nil, fmt.Errorf("local object has wrong SHA-256")
		}
		input, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer input.Close()
		info, err := input.Stat()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("upload source is not a regular file")
		}
		if info.Size() != verified.Size {
			return nil, fmt.Errorf("upload source changed")
		}
		hash := sha256.New()
		response, err := c.request(ctx, "PUT", key, io.TeeReader(input, hash), info.Size())
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		var result struct {
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
		}
		if err := readJSON(response.Body, &result); err != nil {
			return nil, err
		}
		if hex.EncodeToString(hash.Sum(nil)) != expected || result.SHA256 != expected || result.Size != info.Size() {
			return nil, fmt.Errorf("R2 upload acknowledgement does not match local object")
		}
		return result, nil
	}
	response, err := c.request(ctx, "GET", key, nil, 0)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	temporary, target, err := stage(path)
	if err != nil {
		return nil, err
	}
	name := temporary.Name()
	defer os.Remove(name)
	hash := sha256.New()
	n, err := io.CopyBuffer(io.MultiWriter(temporary, hash), response.Body, make([]byte, digest.BufferBytes))
	if err == nil {
		err = temporary.Sync()
	}
	closeErr := temporary.Close()
	if err != nil {
		return nil, &Error{"R2 download transport failed", true}
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if (response.ContentLength >= 0 && n != response.ContentLength) || hex.EncodeToString(hash.Sum(nil)) != expected {
		return nil, fmt.Errorf("R2 download has wrong checksum or size")
	}
	if err = install(name, target); err != nil {
		return nil, err
	}
	return map[string]any{"sha256": expected, "size": n}, nil
}

func stage(destination string) (*os.File, string, error) {
	abs, err := filepath.Abs(destination)
	if err != nil {
		return nil, "", err
	}
	parent, base := filepath.Dir(abs), filepath.Base(abs)
	target, err := fileio.Resolve(parent, base)
	if err != nil {
		return nil, "", err
	}
	if err = os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return nil, "", err
	}
	if _, err = fileio.Resolve(parent, base); err != nil {
		return nil, "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".r2-*.tmp")
	return tmp, target, err
}
func install(temporary, target string) error {
	if _, err := fileio.Resolve(filepath.Dir(target), filepath.Base(target)); err != nil {
		return err
	}
	return os.Rename(temporary, target)
}

func (c *Client) Inventory(ctx context.Context, prefix string) (map[string]int64, error) {
	result := map[string]int64{}
	cursor := ""
	seen := map[string]bool{}
	for {
		query := url.Values{"prefix": []string{prefix}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		page, err := c.RequestOnce(ctx, "inventory?"+query.Encode(), "", false)
		if err != nil {
			return nil, err
		}
		object, ok := page.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid R2 inventory page")
		}
		items, ok := object["objects"].([]any)
		if !ok {
			return nil, fmt.Errorf("invalid R2 inventory objects")
		}
		for _, value := range items {
			item, ok := value.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("invalid R2 inventory object")
			}
			key, kok := item["key"].(string)
			hash, hok := item["sha256"].(string)
			number, nok := item["size"].(json.Number)
			size, err := number.Int64()
			if !kok || !hok || !nok || err != nil || size < 0 || !strings.HasPrefix(key, prefix) || !ValidKey(key) || hash != key[strings.LastIndex(key, "/")+1:] {
				return nil, fmt.Errorf("R2 inventory contains an unverified object")
			}
			if old, exists := result[key]; exists && old != size {
				return nil, fmt.Errorf("R2 inventory contains conflicting duplicate objects")
			}
			result[key] = size
		}
		value, exists := object["cursor"]
		if !exists {
			return nil, fmt.Errorf("R2 inventory cursor is missing")
		}
		if value == nil || value == "" {
			return result, nil
		}
		next, ok := value.(string)
		if !ok || seen[next] {
			return nil, fmt.Errorf("invalid or repeated R2 inventory cursor")
		}
		seen[next] = true
		cursor = next
	}
}

type BatchItem struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
	Path   string `json:"path"`
}
type metadata struct {
	Key  string `json:"key"`
	Size int64  `json:"size"`
}

func (c *Client) DownloadBatchOnce(ctx context.Context, items []BatchItem) error {
	if len(items) == 0 || len(items) > MaxBatchObjects {
		return fmt.Errorf("R2 batch requires 1 to 32 objects")
	}
	keys := make([]string, len(items))
	expected := make([]metadata, len(items))
	total := int64(0)
	paths := map[string]bool{}
	for i, item := range items {
		if !digest.Valid(item.Digest) || item.Size < 0 || item.Path == "" {
			return fmt.Errorf("invalid R2 batch object")
		}
		total += item.Size
		if item.Size > MaxBatchBytes || total > MaxBatchBytes {
			return fmt.Errorf("R2 batch exceeds 4 MiB")
		}
		abs, err := filepath.Abs(item.Path)
		if err != nil {
			return err
		}
		resolved, err := fileio.Resolve(filepath.Dir(abs), filepath.Base(abs))
		if err != nil {
			return err
		}
		identity := resolved
		if runtime.GOOS == "windows" {
			identity = strings.ToLower(identity)
		}
		if paths[identity] {
			return fmt.Errorf("duplicate R2 batch destination")
		}
		paths[identity] = true
		keys[i] = "objects/sha256/" + item.Digest
		expected[i] = metadata{keys[i], item.Size}
	}
	body, _ := json.Marshal(keys)
	response, err := c.request(ctx, "POST", "batch", bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("R2 batch HTTP %d", response.StatusCode)
	}
	var prefix [4]byte
	if _, err = io.ReadFull(response.Body, prefix[:]); err != nil {
		return &Error{"truncated R2 batch header", true}
	}
	length := binary.BigEndian.Uint32(prefix[:])
	if length == 0 || length > 32768 {
		return fmt.Errorf("invalid R2 batch header")
	}
	header := make([]byte, length)
	if _, err = io.ReadFull(response.Body, header); err != nil {
		return &Error{"truncated R2 batch metadata", true}
	}
	var actual []metadata
	decoder := json.NewDecoder(bytes.NewReader(header))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&actual) != nil || decoder.Decode(new(any)) != io.EOF || !reflect.DeepEqual(expected, actual) {
		return fmt.Errorf("R2 batch differs from verified inventory")
	}
	type pending struct{ name, target string }
	files := []pending{}
	defer func() {
		for _, file := range files {
			os.Remove(file.name)
		}
	}()
	buffer := make([]byte, digest.BufferBytes)
	for _, item := range items {
		temporary, target, err := stage(item.Path)
		if err != nil {
			return err
		}
		files = append(files, pending{temporary.Name(), target})
		hash := sha256.New()
		n, copyErr := io.CopyBuffer(io.MultiWriter(temporary, hash), io.LimitReader(response.Body, item.Size), buffer)
		if copyErr == nil {
			copyErr = temporary.Sync()
		}
		closeErr := temporary.Close()
		if copyErr != nil || n != item.Size {
			return &Error{"truncated R2 batch", true}
		}
		if closeErr != nil {
			return closeErr
		}
		if hex.EncodeToString(hash.Sum(nil)) != item.Digest {
			return fmt.Errorf("R2 batch object checksum mismatch")
		}
	}
	var extra [1]byte
	n, err := io.ReadFull(response.Body, extra[:])
	if n != 0 {
		return fmt.Errorf("unexpected trailing R2 batch bytes")
	}
	if err != io.EOF {
		return &Error{"R2 batch transport failed", true}
	}
	for _, file := range files {
		if err = install(file.name, file.target); err != nil {
			return err
		}
	}
	return nil
}

// Sync uses a bounded queue. Existing remote objects are skipped only after
// their verified inventory size and the local hash agree.
func (c *Client) Sync(ctx context.Context, sources []Source, workers int) (Plan, error) {
	inventory, err := c.Inventory(ctx, "objects/sha256/")
	if err != nil {
		return Plan{}, err
	}
	plan, err := Diff(ctx, sources, inventory, workers)
	if err != nil {
		return plan, err
	}
	workers, err = digest.Workers(workers)
	if err != nil {
		return plan, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan Source)
	var wg sync.WaitGroup
	var first error
	var once sync.Once
	if workers > len(plan.Upload) {
		workers = len(plan.Upload)
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for source := range jobs {
				_, err := c.RequestOnce(ctx, "objects/sha256/"+source.Digest, source.Path, true)
				if err != nil {
					once.Do(func() { first = err; cancel() })
				}
			}
		}()
	}
schedule:
	for _, source := range plan.Upload {
		select {
		case jobs <- source:
		case <-ctx.Done():
			break schedule
		}
	}
	close(jobs)
	wg.Wait()
	if first != nil {
		return plan, first
	}
	if err := ctx.Err(); err != nil {
		return plan, err
	}
	return plan, nil
}
