package pack

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

type sourceFixture struct {
	Source Source
	Body   []byte
}

func writeFixture(t *testing.T, root, name string, body []byte) sourceFixture {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	return sourceFixture{
		Source: Source{
			Digest: hex.EncodeToString(sum[:]),
			Path:   path,
			Size:   int64(len(body)),
		},
		Body: append([]byte(nil), body...),
	}
}

func assertEmptyResult(t *testing.T, result Result) {
	t.Helper()
	if result.PackedObjects == nil || len(result.PackedObjects) != 0 {
		t.Fatalf("packed_objects must be a non-nil empty map, got %#v", result.PackedObjects)
	}
	if result.PackSizes == nil || len(result.PackSizes) != 0 {
		t.Fatalf("pack_sizes must be a non-nil empty map, got %#v", result.PackSizes)
	}
	if result.files == nil || len(result.files) != 0 {
		t.Fatalf("internal files must be a non-nil empty map, got %#v", result.files)
	}
}

type expectedPack struct {
	members []sourceFixture
	size    int64
	digest  string
}

func expectedPacks(fixtures []sourceFixture, limits Limits) []expectedPack {
	buckets := limits.Buckets
	if buckets == 0 {
		buckets = defaultBuckets
	}
	sorted := append([]sourceFixture(nil), fixtures...)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Source.Digest < sorted[j].Source.Digest
	})
	grouped := make([][]sourceFixture, buckets)
	for _, fixture := range sorted {
		if fixture.Source.Size <= 0 || fixture.Source.Size > limits.MaxMemberBytes {
			continue
		}
		bucket, err := bucketIndex(fixture.Source.Digest, buckets)
		if err != nil {
			panic(err)
		}
		grouped[bucket] = append(grouped[bucket], fixture)
	}
	packs := make([]expectedPack, 0)
	var current expectedPack
	flush := func() {
		if len(current.members) == 0 {
			return
		}
		sum := sha256.Sum256(currentBody(current.members))
		current.digest = hex.EncodeToString(sum[:])
		packs = append(packs, current)
		current = expectedPack{}
	}
	for _, group := range grouped {
		for _, fixture := range group {
			if current.size > 0 && current.size+fixture.Source.Size > limits.TargetBytes {
				flush()
			}
			current.members = append(current.members, fixture)
			current.size += fixture.Source.Size
		}
		flush()
	}
	return packs
}

func currentBody(members []sourceFixture) []byte {
	var result []byte
	for _, member := range members {
		result = append(result, member.Body...)
	}
	return result
}

func TestBuildEligibilityBoundaryAndJSONShape(t *testing.T) {
	root := t.TempDir()
	limits := DefaultLimits()
	limits.Buckets = 1
	maximum := writeFixture(t, root, "maximum.bin", bytes.Repeat([]byte{0x5a}, int(limits.MaxMemberBytes)))
	small := writeFixture(t, root, "small.bin", []byte("tail"))
	zero := writeFixture(t, root, "zero.bin", nil)
	oversized := writeFixture(t, root, "oversized.bin", bytes.Repeat([]byte{0x6b}, int(limits.MaxMemberBytes)+1))

	outDir := filepath.Join(root, "packs")
	result, err := Build(
		[]Source{zero.Source, oversized.Source, small.Source, maximum.Source},
		outDir,
		limits,
	)
	if err != nil {
		t.Fatal(err)
	}
	fixtures := []sourceFixture{maximum, small}
	expected := expectedPacks(fixtures, limits)
	if len(expected) != 1 {
		t.Fatalf("test expected one pack, got %d", len(expected))
	}
	if len(result.PackedObjects) != 2 || len(result.PackSizes) != 1 {
		t.Fatalf("unexpected packed result: members=%d packs=%d", len(result.PackedObjects), len(result.PackSizes))
	}
	if _, packed := result.PackedObjects[zero.Source.Digest]; packed {
		t.Fatal("zero-byte source must not be packed")
	}
	if _, packed := result.PackedObjects[oversized.Source.Digest]; packed {
		t.Fatal("oversized source must not be packed")
	}

	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 2 {
		t.Fatalf("Result JSON exposed internal fields: %s", raw)
	}
	if _, ok := fields["packed_objects"]; !ok {
		t.Fatalf("missing packed_objects: %s", raw)
	}
	if _, ok := fields["pack_sizes"]; !ok {
		t.Fatalf("missing pack_sizes: %s", raw)
	}
	var pins map[string][]json.RawMessage
	if err := json.Unmarshal(fields["packed_objects"], &pins); err != nil {
		t.Fatal(err)
	}
	for original, pinJSON := range pins {
		if len(pinJSON) != 2 {
			t.Fatalf("pin for %s is not a two-element array: %s", original, pinJSON)
		}
		var packDigest string
		if err := json.Unmarshal(pinJSON[0], &packDigest); err != nil {
			t.Fatal(err)
		}
		var offset int64
		if err := json.Unmarshal(pinJSON[1], &offset); err != nil {
			t.Fatal(err)
		}
		if len(packDigest) != 64 || offset < 0 {
			t.Fatalf("invalid JSON pin for %s: %s", original, pinJSON)
		}
	}

	singleOut := filepath.Join(root, "single-pack-output")
	single, err := Build([]Source{zero.Source, small.Source}, singleOut, limits)
	if err != nil {
		t.Fatal(err)
	}
	assertEmptyResult(t, single)
	if _, err := os.Stat(singleOut); !os.IsNotExist(err) {
		t.Fatalf("fewer than two eligible sources must not create output: %v", err)
	}
}

