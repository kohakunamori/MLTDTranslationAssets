package r2

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestStreamingSyncDedupeAndBatch(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}
	puts := 0
	mode := "valid"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Error("missing credential")
			w.WriteHeader(401)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		key := strings.TrimPrefix(r.URL.Path, "/")
		if key == "inventory" {
			items := []any{}
			for k, b := range objects {
				items = append(items, map[string]any{"key": k, "size": len(b), "sha256": strings.TrimPrefix(k, "objects/sha256/")})
			}
			json.NewEncoder(w).Encode(map[string]any{"objects": items, "cursor": nil})
			return
		}
		if key == "batch" {
			var keys []string
			json.NewDecoder(r.Body).Decode(&keys)
			header := []metadata{}
			for _, k := range keys {
				header = append(header, metadata{k, int64(len(objects[k]))})
			}
			if mode == "header" {
				header[0].Size++
			}
			body, _ := json.Marshal(header)
			var prefix [4]byte
			binary.BigEndian.PutUint32(prefix[:], uint32(len(body)))
			w.Write(prefix[:])
			w.Write(body)
			for _, k := range keys {
				b := objects[k]
				if mode == "corrupt" {
					b = append([]byte(nil), b...)
					b[0] ^= 1
				}
				if mode == "truncated" {
					b = b[:len(b)-1]
				}
				w.Write(b)
			}
			if mode == "trailing" {
				w.Write([]byte("extra"))
			}
			return
		}
		if r.Method == "PUT" {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			if r.ContentLength != int64(len(b)) {
				t.Error("upload not sized")
			}
			hash := fmt.Sprintf("%x", sha256.Sum256(b))
			objects[key] = b
			puts++
			json.NewEncoder(w).Encode(map[string]any{"sha256": hash, "size": len(b)})
			return
		}
		w.Write(objects[key])
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "fixture-token")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	root := t.TempDir()
	sources := []Source{}
	for i := 0; i < 4; i++ {
		body := bytes.Repeat([]byte{byte(i + 1)}, 10000+i)
		p := filepath.Join(root, fmt.Sprint(i))
		os.WriteFile(p, body, 0600)
		sources = append(sources, Source{fmt.Sprintf("%x", sha256.Sum256(body)), p, int64(len(body))})
	}
	plan, err := client.Sync(context.Background(), sources, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Upload) != 4 || puts != 4 {
		t.Fatal(plan, puts)
	}
	plan, err = client.Sync(context.Background(), sources, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Skipped) != 4 || puts != 4 {
		t.Fatal("duplicate upload", plan, puts)
	}
	items := []BatchItem{}
	out := t.TempDir()
	for i, source := range sources {
		items = append(items, BatchItem{source.Digest, source.Size, filepath.Join(out, fmt.Sprint(i))})
	}
	if err := client.DownloadBatchOnce(context.Background(), items); err != nil {
		t.Fatal(err)
	}
	for i, item := range items {
		a, _ := os.ReadFile(item.Path)
		b, _ := os.ReadFile(sources[i].Path)
		if !bytes.Equal(a, b) {
			t.Fatal("wrong restored bytes")
		}
	}
	for _, failure := range []string{"header", "corrupt", "truncated", "trailing"} {
		mu.Lock()
		mode = failure
		mu.Unlock()
		for _, item := range items {
			os.WriteFile(item.Path, []byte("previous"), 0600)
		}
		if err := client.DownloadBatchOnce(context.Background(), items); err == nil {
			t.Fatalf("accepted %s", failure)
		}
		for _, item := range items {
			b, _ := os.ReadFile(item.Path)
			if string(b) != "previous" {
				t.Fatalf("%s replaced prior file", failure)
			}
		}
	}
}

