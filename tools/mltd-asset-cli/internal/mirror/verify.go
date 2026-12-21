package mirror

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"mltd.local/assetcli/internal/digest"
	"mltd.local/assetcli/internal/fileio"
)

const (
	manifestKind = "mltd-assets-generated-manifest"
)

var (
	hex40Pattern     = regexp.MustCompile(`^[0-9a-f]{40}$`)
	hex64Pattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	runIDPattern     = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
	drivePathPattern = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
	pathSplitPattern = regexp.MustCompile(`[\\/]+`)
)

// Mismatch describes a pool object whose bytes do not hash to the manifest
// digest. It is recorded once for every manifest entry that references them.
type Mismatch struct {
	LogicalPath string `json:"logical_path"`
	ObjectPath  string `json:"object_path"`
	Expected    string `json:"expected"`
	Actual      string `json:"actual"`
}

// ChecksumMismatch describes an object path that checksums.txt does not vouch
// for, or vouches for with a different digest. ChecksumsTXT is nil when the
// exact path is absent.
type ChecksumMismatch struct {
	ObjectPath   string  `json:"object_path"`
	Declared     string  `json:"declared"`
	ChecksumsTXT *string `json:"checksums_txt"`
}

// Report matches Python PoolVerification.to_dict. All slices are initialized
// so JSON emits [] instead of null.
type Report struct {
	OK                 bool               `json:"ok"`
	Checked            int                `json:"checked"`
	Missing            []string           `json:"missing"`
	Mismatched         []Mismatch         `json:"mismatched"`
	ChecksumMismatches []ChecksumMismatch `json:"checksum_mismatches"`
	UnlistedObjects    []string           `json:"unlisted_objects"`
	Problems           []string           `json:"problems"`
}

