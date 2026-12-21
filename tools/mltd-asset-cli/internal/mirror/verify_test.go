package mirror

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testAssetVersion = "1077100"
	testSourceCommit = "1111111111111111111111111111111111111111"
	testBuildCommit  = "2222222222222222222222222222222222222222"
)

func TestValidateManifestAcceptsPublishableEntries(t *testing.T) {
	dataA := []byte("payload-a")
	dataB := []byte("payload-b")
	digestA := testDigest(dataA)
	digestB := testDigest(dataB)
	entries := []any{
		testEntry("event/001/a.unity3d", digestA, canonicalObjectPath(digestA), "bundle", "exact", "accepted"),
		testEntry("event/001/b.texture", digestB, legacyObjectPath(digestB), "texture", "verified-compatible", "reused"),
	}
	manifest := testManifest(entries)
	manifest["snapshot_commit"] = nil
	manifest["ci_run_id"] = "1234.2"
	manifest["reuse"] = map[string]any{"scope": "regenerated"}

	problems := ValidateManifest(manifest, testAssetVersion, nil)
	if len(problems) != 0 {
		t.Fatalf("valid manifest problems = %#v", problems)
	}
	if problems == nil {
		t.Fatal("valid manifest returned a nil problems slice")
	}
}

func TestValidateManifestRejectsLocalMalformedState(t *testing.T) {
	baseEntry := testEntry(
		"event/001/a.unity3d",
		strings.Repeat("a", 64),
		legacyObjectPath(strings.Repeat("a", 64)),
		"bundle", "exact", "accepted",
	)

	tests := []struct {
		name      string
		document  any
		expected  string
		requested string
	}{
		{"non-object", []any{}, "manifest must be a JSON object (got list)", testAssetVersion},
		{"kind", map[string]any{"kind": "wrong"}, "kind must be 'mltd-assets-generated-manifest' (got 'wrong')", testAssetVersion},
		{"missing client version", testManifest([]any{baseEntry}), "client_version must be present and explicitly null on the assets axis", testAssetVersion},
		{"non-null client version", testManifest([]any{baseEntry}), "client_version must be null on the assets axis (got '9.0.200')", testAssetVersion},
		{"bad run id", testManifest([]any{baseEntry}), "ci_run_id must be null or '<digits>'/'<digits>.<digits>' (got 'run')", testAssetVersion},
		{"bad status", testManifest([]any{baseEntry}), "build_status must be 'success' (got 'failure')", testAssetVersion},
		{"entries object", testManifest([]any{baseEntry}), "entries must be a list (got dict)", testAssetVersion},
		{"entries empty", testManifest([]any{}), "entries must not be empty", testAssetVersion},
		{"non-object entry", testManifest([]any{"not-an-entry"}), "entries[0]: entry must be a JSON object", testAssetVersion},
		{"bad source commit", testManifest([]any{baseEntry}), "source_commit must be a 40-hex sha", testAssetVersion},
		{"bad snapshot", testManifest([]any{baseEntry}), "snapshot_commit must be a 40-hex sha", testAssetVersion},
		{"traversal", testManifest([]any{testEntry("../secret", strings.Repeat("a", 64), legacyObjectPath(strings.Repeat("a", 64)), "bundle", "exact", "accepted")}), "contains '..' (path traversal)", testAssetVersion},
		{"absolute", testManifest([]any{testEntry("/secret", strings.Repeat("a", 64), legacyObjectPath(strings.Repeat("a", 64)), "bundle", "exact", "accepted")}), "must be relative to the asset root", testAssetVersion},
		{"drive path", testManifest([]any{testEntry("C:/secret", strings.Repeat("a", 64), legacyObjectPath(strings.Repeat("a", 64)), "bundle", "exact", "accepted")}), "must be relative to the asset root", testAssetVersion},
		{"empty segment", testManifest([]any{testEntry("event/a/", strings.Repeat("a", 64), legacyObjectPath(strings.Repeat("a", 64)), "bundle", "exact", "accepted")}), "has empty or '.' segments", testAssetVersion},
		{"nul", testManifest([]any{testEntry("event/\x00/a", strings.Repeat("a", 64), legacyObjectPath(strings.Repeat("a", 64)), "bundle", "exact", "accepted")}), "contains a NUL byte", testAssetVersion},
		{"resource kind", testManifest([]any{testEntry("a", strings.Repeat("a", 64), legacyObjectPath(strings.Repeat("a", 64)), "video", "exact", "accepted")}), "resource_kind='video' is not one of", testAssetVersion},
		{"reuse status", testManifest([]any{testEntry("a", strings.Repeat("a", 64), legacyObjectPath(strings.Repeat("a", 64)), "bundle", "suggested", "accepted")}), "reuse_status='suggested' is not publishable", testAssetVersion},
		{"translation status", testManifest([]any{testEntry("a", strings.Repeat("a", 64), legacyObjectPath(strings.Repeat("a", 64)), "bundle", "exact", "pending")}), "translation_status='pending' is not publishable", testAssetVersion},
		{"invalid digest", testManifest([]any{testEntry("a", "bad", "objects/sha256/bad", "bundle", "exact", "accepted")}), "artifact_sha256 must be a 64-hex sha256 (got 'bad')", testAssetVersion},
		{"invalid object path", testManifest([]any{testEntry("a", strings.Repeat("a", 64), "objects/sha256/zz/deadbeef", "bundle", "exact", "accepted")}), "is not the canonical content-addressed path", testAssetVersion},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			switch test.name {
			case "missing client version":
				delete(test.document.(map[string]any), "client_version")
			case "non-null client version":
				test.document.(map[string]any)["client_version"] = "9.0.200"
			case "bad run id":
				test.document.(map[string]any)["ci_run_id"] = "run"
			case "bad status":
				test.document.(map[string]any)["build_status"] = "failure"
			case "entries object":
				test.document.(map[string]any)["entries"] = map[string]any{}
			case "bad source commit":
				test.document.(map[string]any)["source_commit"] = "bad"
			case "bad snapshot":
				test.document.(map[string]any)["snapshot_commit"] = "bad"
			}
			problems := ValidateManifest(test.document, test.requested, nil)
			if !containsProblem(problems, test.expected) {
				t.Fatalf("problems = %#v, want substring %q", problems, test.expected)
			}
		})
	}
}