func TestProtocolLimitsRedirectsAndPrivacy(t *testing.T) {
	secret := "private-fixture-token"
	hits := 0
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL, 302) }))
	defer server.Close()
	client, err := NewClient(server.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, err = client.Inventory(context.Background(), "objects/sha256/")
	if err == nil || strings.Contains(err.Error(), secret) || hits != 0 {
		t.Fatal("redirect/privacy", err, hits)
	}
	if _, err = NewClient("http://example.invalid", secret); err == nil {
		t.Fatal("plain remote HTTP accepted")
	}
	credentialURL, _ := url.Parse("https://example.invalid")
	credentialURL.User = url.User("fixture-user")
	if _, err = NewClient(credentialURL.String(), secret); err == nil {
		t.Fatal("URL credentials accepted")
	}
	if err = client.DownloadBatchOnce(context.Background(), []BatchItem{{strings.Repeat("a", 64), MaxBatchBytes + 1, "output"}}); err == nil {
		t.Fatal("oversized batch accepted")
	}
	if _, err = client.RequestOnce(context.Background(), "../delete", "output", true); err == nil {
		t.Fatal("unsafe key accepted")
	}
}

func TestInventoryCursorAndTypeValidation(t *testing.T) {
	for _, payload := range []string{
		`{"objects":[{"key":"` + "objects/sha256/" + `short","sha256":"bad","size":2}],"cursor":null}`,
		`{"objects":[{"key":"objects/sha256/` + strings.Repeat("a", 64) + `","sha256":"` + strings.Repeat("a", 64) + `","size":true}],"cursor":null}`,
		`{"objects":[],"cursor":"repeated"}`,
		`{"objects":[]}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, payload) }))
		client, _ := NewClient(server.URL, "fixture-token")
		if _, err := client.Inventory(context.Background(), "objects/sha256/"); err == nil {
			t.Fatal("invalid inventory accepted", payload)
		}
		client.Close()
		server.Close()
	}
}

func TestPruneIsOnlyAPreservingPlan(t *testing.T) {
	keyA, keyB := "objects/sha256/"+strings.Repeat("a", 64), "packs/sha256/"+strings.Repeat("b", 64)
	plan, err := Prune([]string{"101", "100"}, []string{keyA}, map[string]int64{keyA: 10, keyB: 20})
	if err != nil || plan.Report.Applied || plan.Report.DeleteObjects != 1 || plan.Report.DeleteBytes != 20 || len(plan.RemoveKeys) != 1 || plan.RemoveKeys[0] != keyB {
		t.Fatal(plan, err)
	}
	if _, err := Prune([]string{"../escape"}, nil, map[string]int64{}); err == nil {
		t.Fatal("unsafe version accepted")
	}
	if _, err := Prune([]string{"100"}, []string{keyA}, map[string]int64{}); err == nil {
		t.Fatal("missing live object accepted")
	}
	if _, err := Prune([]string{"100"}, nil, map[string]int64{keyA: -1}); err == nil {
		t.Fatal("negative size accepted")
	}
	if _, err := Prune([]string{"100"}, nil, map[string]int64{keyA: math.MaxInt64, keyB: 1}); err == nil {
		t.Fatal("overflowed delete size accepted")
	}
}

func TestBatchRequiresExactSuccessStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "fixture-token")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	target := filepath.Join(t.TempDir(), "never-created")
	if err := client.DownloadBatchOnce(context.Background(), []BatchItem{{strings.Repeat("a", 64), 1, target}}); err == nil {
		t.Fatal("batch accepted HTTP 201")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("invalid response wrote target")
	}
}

func TestBatchRejectsAliasedDestinationsBeforeNetwork(t *testing.T) {
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer server.Close()
	client, err := NewClient(server.URL, "fixture-token")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	root := t.TempDir()
	real, alias := filepath.Join(root, "real"), filepath.Join(root, "alias")
	if err := os.Mkdir(real, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal("fixture symlink unavailable", err)
	}
	items := []BatchItem{{strings.Repeat("a", 64), 1, filepath.Join(real, "out")}, {strings.Repeat("b", 64), 1, filepath.Join(alias, "out")}}
	if err := client.DownloadBatchOnce(context.Background(), items); err == nil {
		t.Fatal("aliased destinations accepted")
	}
	if hits != 0 {
		t.Fatal("alias validation contacted network")
	}
	if _, err := os.Stat(filepath.Join(real, "out")); !os.IsNotExist(err) {
		t.Fatal("aliased target written")
	}
}