// ValidateManifest returns the local manifest validation problems. The optional
// expectedHead corresponds to Python expected_head_commit: when present, a
// declared snapshot_commit must equal the commit the manifest was fetched from.
// Provenance ancestry remains a sync-layer check.
func ValidateManifest(document any, assetVersion string, expectedHead *string) []string {
	problems := []string{}
	manifest, ok := asObject(document)
	if !ok {
		return append(problems, fmt.Sprintf("manifest must be a JSON object (got %s)", pythonTypeName(document)))
	}

	if manifest["kind"] != manifestKind {
		problems = append(problems, fmt.Sprintf("kind must be %s (got %s)", pythonRepr(manifestKind), pythonRepr(manifest["kind"])))
	}

	declaredVersion := manifest["asset_version"]
	if declaredVersion != assetVersion {
		problems = append(problems, fmt.Sprintf(
			"asset_version mismatch: manifest=%s, requested=%s",
			pythonRepr(declaredVersion), pythonRepr(assetVersion),
		))
	}
	problems = appendProblem(problems, checkPlainVersion(declaredVersion, "asset_version"))

	clientVersion, hasClientVersion := manifest["client_version"]
	if !hasClientVersion {
		problems = append(problems, "client_version must be present and explicitly null on the assets axis")
	} else if clientVersion != nil {
		problems = append(problems, fmt.Sprintf(
			"client_version must be null on the assets axis (got %s); the assets manifest must not carry a client version",
			pythonRepr(clientVersion),
		))
	}

	if sourceClientVersion, exists := manifest["source_client_version"]; exists {
		problems = appendProblem(problems, checkPlainVersion(sourceClientVersion, "source_client_version"))
	}

	runID, hasRunID := manifest["ci_run_id"]
	if !hasRunID {
		problems = append(problems, "ci_run_id must be present (null is allowed; absent is not)")
	} else if runID != nil {
		value, isString := runID.(string)
		if !isString || !runIDPattern.MatchString(value) {
			problems = append(problems, fmt.Sprintf(
				"ci_run_id must be null or '<digits>'/'<digits>.<digits>' (got %s)",
				pythonRepr(runID),
			))
		}
	}

	if manifest["build_status"] != "success" {
		problems = append(problems, fmt.Sprintf("build_status must be 'success' (got %s)", pythonRepr(manifest["build_status"])))
	}

	for _, field := range []string{"source_commit", "generated_commit"} {
		value := manifest[field]
		text, isString := value.(string)
		if !isString || !hex40Pattern.MatchString(text) {
			problems = append(problems, fmt.Sprintf("%s must be a 40-hex sha (got %s)", field, pythonRepr(value)))
		}
	}

	if snapshotCommit := manifest["snapshot_commit"]; snapshotCommit != nil {
		text, isString := snapshotCommit.(string)
		if !isString || !hex40Pattern.MatchString(text) {
			problems = append(problems, fmt.Sprintf("snapshot_commit must be a 40-hex sha (got %s)", pythonRepr(snapshotCommit)))
		} else if expectedHead != nil && text != *expectedHead {
			problems = append(problems, fmt.Sprintf(
				"snapshot_commit=%s disagrees with the pinned commit %s; a manifest fetched at a commit must record that commit as its snapshot (re-run with --commit %s)",
				pythonRepr(text), pythonRepr(*expectedHead), text,
			))
		}
	}

	entriesValue, exists := manifest["entries"]
	entries, entriesOK := asArray(entriesValue)
	if !exists || !entriesOK {
		problems = append(problems, fmt.Sprintf("entries must be a list (got %s)", pythonTypeName(entriesValue)))
		return problems
	}
	if len(entries) == 0 {
		problems = append(problems, "entries must not be empty")
		return problems
	}

	seenPaths := map[string]int{}
	for index, rawEntry := range entries {
		label := fmt.Sprintf("entries[%d]", index)
		entry, isObject := asObject(rawEntry)
		if !isObject {
			problems = append(problems, fmt.Sprintf("%s: entry must be a JSON object", label))
			continue
		}

		logicalPath := entry["logical_path"]
		problems = append(problems, checkLogicalPath(logicalPath, label)...)
		if pathText, isString := logicalPath.(string); isString {
			if first, duplicate := seenPaths[pathText]; duplicate {
				problems = append(problems, fmt.Sprintf(
					"%s: logical_path %s duplicates entries[%d]",
					label, pythonRepr(pathText), first,
				))
			} else {
				seenPaths[pathText] = index
			}
		}

		entryLabel := fmt.Sprintf("%s (%s)", label, pythonRepr(logicalPath))
		resourceKind := entry["resource_kind"]
		if !oneOfString(resourceKind, "bundle", "texture", "audio", "other") {
			problems = append(problems, fmt.Sprintf(
				"%s: resource_kind=%s is not one of ['audio', 'bundle', 'other', 'texture']; every entry declares what it is",
				entryLabel, pythonRepr(resourceKind),
			))
		}

		reuseStatus := entry["reuse_status"]
		if !oneOfString(reuseStatus, "exact", "verified-compatible") {
			problems = append(problems, fmt.Sprintf(
				"%s: reuse_status=%s is not publishable; allowed: ['exact', 'verified-compatible'] ('suggested'/'blocked' never enter generated/)",
				entryLabel, pythonRepr(reuseStatus),
			))
		}

		translationStatus := entry["translation_status"]
		if !oneOfString(translationStatus, "accepted", "modified", "reused") {
			problems = append(problems, fmt.Sprintf(
				"%s: translation_status=%s is not publishable; allowed: ['accepted', 'modified', 'reused']",
				entryLabel, pythonRepr(translationStatus),
			))
		}

		artifactDigest, isString := entry["artifact_sha256"].(string)
		if !isString || !hex64Pattern.MatchString(artifactDigest) {
			problems = append(problems, fmt.Sprintf(
				"%s: artifact_sha256 must be a 64-hex sha256 (got %s)",
				entryLabel, pythonRepr(entry["artifact_sha256"]),
			))
			continue
		}

		expectedObjectPath := canonicalObjectPath(artifactDigest)
		objectPath := entry["object_path"]
		objectPathText, objectPathOK := objectPath.(string)
		if !objectPathOK || (objectPathText != expectedObjectPath && objectPathText != legacyObjectPath(artifactDigest)) {
			problems = append(problems, fmt.Sprintf(
				"%s: object_path=%s is not the canonical content-addressed path for artifact_sha256=%s (expected %s)",
				entryLabel, pythonRepr(objectPath), pythonRepr(artifactDigest), pythonRepr(expectedObjectPath),
			))
		}
	}

	return problems
}