func TestValidateManifestRejectsDuplicatePathAndCombinedVersion(t *testing.T) {
	digestA := strings.Repeat("a", 64)
	digestB := strings.Repeat("b", 64)
	entries := []any{
		testEntry("same/path", digestA, legacyObjectPath(digestA), "bundle", "exact", "accepted"),
		testEntry("same/path", digestB, legacyObjectPath(digestB), "bundle", "exact", "accepted"),
	}
	manifest := testManifest(entries)
	manifest["asset_version"] = "9.0.200+1077100"
	problems := ValidateManifest(manifest, "9.0.200+1077100", nil)
	if !containsProblem(problems, "logical_path 'same/path' duplicates entries[0]") {
		t.Fatalf("duplicate path missing from %#v", problems)
	}
	if !containsProblem(problems, "contains '+'") {
		t.Fatalf("combined version marker missing from %#v", problems)
	}
}

func TestValidateManifestSnapshotAgainstExpectedHead(t *testing.T) {
	artifactDigest := strings.Repeat("a", 64)
	manifest := testManifest([]any{
		testEntry("event/001/a", artifactDigest, legacyObjectPath(artifactDigest), "bundle", "exact", "accepted"),
	})
	manifest["snapshot_commit"] = testSourceCommit

	problems := ValidateManifest(manifest, testAssetVersion, nil)
	if containsProblem(problems, "snapshot_commit") {
		t.Fatalf("null expected head reject snapshot: %#v", problems)
	}

	expected := testSourceCommit
	problems = ValidateManifest(manifest, testAssetVersion, &expected)
	if len(problems) != 0 {
		t.Fatalf("matching expected head problems = %#v", problems)
	}

	otherHead := testBuildCommit
	problems = ValidateManifest(manifest, testAssetVersion, &otherHead)
	if !containsProblem(problems,
		"snapshot_commit='1111111111111111111111111111111111111111' disagrees with the pinned commit "+
			"'2222222222222222222222222222222222222222'") {
		t.Fatalf("mismatched expected head problems = %#v", problems)
	}

	manifest["snapshot_commit"] = "not-a-sha"
	problems = ValidateManifest(manifest, testAssetVersion, &expected)
	if !containsProblem(problems, "snapshot_commit must be a 40-hex sha (got 'not-a-sha')") {
		t.Fatalf("malformed snapshot problems = %#v", problems)
	}
}

func TestParseChecksumsPermissiveAndLastWins(t *testing.T) {
	digestA := strings.Repeat("a", 64)
	digestB := strings.Repeat("b", 64)
	text := strings.Join([]string{
		"# comment",
		"",
		"garbage",
		strings.ToUpper(digestA) + " *objects/sha256/aa/" + digestA,
		digestB + "  path with spaces",
		digestA + "  objects/sha256/aa/" + digestA,
		digestB + "\tobjects/not-split-on-tab",
		"nothex  ignored",
	}, "\r\n")
	checksums := ParseChecksums(text)
	if got := checksums["objects/sha256/aa/"+digestA]; got != digestA {
		t.Fatalf("binary marker/last wins digest = %q", got)
	}
	if got := checksums["path with spaces"]; got != digestB {
		t.Fatalf("path with spaces digest = %q", got)
	}
	if _, exists := checksums["objects/not-split-on-tab"]; exists {
		t.Fatal("tab-separated line should be ignored like Python partition(' ')")
	}
	if len(checksums) != 2 {
		t.Fatalf("checksums = %#v", checksums)
	}
}