func TestBuildGreedyOrderSplitOffsetsAndDedup(t *testing.T) {
	root := t.TempDir()
	fixtures := []sourceFixture{
		writeFixture(t, root, "three-a.bin", []byte("aaa")),
		writeFixture(t, root, "three-b.bin", []byte("ccc")),
		writeFixture(t, root, "three-c.bin", []byte("ddd")),
	}
	limits := Limits{MaxMemberBytes: 4, TargetBytes: 8, Buckets: 1}
	expected := expectedPacks(fixtures, limits)
	if len(expected) != 2 || len(expected[1].members) != 1 {
		t.Fatalf("test fixture must split and retain the final singleton, got %#v", expected)
	}

	input := []Source{
		fixtures[2].Source,
		fixtures[0].Source,
		fixtures[1].Source,
		fixtures[0].Source,
	}
	outDir := filepath.Join(root, "packs")
	result, err := Build(input, outDir, limits)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.PackedObjects) != len(fixtures) {
		t.Fatalf("duplicate digest must be packed once: got %d, want %d", len(result.PackedObjects), len(fixtures))
	}
	if len(result.PackSizes) != len(expected) {
		t.Fatalf("pack count: got %d, want %d", len(result.PackSizes), len(expected))
	}

	for _, expectedPack := range expected {
		packPath := filepath.Join(outDir, expectedPack.digest)
		packed, err := os.ReadFile(packPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(packed) != int(expectedPack.size) || result.PackSizes[expectedPack.digest] != expectedPack.size {
			t.Fatalf("pack size mismatch for %s", expectedPack.digest)
		}
		if int64(len(packed)) > limits.TargetBytes {
			t.Fatalf("pack %s exceeds target: %d", expectedPack.digest, len(packed))
		}
		var offset int64
		for _, member := range expectedPack.members {
			pin := result.PackedObjects[member.Source.Digest]
			if pin[0] != expectedPack.digest || pin[1] != offset {
				t.Fatalf("pin for %s: got %#v, want [%s %d]", member.Source.Digest, pin, expectedPack.digest, offset)
			}
			if !bytes.Equal(packed[offset:offset+member.Source.Size], member.Body) {
				t.Fatalf("packed bytes mismatch for %s at offset %d", member.Source.Digest, offset)
			}
			offset += member.Source.Size
		}
		if offset != expectedPack.size {
			t.Fatalf("member offsets cover %d bytes, pack has %d", offset, expectedPack.size)
		}
	}

	for _, fixture := range fixtures {
		actual, err := os.ReadFile(fixture.Source.Path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(actual, fixture.Body) {
			t.Fatalf("source object was modified: %s", fixture.Source.Path)
		}
	}
}

func TestBuildRejectsConflictingDuplicates(t *testing.T) {
	root := t.TempDir()
	first := writeFixture(t, root, "first.bin", []byte("same"))
	conflict := first.Source
	conflict.Size--
	outDir := filepath.Join(root, "packs")

	result, err := Build([]Source{first.Source, conflict}, outDir, Limits{MaxMemberBytes: 8, TargetBytes: 16})
	if err == nil {
		t.Fatal("conflicting duplicate was accepted")
	}
	assertEmptyResult(t, result)
	if _, err := os.Stat(outDir); !os.IsNotExist(err) {
		t.Fatalf("conflicting input must not create output: %v", err)
	}
}

func TestBuildRejectsTamperedSourceBeforePublication(t *testing.T) {
	root := t.TempDir()
	first := writeFixture(t, root, "first.bin", []byte("first"))
	second := writeFixture(t, root, "second.bin", []byte("second"))
	if err := os.WriteFile(first.Source.Path, []byte("xxxxx"), 0o644); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(root, "packs")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}

	result, err := Build([]Source{second.Source, first.Source}, outDir, Limits{MaxMemberBytes: 8, TargetBytes: 16})
	if err == nil {
		t.Fatal("changed source was accepted")
	}
	assertEmptyResult(t, result)
	entries, readErr := os.ReadDir(outDir)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("tampered source published packs: %v", entries)
	}
}

