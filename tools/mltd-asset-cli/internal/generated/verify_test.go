package generated

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const verifyTestVersion = "1077100"

func TestVerifyLegitimateRelease(t *testing.T) {
	root, objectDigest := makeVerifiedRelease(t, verifyTestVersion, func(manifest map[string]any) {
		manifest["producer_extension"] = map[string]any{"future": true}
		firstEntry(manifest)["future_entry_extension"] = []any{}
	})
	before := snapshotTree(t, root)

	report, err := Verify(root, verifyTestVersion)
	if err != nil {
		t.Fatal(err)
	}
	want := Report{
		AssetVersion:   verifyTestVersion,
		OK:             true,
		CheckedObjects: 1,
		Failures:       []string{},
		Notes:          []string{},
	}
	if !reflect.DeepEqual(report, want) {
		t.Fatalf("report = %#v, want %#v", report, want)
	}
	if after := snapshotTree(t, root); !reflect.DeepEqual(after, before) {
		t.Fatalf("verify mutated files:\nbefore=%v\nafter=%v", before, after)
	}

	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"failures":[]`) ||
		!strings.Contains(string(encoded), `"notes":[]`) {
		t.Fatalf("empty arrays were not preserved in JSON: %s", encoded)
	}
	if objectDigest == "" {
		t.Fatal("fixture did not create an object")
	}
}

func TestVerifyMissingReleaseFiles(t *testing.T) {
	t.Run("manifest", func(t *testing.T) {
		root := t.TempDir()
		report, err := Verify(root, verifyTestVersion)
		if err != nil {
			t.Fatal(err)
		}
		wantFailure := "missing manifest: " +
			filepath.Join(root, verifyTestVersion, manifestName)
		if report.OK || report.CheckedObjects != 0 ||
			!reflect.DeepEqual(report.Failures, []string{wantFailure}) {
			t.Fatalf("report = %#v", report)
		}
	})

	t.Run("checksums", func(t *testing.T) {
		root, objectDigest := makeVerifiedRelease(t, verifyTestVersion, nil)
		manifestPath := filepath.Join(root, verifyTestVersion, manifestName)
		manifestBytes, err := os.ReadFile(manifestPath)
		if err != nil {
			t.Fatal(err)
		}
		missingRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(missingRoot, verifyTestVersion), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(
			filepath.Join(missingRoot, verifyTestVersion, manifestName),
			manifestBytes, 0o644,
		); err != nil {
			t.Fatal(err)
		}
		report, err := Verify(missingRoot, verifyTestVersion)
		if err != nil {
			t.Fatal(err)
		}
		wantFailure := "missing checksums file: " +
			filepath.Join(missingRoot, verifyTestVersion, checksumsName)
		if report.OK || !reflect.DeepEqual(report.Failures, []string{wantFailure}) {
			t.Fatalf("report = %#v", report)
		}
		if objectDigest == "" {
			t.Fatal("fixture did not create an object")
		}
	})
}

func TestVerifyCorruptAndMissingObjects(t *testing.T) {
	root, objectDigest := makeVerifiedRelease(t, verifyTestVersion, nil)
	objectPath := filepath.Join(root, filepath.FromSlash(canonicalObjectPath(objectDigest)))
	if err := os.WriteFile(objectPath, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	corruptDigest := sha256Hex([]byte("tampered"))

	report, err := Verify(root, verifyTestVersion)
	if err != nil {
		t.Fatal(err)
	}
	wantCorrupt := "entry #0 (event/050/title.unity3d): object " +
		canonicalObjectPath(objectDigest) + " hashes to " + corruptDigest +
		", expected " + objectDigest
	if report.OK || report.CheckedObjects != 1 ||
		!reflect.DeepEqual(report.Failures, []string{wantCorrupt}) {
		t.Fatalf("report = %#v", report)
	}

	if err := os.Remove(objectPath); err != nil {
		t.Fatal(err)
	}
	report, err = Verify(root, verifyTestVersion)
	if err != nil {
		t.Fatal(err)
	}
	wantMissing := "entry #0 (event/050/title.unity3d): missing object " +
		canonicalObjectPath(objectDigest)
	if report.OK || report.CheckedObjects != 0 ||
		!reflect.DeepEqual(report.Failures, []string{wantMissing}) {
		t.Fatalf("report = %#v", report)
	}
}

func TestVerifyReleaseFieldFailuresKeepPythonOrder(t *testing.T) {
	root, _ := makeVerifiedRelease(t, verifyTestVersion, func(manifest map[string]any) {
		delete(manifest, "source_client_version")
		delete(manifest, "ci_run_id")
		manifest["source_commit"] = "not-a-commit"
		manifest["build_status"] = "pending"
	})
	report, err := Verify(root, verifyTestVersion)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"manifest build_status is 'pending'; only a successful build may be present in the store",
		"manifest is missing 'source_client_version'",
		"manifest is missing 'ci_run_id' (it may be null, but the field must be present: absence cannot be told from a lost value)",
		"manifest source_commit must be a 40-char hex commit sha; got 'not-a-commit'",
	}
	if report.OK || !reflect.DeepEqual(report.Failures, want) {
		t.Fatalf("failures = %#v, want %#v", report.Failures, want)
	}
}

func TestVerifyEntryMissingRequiredField(t *testing.T) {
	root, objectDigest := makeVerifiedRelease(t, verifyTestVersion, func(manifest map[string]any) {
		delete(firstEntry(manifest), "ci_run_id")
	})
	report, err := Verify(root, verifyTestVersion)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"entry #0 (event/050/title.unity3d): missing field(s) ci_run_id",
		"checksums.txt lists " + objectDigest + " but no manifest entry references it",
	}
	if report.OK || report.CheckedObjects != 0 || !reflect.DeepEqual(report.Failures, want) {
		t.Fatalf("failures = %#v, want %#v", report.Failures, want)
	}
}

func TestVerifyEntryStatusesAndUnsupportedTypes(t *testing.T) {
	root, _ := makeVerifiedRelease(t, verifyTestVersion, func(manifest map[string]any) {
		entry := firstEntry(manifest)
		entry["resource_kind"] = "picture"
		entry["ci_run_id"] = []any{"123"}
		entry["reuse_status"] = "suggested"
		entry["translation_status"] = "pending"
		entry["artifact_sha256"] = true
	})
	report, err := Verify(root, verifyTestVersion)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"entry #0 (event/050/title.unity3d): resource_kind 'picture' is not one of bundle, texture, audio, other",
		"entry #0 (event/050/title.unity3d): ci_run_id ['123'] must be digits, optionally as '<run>.<attempt>'",
		"entry #0 (event/050/title.unity3d): reuse_status 'suggested' is not admissible in a released manifest (allowed: exact, verified-compatible); path/name similarity is not compatibility evidence; manual review only (仅供人工参考) -- record a verification before reusing",
		"entry #0 (event/050/title.unity3d): translation_status 'pending' is not admissible in a released manifest (allowed: accepted, modified, reused); translation is still a draft awaiting review; never auto-published",
		"entry #0 (event/050/title.unity3d): artifact_sha256 is not a sha256 hex digest: True",
		"checksums.txt lists " + sha256Hex([]byte("payload")) + " but no manifest entry references it",
	}
	if report.OK || report.CheckedObjects != 0 || !reflect.DeepEqual(report.Failures, want) {
		t.Fatalf("failures = %#v, want %#v", report.Failures, want)
	}

	root, _ = makeVerifiedRelease(t, verifyTestVersion, func(manifest map[string]any) {
		entry := firstEntry(manifest)
		entry["resource_kind"] = []any{}
		entry["reuse_status"] = map[string]any{"state": "suggested"}
		entry["translation_status"] = []any{"pending"}
		entry["artifact_sha256"] = []any{}
	})
	report, err = Verify(root, verifyTestVersion)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(report.Failures, "\n")
	for _, fragment := range []string{
		"resource_kind [] is not one of",
		"reuse_status {'state': 'suggested'} is not admissible",
		"translation_status ['pending'] is not admissible",
		"artifact_sha256 is not a sha256 hex digest: []",
	} {
		if !strings.Contains(joined, fragment) {
			t.Fatalf("missing %q in %s", fragment, joined)
		}
	}
}

func TestVerifyLegacyPathsAreExactAndNoted(t *testing.T) {
	t.Run("exact shard verifies", func(t *testing.T) {
		root, objectDigest := makeVerifiedRelease(t, verifyTestVersion, func(manifest map[string]any) {
			firstEntry(manifest)["object_path"] = legacyObjectPath(objectDigestOfPayload())
		})
		// Replace the flow-created flat object with the shard named by the manifest.
		digestValue := objectDigest
		flat := filepath.Join(root, filepath.FromSlash(canonicalObjectPath(digestValue)))
		if err := os.Remove(flat); err != nil {
			t.Fatal(err)
		}
		shard := filepath.Join(root, filepath.FromSlash(legacyObjectPath(digestValue)))
		writeTestFile(t, shard, []byte("payload"))
		writeTestFile(t, filepath.Join(root, verifyTestVersion, checksumsName),
			[]byte(digestValue+"  "+legacyObjectPath(digestValue)+"\n"))
		before := snapshotTree(t, root)

		report, err := Verify(root, verifyTestVersion)
		if err != nil {
			t.Fatal(err)
		}
		wantNotes := []string{
			"checksums.txt lists objects under the retired shard/fan-out layout (objects/sha256/<aa>/<digest>); a release written now lists objects/sha256/<digest>. Rebuild to migrate it; this manifest is still readable and its objects are still resolvable.",
			"entry #0 (event/050/title.unity3d): object_path names the retired shard/fan-out layout (" +
				legacyObjectPath(digestValue) + "); accepted for a manifest written before the flat switch (canonical now: " +
				canonicalObjectPath(digestValue) + ")",
		}
		if !report.OK || report.CheckedObjects != 1 ||
			len(report.Failures) != 0 || !reflect.DeepEqual(report.Notes, wantNotes) {
			t.Fatalf("report = %#v", report)
		}
		if after := snapshotTree(t, root); !reflect.DeepEqual(after, before) {
			t.Fatalf("legacy verify mutated files:\nbefore=%v\nafter=%v", before, after)
		}
	})

	t.Run("no fallback from declared shard", func(t *testing.T) {
		root, digestValue := makeVerifiedRelease(t, verifyTestVersion, func(manifest map[string]any) {
			firstEntry(manifest)["object_path"] = legacyObjectPath(objectDigestOfPayload())
		})
		writeTestFile(t, filepath.Join(root, verifyTestVersion, checksumsName),
			[]byte(digestValue+"  "+legacyObjectPath(digestValue)+"\n"))
		// The flat object exists, but the manifest declares the shard. Verification
		// must not silently substitute one layout for the other.
		report, err := Verify(root, verifyTestVersion)
		if err != nil {
			t.Fatal(err)
		}
		wantFailure := "entry #0 (event/050/title.unity3d): missing object " +
			legacyObjectPath(digestValue)
		if report.OK || report.CheckedObjects != 0 ||
			!reflect.DeepEqual(report.Failures, []string{wantFailure}) {
			t.Fatalf("report = %#v", report)
		}
		if len(report.Notes) != 2 {
			t.Fatalf("legacy notes = %#v", report.Notes)
		}
	})
}

func TestVerifyChecksumDigestSetsAreExact(t *testing.T) {
	root, objectDigest := makeVerifiedRelease(t, verifyTestVersion, nil)
	zeroDigest := strings.Repeat("0", 64)
	fDigest := strings.Repeat("f", 64)
	writeTestFile(t, filepath.Join(root, verifyTestVersion, checksumsName),
		[]byte(fDigest+"  "+canonicalObjectPath(fDigest)+"\n"+
			zeroDigest+"  "+canonicalObjectPath(zeroDigest)+"\n"))

	report, err := Verify(root, verifyTestVersion)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"entry #0 (event/050/title.unity3d): artifact " + objectDigest +
			" is not listed in checksums.txt",
		"checksums.txt lists " + zeroDigest + " but no manifest entry references it",
		"checksums.txt lists " + fDigest + " but no manifest entry references it",
		"checksums.txt does not list " + objectDigest + ", which the manifest names",
	}
	if report.OK || report.CheckedObjects != 1 || !reflect.DeepEqual(report.Failures, want) {
		t.Fatalf("failures = %#v, want %#v", report.Failures, want)
	}
}

func TestVerifyChecksumSyntaxAndLegacyLineOrder(t *testing.T) {
	root, objectDigest := makeVerifiedRelease(t, verifyTestVersion, nil)
	checksumText := "bad\n" +
		"NOT-A-DIGEST  objects/sha256/whatever\n" +
		objectDigest + "  elsewhere/" + objectDigest + "\n" +
		objectDigest + "  " + legacyObjectPath(objectDigest) + "\n"
	writeTestFile(t, filepath.Join(root, verifyTestVersion, checksumsName), []byte(checksumText))

	report, err := Verify(root, verifyTestVersion)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"checksums line 1 is malformed: 'bad'",
		"checksums line 2 has a non-sha256 digest: 'NOT-A-DIGEST'",
		"checksums line 3 does not point into objects/sha256/: 'elsewhere/" + objectDigest + "'",
	}
	if report.OK || report.CheckedObjects != 1 || !reflect.DeepEqual(report.Failures, want) {
		t.Fatalf("failures = %#v, want %#v", report.Failures, want)
	}
	if len(report.Notes) != 1 ||
		!strings.Contains(report.Notes[0], "retired shard/fan-out layout") {
		t.Fatalf("notes = %#v", report.Notes)
	}
}

func TestVerifyRejectsSymlinkChildEscapeReadOnly(t *testing.T) {
	t.Run("version directory", func(t *testing.T) {
		seedRoot, _ := makeVerifiedRelease(t, verifyTestVersion, nil)
		manifestBytes, err := os.ReadFile(filepath.Join(seedRoot, verifyTestVersion, manifestName))
		if err != nil {
			t.Fatal(err)
		}
		checksumBytes, err := os.ReadFile(filepath.Join(seedRoot, verifyTestVersion, checksumsName))
		if err != nil {
			t.Fatal(err)
		}
		outside := t.TempDir()
		outsideVersion := filepath.Join(outside, "release")
		writeTestFile(t, filepath.Join(outsideVersion, manifestName), manifestBytes)
		writeTestFile(t, filepath.Join(outsideVersion, checksumsName), checksumBytes)

		root := t.TempDir()
		if err := os.Symlink(outsideVersion, filepath.Join(root, verifyTestVersion)); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		rootBefore := snapshotTreeNoFollow(t, root)
		outsideBefore := snapshotTreeNoFollow(t, outside)
		_, err = Verify(root, verifyTestVersion)
		if err == nil || !strings.Contains(err.Error(), "unsafe manifest path") {
			t.Fatalf("version-directory escape was not rejected: %v", err)
		}
		assertTreeUnchanged(t, root, rootBefore)
		assertTreeUnchanged(t, outside, outsideBefore)
	})

	t.Run("checksums file", func(t *testing.T) {
		seedRoot, _ := makeVerifiedRelease(t, verifyTestVersion, nil)
		manifestBytes, err := os.ReadFile(filepath.Join(seedRoot, verifyTestVersion, manifestName))
		if err != nil {
			t.Fatal(err)
		}
		checksumBytes, err := os.ReadFile(filepath.Join(seedRoot, verifyTestVersion, checksumsName))
		if err != nil {
			t.Fatal(err)
		}
		outside := t.TempDir()
		outsideChecksums := filepath.Join(outside, "checksums.txt")
		writeTestFile(t, outsideChecksums, checksumBytes)

		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, verifyTestVersion, manifestName), manifestBytes)
		if err := os.Symlink(
			outsideChecksums,
			filepath.Join(root, verifyTestVersion, checksumsName),
		); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		rootBefore := snapshotTreeNoFollow(t, root)
		outsideBefore := snapshotTreeNoFollow(t, outside)
		_, err = Verify(root, verifyTestVersion)
		if err == nil || !strings.Contains(err.Error(), "unsafe checksums path") {
			t.Fatalf("checksums escape was not rejected: %v", err)
		}
		assertTreeUnchanged(t, root, rootBefore)
		assertTreeUnchanged(t, outside, outsideBefore)
	})

	t.Run("object", func(t *testing.T) {
		root, objectDigest := makeVerifiedRelease(t, verifyTestVersion, nil)
		outside := t.TempDir()
		outsideObject := filepath.Join(outside, "object.bin")
		writeTestFile(t, outsideObject, []byte("outside sentinel"))
		objectPath := filepath.Join(root, filepath.FromSlash(canonicalObjectPath(objectDigest)))
		if err := os.Remove(objectPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideObject, objectPath); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		rootBefore := snapshotTreeNoFollow(t, root)
		outsideBefore := snapshotTreeNoFollow(t, outside)
		_, err := Verify(root, verifyTestVersion)
		if err == nil || !strings.Contains(err.Error(), "unsafe object path") {
			t.Fatalf("object escape was not rejected: %v", err)
		}
		assertTreeUnchanged(t, root, rootBefore)
		assertTreeUnchanged(t, outside, outsideBefore)
	})
}

func TestVerifyJSONShapeAndNumberHandling(t *testing.T) {
	t.Run("manifest must be object", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, verifyTestVersion, manifestName), []byte("[]\n"))
		writeTestFile(t, filepath.Join(root, verifyTestVersion, checksumsName), []byte{})
		report, err := Verify(root, verifyTestVersion)
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(root, verifyTestVersion, manifestName) + " must contain a JSON object"
		if report.OK || !reflect.DeepEqual(report.Failures, []string{want}) {
			t.Fatalf("report = %#v", report)
		}
	})

	t.Run("entries must be list", func(t *testing.T) {
		root, _ := makeVerifiedRelease(t, verifyTestVersion, func(manifest map[string]any) {
			manifest["entries"] = map[string]any{}
		})
		report, err := Verify(root, verifyTestVersion)
		if err != nil {
			t.Fatal(err)
		}
		if report.OK || !reflect.DeepEqual(report.Failures, []string{"manifest entries must be a list"}) {
			t.Fatalf("report = %#v", report)
		}
	})

	t.Run("json numbers retain integer form", func(t *testing.T) {
		root, _ := makeVerifiedRelease(t, verifyTestVersion, func(manifest map[string]any) {
			entry := firstEntry(manifest)
			entry["ci_run_id"] = json.Number("123")
			entry["asset_version"] = json.Number("1077100")
		})
		report, err := Verify(root, verifyTestVersion)
		if err != nil {
			t.Fatal(err)
		}
		want := "entry #0 (event/050/title.unity3d): asset_version 1077100 != '1077100'"
		if report.OK || !reflect.DeepEqual(report.Failures, []string{want}) {
			t.Fatalf("report = %#v", report)
		}
	})

	t.Run("invalid JSON is a report failure", func(t *testing.T) {
		root := t.TempDir()
		manifestPath := filepath.Join(root, verifyTestVersion, manifestName)
		writeTestFile(t, manifestPath, []byte("{bad"))
		writeTestFile(t, filepath.Join(root, verifyTestVersion, checksumsName), []byte{})
		report, err := Verify(root, verifyTestVersion)
		if err != nil {
			t.Fatal(err)
		}
		if report.OK || len(report.Failures) != 1 ||
			!strings.HasPrefix(report.Failures[0], manifestPath+" is not valid JSON: ") {
			t.Fatalf("report = %#v", report)
		}
	})
}

func TestVerifyRejectsInvalidVersionsBeforeFilesystemAccess(t *testing.T) {
	root := t.TempDir()
	before := snapshotTree(t, root)
	for _, version := range []string{"", "../1077100", "1077100+9", "1-assets-1077100", "１２３"} {
		t.Run(version, func(t *testing.T) {
			report, err := Verify(root, version)
			if err == nil {
				t.Fatalf("version %q was accepted: %#v", version, report)
			}
			if !strings.Contains(err.Error(), "asset_version") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
	if after := snapshotTree(t, root); !reflect.DeepEqual(after, before) {
		t.Fatalf("invalid versions mutated files:\nbefore=%v\nafter=%v", before, after)
	}
}

func makeVerifiedRelease(t *testing.T, version string, mutate func(map[string]any)) (string, string) {
	t.Helper()
	root := t.TempDir()
	payload := []byte("payload")
	objectDigest := sha256Hex(payload)
	manifest := validManifest(objectDigest)
	if mutate != nil {
		mutate(manifest)
	}
	writeTestFile(t, filepath.Join(root, filepath.FromSlash(canonicalObjectPath(objectDigest))), payload)
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	manifestBytes = append(manifestBytes, '\n')
	writeTestFile(t, filepath.Join(root, version, manifestName), manifestBytes)
	writeTestFile(t, filepath.Join(root, version, checksumsName),
		[]byte(objectDigest+"  "+canonicalObjectPath(objectDigest)+"\n"))
	return root, objectDigest
}

func validManifest(objectDigest string) map[string]any {
	return map[string]any{
		"kind":                  manifestKind,
		"schema_version":        1,
		"asset_version":         verifyTestVersion,
		"client_version":        nil,
		"source_client_version": "9.0.200",
		"source_commit":         strings.Repeat("a", 40),
		"translation_commit":    strings.Repeat("b", 40),
		"generated_commit":      strings.Repeat("c", 40),
		"ci_run_id":             nil,
		"build_status":          "success",
		"generated_at_utc":      "2026-09-30T00:00:00Z",
		"entry_count":           1,
		"entries": []any{
			map[string]any{
				"channel":               "assets",
				"asset_version":         verifyTestVersion,
				"client_version":        nil,
				"source_client_version": "9.0.200",
				"source_commit":         strings.Repeat("a", 40),
				"translation_commit":    strings.Repeat("b", 40),
				"generated_commit":      strings.Repeat("c", 40),
				"ci_run_id":             nil,
				"logical_key":           "event/050/title.unity3d",
				"logical_path":          "event/050/title.unity3d",
				"resource_kind":         "bundle",
				"source_sha256":         strings.Repeat("1", 64),
				"translated_sha256":     objectDigest,
				"object_path":           canonicalObjectPath(objectDigest),
				"artifact_sha256":       objectDigest,
				"reuse_status":          "exact",
				"translation_status":    "accepted",
			},
		},
		"reuse_summary": map[string]any{},
	}
}

func firstEntry(manifest map[string]any) map[string]any {
	return manifest["entries"].([]any)[0].(map[string]any)
}

func objectDigestOfPayload() string {
	return sha256Hex([]byte("payload"))
}

func sha256Hex(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func writeTestFile(t *testing.T, path string, payload []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatal(err)
	}
}

type treeFile struct {
	mode   os.FileMode
	digest string
	target string
}

func snapshotTree(t *testing.T, root string) map[string]treeFile {
	t.Helper()
	files := map[string]treeFile{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		payload, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files[relative] = treeFile{mode: info.Mode(), digest: sha256Hex(payload)}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func snapshotTreeNoFollow(t *testing.T, root string) map[string]treeFile {
	t.Helper()
	files := map[string]treeFile{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		state := treeFile{mode: info.Mode()}
		if info.Mode()&os.ModeSymlink != 0 {
			state.target, err = os.Readlink(path)
			if err != nil {
				return err
			}
		} else {
			payload, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			state.digest = sha256Hex(payload)
		}
		files[relative] = state
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func assertTreeUnchanged(t *testing.T, root string, before map[string]treeFile) {
	t.Helper()
	if after := snapshotTreeNoFollow(t, root); !reflect.DeepEqual(after, before) {
		t.Fatalf("verification mutated %s:\nbefore=%v\nafter=%v", root, before, after)
	}
}