// ParseChecksums parses sha256sum-style checksums permissively. Invalid lines
// are ignored; duplicate paths keep the last valid digest.
func ParseChecksums(text string) map[string]string {
	table := map[string]string{}
	for _, rawLine := range splitPythonLines(text) {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		digestText, remainder, found := strings.Cut(line, " ")
		if !found {
			continue
		}
		digestText = strings.ToLower(strings.TrimSpace(digestText))
		objectPath := strings.TrimSpace(remainder)
		if strings.HasPrefix(objectPath, "*") {
			objectPath = strings.TrimSpace(objectPath[1:])
		}
		if !hex64Pattern.MatchString(digestText) || objectPath == "" {
			continue
		}
		table[objectPath] = digestText
	}
	return table
}

// VerifyObjects checks every manifest entry against the exact checksum path
// and the local object pool. The flat local CAS is consulted before the legacy
// sharded location. Duplicate entries are counted and reported independently;
// only filesystem hashing is cached.
func VerifyObjects(document any, root, checksumsText string) (Report, error) {
	report := newReport()
	manifest, manifestOK := asObject(document)
	var entries []any
	entriesOK := false
	if manifestOK {
		entries, entriesOK = asArray(manifest["entries"])
	}
	if !entriesOK {
		report.OK = false
		report.Problems = append(report.Problems, "manifest has no entries list")
		return report, nil
	}

	checksumTable := map[string]string{}
	if checksumsText != "" {
		checksumTable = ParseChecksums(checksumsText)
	}
	if len(checksumTable) == 0 {
		report.OK = false
		report.Problems = append(report.Problems, "checksums.txt is missing or empty; refusing to verify/accept the manifest")
	}

	type objectState struct {
		path   string
		found  bool
		file   digest.File
		hashed bool
	}
	objects := map[string]*objectState{}

	for index, rawEntry := range entries {
		entry, isObject := asObject(rawEntry)
		if !isObject {
			report.OK = false
			report.Problems = append(report.Problems, fmt.Sprintf("entries[%d] is not an object", index))
			continue
		}

		artifactDigest, isString := entry["artifact_sha256"].(string)
		if !isString || !hex64Pattern.MatchString(artifactDigest) {
			report.OK = false
			report.Problems = append(report.Problems, fmt.Sprintf("entries[%d]: artifact_sha256 is not a 64-hex sha256", index))
			continue
		}

		logicalPath := entry["logical_path"]
		objectPath := pythonString(entry["object_path"])
		if len(checksumTable) > 0 {
			listed, exists := checksumTable[objectPath]
			if !exists {
				report.OK = false
				report.ChecksumMismatches = append(report.ChecksumMismatches, ChecksumMismatch{
					ObjectPath: objectPath,
					Declared:   artifactDigest,
				})
			} else if listed != artifactDigest {
				report.OK = false
				listedCopy := listed
				report.ChecksumMismatches = append(report.ChecksumMismatches, ChecksumMismatch{
					ObjectPath:   objectPath,
					Declared:     artifactDigest,
					ChecksumsTXT: &listedCopy,
				})
			}
		}

		state, cached := objects[artifactDigest]
		if !cached {
			path, found, err := findPoolObject(root, artifactDigest)
			if err != nil {
				return report, err
			}
			state = &objectState{path: path, found: found}
			objects[artifactDigest] = state
		}
		if !state.found {
			report.OK = false
			report.Missing = append(report.Missing, pythonOr(logicalPath, entry["object_path"]))
			continue
		}

		report.Checked++
		if !state.hashed {
			file, err := digest.HashFile(state.path)
			if err != nil {
				return report, err
			}
			state.file = file
			state.hashed = true
		}
		if state.file.SHA256 != artifactDigest {
			report.OK = false
			report.Mismatched = append(report.Mismatched, Mismatch{
				LogicalPath: pythonString(logicalPath),
				ObjectPath:  objectPath,
				Expected:    artifactDigest,
				Actual:      state.file.SHA256,
			})
		}
	}

	return report, nil
}

func newReport() Report {
	return Report{
		OK:                 true,
		Missing:            []string{},
		Mismatched:         []Mismatch{},
		ChecksumMismatches: []ChecksumMismatch{},
		UnlistedObjects:    []string{},
		Problems:           []string{},
	}
}