func TestVerifyObjectsFlatAndLegacyWithDuplicateReferences(t *testing.T) {
	root := t.TempDir()
	flatData := []byte("flat-data")
	flatDigest := testDigest(flatData)
	legacyData := []byte("legacy-data")
	legacyDigest := testDigest(legacyData)
	writeTestFile(t, filepath.Join(root, "objects", "sha256", flatDigest), flatData)
	writeTestFile(t, filepath.Join(root, "objects", "sha256", legacyDigest[:2], legacyDigest), legacyData)

	entries := []any{
		testEntry("event/001/a", flatDigest, legacyObjectPath(flatDigest), "bundle", "exact", "accepted"),
		testEntry("event/001/a-copy", flatDigest, legacyObjectPath(flatDigest), "bundle", "exact", "accepted"),
		testEntry("event/001/legacy", legacyDigest, canonicalObjectPath(legacyDigest), "bundle", "exact", "accepted"),
	}
	manifest := testManifest(entries)
	checksums := testChecksums(entries)
	report, err := VerifyObjects(manifest, root, checksums)
	if err != nil {
		t.Fatal(err)
	}
	if !report.OK || report.Checked != 3 {
		t.Fatalf("report = %#v", report)
	}
	assertEmptyReportLists(t, report)
}

func TestVerifyObjectsMissingCorruptChecksumAndDuplicateCounts(t *testing.T) {
	root := t.TempDir()
	corruptDigest := testDigest([]byte("expected-corrupt"))
	writeTestFile(t, filepath.Join(root, "objects", "sha256", corruptDigest), []byte("corrupt"))
	missingDigest := testDigest([]byte("missing"))
	checksumDigest := testDigest([]byte("checksum-value"))
	writeTestFile(t, filepath.Join(root, "objects", "sha256", checksumDigest), []byte("checksum-value"))

	corrupt := testEntry("event/corrupt", corruptDigest, legacyObjectPath(corruptDigest), "bundle", "exact", "accepted")
	corruptDuplicate := testEntry("event/corrupt-copy", corruptDigest, legacyObjectPath(corruptDigest), "bundle", "exact", "accepted")
	missing := testEntry("event/missing", missingDigest, legacyObjectPath(missingDigest), "bundle", "exact", "accepted")
	checksum := testEntry("event/checksum", checksumDigest, legacyObjectPath(checksumDigest), "bundle", "exact", "accepted")
	entries := []any{corrupt, corruptDuplicate, missing, checksum}

	other := strings.Repeat("f", 64)
	checksums := testDigest([]byte("unrelated-shard-path")) + "  " + "objects/sha256/00/" + checksumDigest + "\n" +
		other + "  " + legacyObjectPath(checksumDigest) + "\n"
	report, err := VerifyObjects(testManifest(entries), root, checksums)
	if err != nil {
		t.Fatal(err)
	}
	if report.OK {
		t.Fatalf("verification unexpectedly passed: %#v", report)
	}
	if report.Checked != 3 {
		t.Fatalf("checked = %d, want 3", report.Checked)
	}
	if len(report.Mismatched) != 2 {
		t.Fatalf("mismatched = %#v", report.Mismatched)
	}
	if report.Mismatched[0].LogicalPath != "event/corrupt" ||
		report.Mismatched[1].LogicalPath != "event/corrupt-copy" ||
		report.Mismatched[0].Actual != testDigest([]byte("corrupt")) {
		t.Fatalf("duplicate mismatch records = %#v", report.Mismatched)
	}
	if len(report.Missing) != 1 || report.Missing[0] != "event/missing" {
		t.Fatalf("missing = %#v", report.Missing)
	}
	if len(report.ChecksumMismatches) != 4 {
		t.Fatalf("checksum mismatches = %#v", report.ChecksumMismatches)
	}
	if report.ChecksumMismatches[0].ChecksumsTXT != nil {
		t.Fatalf("missing checksum should marshal null, got %#v", report.ChecksumMismatches[0])
	}
	if report.ChecksumMismatches[3].ChecksumsTXT == nil || *report.ChecksumMismatches[3].ChecksumsTXT != other {
		t.Fatalf("listed checksum mismatch = %#v", report.ChecksumMismatches[3])
	}
}