func TestBuildLeavesVerifiedDestinationUnchanged(t *testing.T) {
	root := t.TempDir()
	first := writeFixture(t, root, "first.bin", []byte("first"))
	second := writeFixture(t, root, "second.bin", []byte("second"))
	outDir := filepath.Join(root, "packs")
	limits := Limits{MaxMemberBytes: 8, TargetBytes: 16, Buckets: 1}
	firstResult, err := Build([]Source{first.Source, second.Source}, outDir, limits)
	if err != nil {
		t.Fatal(err)
	}
	if len(firstResult.PackSizes) != 1 {
		t.Fatalf("expected one pack, got %d", len(firstResult.PackSizes))
	}

	filesBefore, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(filesBefore) != 1 {
		t.Fatalf("unexpected output entries: %d", len(filesBefore))
	}
	packPath := filepath.Join(outDir, filesBefore[0].Name())
	bodyBefore, err := os.ReadFile(packPath)
	if err != nil {
		t.Fatal(err)
	}
	oldTime := time.Unix(1_000_000_000, 0)
	if err := os.Chtimes(packPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	secondResult, err := Build([]Source{second.Source, first.Source}, outDir, limits)
	if err != nil {
		t.Fatal(err)
	}
	if secondResult.PackSizes[filesBefore[0].Name()] != int64(len(bodyBefore)) {
		t.Fatal("rebuild lost the existing pack mapping")
	}
	filesAfter, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(filesAfter) != 1 || filesAfter[0].Name() != filesBefore[0].Name() {
		t.Fatalf("rebuild changed destination entries: before=%v after=%v", filesBefore, filesAfter)
	}
	bodyAfter, err := os.ReadFile(packPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bodyBefore, bodyAfter) {
		t.Fatal("verified immutable pack was overwritten")
	}
	info, err := os.Stat(packPath)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(oldTime) {
		t.Fatalf("verified immutable pack timestamp changed: got %s, want %s", info.ModTime(), oldTime)
	}
}

func TestBuildRejectsUnsafeLimits(t *testing.T) {
	root := t.TempDir()
	first := writeFixture(t, root, "first.bin", []byte("a"))
	second := writeFixture(t, root, "second.bin", []byte("b"))
	tests := []struct {
		name   string
		limits Limits
	}{
		{name: "zero member", limits: Limits{MaxMemberBytes: 0, TargetBytes: 16}},
		{name: "zero target", limits: Limits{MaxMemberBytes: 4, TargetBytes: 0}},
		{name: "member above target", limits: Limits{MaxMemberBytes: 16, TargetBytes: 8}},
		{name: "member above hard maximum", limits: Limits{MaxMemberBytes: defaultMaxMemberBytes + 1, TargetBytes: defaultTargetBytes}},
		{name: "target above hard maximum", limits: Limits{MaxMemberBytes: 4, TargetBytes: defaultTargetBytes + 1}},
		{name: "negative buckets", limits: Limits{MaxMemberBytes: 4, TargetBytes: 16, Buckets: -1}},
		{name: "buckets above hard maximum", limits: Limits{MaxMemberBytes: 4, TargetBytes: 16, Buckets: maxBuckets + 1}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			outDir := filepath.Join(root, "out-"+test.name)
			result, err := Build([]Source{first.Source, second.Source}, outDir, test.limits)
			if err == nil {
				t.Fatal("unsafe limits were accepted")
			}
			assertEmptyResult(t, result)
			if _, statErr := os.Stat(outDir); !os.IsNotExist(statErr) {
				t.Fatalf("invalid limits created output: %v", statErr)
			}
		})
	}
}

func TestBuildBucketIsolationPreventsRippleInvalidation(t *testing.T) {
	root := t.TempDir()
	base := make([]Source, 0, 24)
	for i := 0; i < 24; i++ {
		f := writeFixture(t, root, fmt.Sprintf("base-%02d.bin", i), []byte(fmt.Sprintf("item-payload-%02d", i)))
		base = append(base, f.Source)
	}
	limits := Limits{MaxMemberBytes: 64, TargetBytes: 256, Buckets: 8}
	first, err := Build(base, filepath.Join(root, "packs-1"), limits)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.PackSizes) < 4 {
		t.Fatalf("expected fixtures to span multiple buckets, got %d packs", len(first.PackSizes))
	}

	extra := writeFixture(t, root, "extra.bin", []byte("single-added-object"))
	targetBucket, err := bucketIndex(extra.Source.Digest, limits.Buckets)
	if err != nil {
		t.Fatal(err)
	}
	updated := append(append([]Source(nil), base...), extra.Source)
	second, err := Build(updated, filepath.Join(root, "packs-2"), limits)
	if err != nil {
		t.Fatal(err)
	}

	changedPacks := 0
	for packDigest := range first.PackSizes {
		if _, kept := second.PackSizes[packDigest]; !kept {
			changedPacks++
		}
	}
	if changedPacks > 1 {
		t.Fatalf("adding 1 object invalidated %d existing packs (expected <= 1)", changedPacks)
	}
	for _, src := range base {
		b, err := bucketIndex(src.Digest, limits.Buckets)
		if err != nil {
			t.Fatal(err)
		}
		if b == targetBucket {
			continue
		}
		if first.PackedObjects[src.Digest] != second.PackedObjects[src.Digest] {
			t.Fatalf("untouched bucket %d changed pin for %s: %v -> %v",
				b, src.Digest, first.PackedObjects[src.Digest], second.PackedObjects[src.Digest])
		}
	}
}