func findPoolObject(root, artifactDigest string) (string, bool, error) {
	for _, relative := range []string{
		"objects/sha256/" + artifactDigest,
		"objects/sha256/" + artifactDigest[:2] + "/" + artifactDigest,
	} {
		resolved, err := fileio.Resolve(root, relative)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err) {
				continue
			}
			return "", false, err
		}
		info, err := os.Stat(resolved)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err) {
				continue
			}
			return "", false, err
		}
		if info.Mode().IsRegular() {
			return resolved, true, nil
		}
	}
	return "", false, nil
}

func checkPlainVersion(value any, label string) []string {
	text, isString := value.(string)
	if !isString || text == "" {
		return []string{fmt.Sprintf("%s must be a non-empty string (got %s)", label, pythonRepr(value))}
	}
	problems := []string{}
	for _, marker := range []string{"+", "-assets-"} {
		if strings.Contains(text, marker) {
			problems = append(problems, fmt.Sprintf(
				"%s=%s contains %s: client and assets version axes must never be combined (spec §2.1)",
				label, pythonRepr(text), pythonRepr(marker),
			))
		}
	}
	return problems
}

func checkLogicalPath(value any, label string) []string {
	text, isString := value.(string)
	if !isString || strings.TrimSpace(text) == "" {
		return []string{fmt.Sprintf("%s: logical_path must be a non-empty string", label)}
	}
	if strings.HasPrefix(text, "/") || strings.HasPrefix(text, `\`) || drivePathPattern.MatchString(text) {
		return []string{fmt.Sprintf("%s: logical_path %s must be relative to the asset root", label, pythonRepr(text))}
	}

	problems := []string{}
	parts := pathSplitPattern.Split(text, -1)
	if containsString(parts, "..") {
		problems = append(problems, fmt.Sprintf("%s: logical_path %s contains '..' (path traversal)", label, pythonRepr(text)))
	}
	for _, part := range parts {
		if part == "" || part == "." {
			problems = append(problems, fmt.Sprintf("%s: logical_path %s has empty or '.' segments", label, pythonRepr(text)))
			break
		}
	}
	if strings.ContainsRune(text, '\x00') {
		problems = append(problems, fmt.Sprintf("%s: logical_path contains a NUL byte", label))
	}
	return problems
}

func canonicalObjectPath(artifactDigest string) string {
	return "objects/sha256/" + artifactDigest[:2] + "/" + artifactDigest
}

func legacyObjectPath(artifactDigest string) string {
	return "objects/sha256/" + artifactDigest
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func oneOfString(value any, allowed ...string) bool {
	text, isString := value.(string)
	if !isString {
		return false
	}
	return containsString(allowed, text)
}

func appendProblem(problems []string, additions ...[]string) []string {
	for _, values := range additions {
		problems = append(problems, values...)
	}
	return problems
}

func asObject(value any) (map[string]any, bool) {
	if object, ok := value.(map[string]any); ok {
		return object, true
	}
	rv := reflect.ValueOf(value)
	if !rv.IsValid() || rv.Kind() != reflect.Map || rv.Type().Key().Kind() != reflect.String {
		return nil, false
	}
	object := make(map[string]any, rv.Len())
	iter := rv.MapRange()
	for iter.Next() {
		object[iter.Key().String()] = iter.Value().Interface()
	}
	return object, true
}

func asArray(value any) ([]any, bool) {
	if array, ok := value.([]any); ok {
		return array, true
	}
	rv := reflect.ValueOf(value)
	if !rv.IsValid() || (rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array) {
		return nil, false
	}
	array := make([]any, rv.Len())
	for index := range array {
		array[index] = rv.Index(index).Interface()
	}
	return array, true
}

func pythonTypeName(value any) string {
	if value == nil {
		return "NoneType"
	}
	if number, ok := value.(json.Number); ok {
		if strings.ContainsAny(number.String(), ".eE") {
			return "float"
		}
		return "int"
	}
	if _, ok := asObject(value); ok {
		return "dict"
	}
	if _, ok := asArray(value); ok {
		return "list"
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.String:
		return "str"
	case reflect.Bool:
		return "bool"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "int"
	case reflect.Float32, reflect.Float64:
		return "float"
	}
	return fmt.Sprintf("%T", value)
}

func splitPythonLines(text string) []string {
	lines := []string{}
	var line strings.Builder
	flush := func() {
		lines = append(lines, line.String())
		line.Reset()
	}
	for _, char := range text {
		switch char {
		case '\n', '\r', '\v', '\f', '\u001c', '\u001d', '\u001e', '\u0085', '\u2028', '\u2029':
			flush()
		default:
			line.WriteRune(char)
		}
	}
	flush()
	return lines
}

func pythonOr(primary, fallback any) string {
	if pythonTruthy(primary) {
		return pythonString(primary)
	}
	return pythonString(fallback)
}

func pythonTruthy(value any) bool {
	if value == nil {
		return false
	}
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		return typed != ""
	case json.Number:
		number, err := strconv.ParseFloat(typed.String(), 64)
		return err != nil || (number != 0 && !math.IsNaN(number))
	case int:
		return typed != 0
	case int8:
		return typed != 0
	case int16:
		return typed != 0
	case int32:
		return typed != 0
	case int64:
		return typed != 0
	case uint:
		return typed != 0
	case uint8:
		return typed != 0
	case uint16:
		return typed != 0
	case uint32:
		return typed != 0
	case uint64:
		return typed != 0
	case float32:
		return typed != 0 && !math.IsNaN(float64(typed))
	case float64:
		return typed != 0 && !math.IsNaN(typed)
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Map, reflect.Slice, reflect.Array:
		return rv.Len() > 0
	default:
		return true
	}
}

func pythonString(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	if number, ok := value.(json.Number); ok {
		return number.String()
	}
	return pythonRepr(value)
}

func pythonRepr(value any) string {
	if value == nil {
		return "None"
	}
	switch typed := value.(type) {
	case string:
		return pythonStringRepr(typed)
	case json.Number:
		return typed.String()
	case bool:
		if typed {
			return "True"
		}
		return "False"
	case float32:
		return pythonFloatRepr(float64(typed), 32)
	case float64:
		return pythonFloatRepr(typed, 64)
	}

	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Map:
		keys := rv.MapKeys()
		sort.Slice(keys, func(i, j int) bool { return fmt.Sprint(keys[i].Interface()) < fmt.Sprint(keys[j].Interface()) })
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			parts = append(parts, pythonRepr(key.Interface())+": "+pythonRepr(rv.MapIndex(key).Interface()))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case reflect.Slice, reflect.Array:
		parts := make([]string, 0, rv.Len())
		for index := 0; index < rv.Len(); index++ {
			parts = append(parts, pythonRepr(rv.Index(index).Interface()))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(rv.Int(), 10)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.FormatUint(rv.Uint(), 10)
	}
	return pythonStringRepr(fmt.Sprint(value))
}

func pythonFloatRepr(value float64, bitSize int) string {
	text := strconv.FormatFloat(value, 'g', -1, bitSize)
	if !strings.ContainsAny(text, ".eE") {
		text += ".0"
	}
	return text
}

func pythonStringRepr(value string) string {
	quote := byte('\'')
	if strings.Contains(value, "'") && !strings.Contains(value, `"`) {
		quote = '"'
	}
	var builder strings.Builder
	builder.WriteByte(quote)
	for _, char := range value {
		switch char {
		case '\\':
			builder.WriteString(`\\`)
		case '\n':
			builder.WriteString(`\n`)
		case '\r':
			builder.WriteString(`\r`)
		case '\t':
			builder.WriteString(`\t`)
		case '\b':
			builder.WriteString(`\b`)
		case '\f':
			builder.WriteString(`\f`)
		case '\v':
			builder.WriteString(`\v`)
		default:
			if char == rune(quote) {
				builder.WriteByte('\\')
				builder.WriteByte(quote)
			} else if char < 0x20 || char == 0x7f {
				builder.WriteString(`\x`)
				builder.WriteString(fmt.Sprintf("%02x", char))
			} else {
				builder.WriteRune(char)
			}
		}
	}
	builder.WriteByte(quote)
	return builder.String()
}