func TestVerifyObjectsFlatCorruptionDoesNotFallBackToLegacy(t *testing.T) {
	root := t.TempDir()
	data := []byte("correct")
	artifactDigest := testDigest(data)
	writeTestFile(t, filepath.Join(root, "objects", "sha256", artifactDigest), []byte("wrong-flat"))
	writeTestFile(t, filepath.Join(root, "objects", "sha256", artifactDigest[:2], artifactDigest), data)
	entry := testEntry("event/001/a", artifactDigest, canonicalObjectPath(artifactDigest), "bundle", "exact", "accepted")

	report, err := VerifyObjects(testManifest([]any{entry}), root, testChecksums([]any{entry}))
	if err != nil {
		t.Fatal(err)
	}
	if report.OK || len(report.Mismatched) != 1 {
		t.Fatalf("flat corruption report = %#v", report)
	}
	if report.Mismatched[0].Actual != testDigest([]byte("wrong-flat")) {
		t.Fatalf("actual = %q", report.Mismatched[0].Actual)
	}
}

func TestVerifyObjectsMalformedAndEmptyChecksums(t *testing.T) {
	report, err := VerifyObjects([]any{}, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if report.OK || !containsProblem(report.Problems, "manifest has no entries list") {
		t.Fatalf("manifest report = %#v", report)
	}
	assertNonNilReportLists(t, report)

	root := t.TempDir()
	data := []byte("payload")
	artifactDigest := testDigest(data)
	writeTestFile(t, filepath.Join(root, "objects", "sha256", artifactDigest), data)
	entry := testEntry("event/a", artifactDigest, legacyObjectPath(artifactDigest), "bundle", "exact", "accepted")
	report, err = VerifyObjects(testManifest([]any{entry}), root, "")
	if err != nil {
		t.Fatal(err)
	}
	if report.OK || report.Checked != 1 || !containsProblem(report.Problems, "checksums.txt is missing or empty") {
		t.Fatalf("empty checksum report = %#v", report)
	}
}

func TestVerifyObjectsRejectsUnsafePoolPath(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "objects")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	artifactDigest := testDigest([]byte("payload"))
	entry := testEntry("event/a", artifactDigest, legacyObjectPath(artifactDigest), "bundle", "exact", "accepted")
	if _, err := VerifyObjects(testManifest([]any{entry}), root, testChecksums([]any{entry})); err == nil {
		t.Fatal("symlinked object root was accepted")
	}
}

func TestReportJSONStableAndUsesEmptyArrays(t *testing.T) {
	raw, err := json.Marshal(newReport())
	if err != nil {
		t.Fatal(err)
	}
	const expected = `{"ok":true,"checked":0,"missing":[],"mismatched":[],"checksum_mismatches":[],"unlisted_objects":[],"problems":[]}`
	if string(raw) != expected {
		t.Fatalf("report JSON = %s", raw)
	}
}

func testManifest(entries []any) map[string]any {
	return map[string]any{
		"schema_version":        1,
		"kind":                  manifestKind,
		"asset_version":         testAssetVersion,
		"client_version":        nil,
		"source_client_version": "9.0.200",
		"source_commit":         testSourceCommit,
		"generated_commit":      testBuildCommit,
		"ci_run_id":             nil,
		"build_status":          "success",
		"entries":               entries,
	}
}

func testEntry(logicalPath, artifactDigest, objectPath, resourceKind, reuseStatus, translationStatus string) map[string]any {
	return map[string]any{
		"logical_path":       logicalPath,
		"artifact_sha256":    artifactDigest,
		"object_path":        objectPath,
		"resource_kind":      resourceKind,
		"reuse_status":       reuseStatus,
		"translation_status": translationStatus,
	}
}

func testChecksums(entries []any) string {
	var builder strings.Builder
	for _, raw := range entries {
		entry, _ := asObject(raw)
		builder.WriteString(entry["artifact_sha256"].(string))
		builder.WriteString("  ")
		builder.WriteString(entry["object_path"].(string))
		builder.WriteByte('\n')
	}
	return builder.String()
}

func testDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func containsProblem(problems []string, substring string) bool {
	for _, problem := range problems {
		if strings.Contains(problem, substring) {
			return true
		}
	}
	return false
}

func assertEmptyReportLists(t *testing.T, report Report) {
	t.Helper()
	if len(report.Missing) != 0 || len(report.Mismatched) != 0 ||
		len(report.ChecksumMismatches) != 0 || len(report.UnlistedObjects) != 0 || len(report.Problems) != 0 {
		t.Fatalf("expected empty result lists: %#v", report)
	}
	assertNonNilReportLists(t, report)
}

func assertNonNilReportLists(t *testing.T, report Report) {
	t.Helper()
	if report.Missing == nil || report.Mismatched == nil || report.ChecksumMismatches == nil ||
		report.UnlistedObjects == nil || report.Problems == nil {
		t.Fatalf("result lists must be non-nil: %#v", report)
	}
}
