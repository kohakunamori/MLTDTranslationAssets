// Package generated verifies locally materialized generated-assets releases.
package generated

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"mltd.local/assetcli/internal/digest"
	"mltd.local/assetcli/internal/fileio"
)

const (
	manifestKind      = "mltd-assets-generated-manifest"
	manifestName      = "manifest.json"
	checksumsName     = "checksums.txt"
	objectsDirName    = "objects"
	hashAlgorithm     = "sha256"
	objectsPathPrefix = objectsDirName + "/" + hashAlgorithm + "/"
)

var (
	hex40Pattern    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	hex64Pattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	assetVersionRE  = regexp.MustCompile(`^[0-9]+$`)
	ciRunIDPattern  = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
	requiredEntries = []string{
		"channel",
		"asset_version",
		"client_version",
		"source_client_version",
		"source_commit",
		"translation_commit",
		"generated_commit",
		"ci_run_id",
		"logical_key",
		"logical_path",
		"resource_kind",
		"source_sha256",
		"translated_sha256",
		"object_path",
		"artifact_sha256",
		"reuse_status",
		"translation_status",
	}
	resourceKinds          = []string{"bundle", "texture", "audio", "other"}
	admissibleReuse        = []string{"exact", "verified-compatible"}
	admissibleTranslations = []string{"accepted", "modified", "reused"}
	rejectHints            = map[string]string{
		"suggested":    "path/name similarity is not compatibility evidence; manual review only (仅供人工参考) -- record a verification before reusing",
		"blocked":      "no compatibility evidence for the new source; reuse is forbidden",
		"untranslated": "no translation exists for this entry yet",
		"pending":      "translation is still a draft awaiting review; never auto-published",
	}
)

// Report is the local, offline portion of a release verification.
type Report struct {
	AssetVersion   string   `json:"asset_version"`
	OK             bool     `json:"ok"`
	CheckedObjects int      `json:"checked_objects"`
	Failures       []string `json:"failures"`
	Notes          []string `json:"notes"`
}

// Verify checks one generated release without consulting provenance, mutating
// the store, or falling back from the object path declared by the manifest.
func Verify(root, version string) (Report, error) {
	if err := validateAssetVersion(version); err != nil {
		return Report{}, err
	}

	report := Report{
		AssetVersion: version,
		Failures:     []string{},
		Notes:        []string{},
	}
	manifestPath := filepath.Join(root, version, manifestName)
	checksumsPath := filepath.Join(root, version, checksumsName)
	resolvedManifest, err := fileio.Resolve(root, version+"/"+manifestName)
	if err != nil {
		return report, fmt.Errorf("unsafe manifest path %s: %w", manifestPath, err)
	}
	if !isRegularFile(resolvedManifest) {
		report.Failures = append(report.Failures, "missing manifest: "+manifestPath)
		return report, nil
	}
	resolvedChecksums, err := fileio.Resolve(root, version+"/"+checksumsName)
	if err != nil {
		return report, fmt.Errorf("unsafe checksums path %s: %w", checksumsPath, err)
	}
	if !isRegularFile(resolvedChecksums) {
		report.Failures = append(report.Failures, "missing checksums file: "+checksumsPath)
		return report, nil
	}

	manifestBytes, err := os.ReadFile(resolvedManifest)
	if err != nil {
		return report, err
	}
	manifest, err := decodeJSONDocument(manifestBytes)
	if err != nil {
		report.Failures = append(report.Failures,
			fmt.Sprintf("%s is not valid JSON: %s", manifestPath, pythonJSONError(err)))
		return report, nil
	}
	if manifest.kind != jsonObject {
		report.Failures = append(report.Failures,
			fmt.Sprintf("%s must contain a JSON object", manifestPath))
		return report, nil
	}

	if !jsonStringEquals(manifest.get("kind"), manifestKind) {
		report.Failures = append(report.Failures,
			fmt.Sprintf("manifest kind is %s, expected %s",
				pyRepr(manifest.get("kind")), pyReprString(manifestKind)))
	}
	if !jsonStringEquals(manifest.get("asset_version"), version) {
		report.Failures = append(report.Failures,
			fmt.Sprintf("manifest asset_version %s != directory %s",
				pyRepr(manifest.get("asset_version")), pyReprString(version)))
	}
	if clientVersion := manifest.get("client_version"); clientVersion != nil && clientVersion.kind != jsonNull {
		report.Failures = append(report.Failures,
			fmt.Sprintf("manifest client_version must be null on an assets release; got %s",
				pyRepr(clientVersion)))
	}
	if !jsonStringEquals(manifest.get("build_status"), "success") {
		report.Failures = append(report.Failures,
			fmt.Sprintf("manifest build_status is %s; only a successful build may be present in the store",
				pyRepr(manifest.get("build_status"))))
	}
	for _, fieldName := range []string{
		"source_client_version", "source_commit", "translation_commit", "generated_commit",
	} {
		if manifest.get(fieldName) == nil {
			report.Failures = append(report.Failures,
				fmt.Sprintf("manifest is missing %s", pyReprString(fieldName)))
		}
	}

	if manifest.get("ci_run_id") == nil {
		report.Failures = append(report.Failures,
			"manifest is missing 'ci_run_id' (it may be null, but the field must be present: absence cannot be told from a lost value)")
	} else if problem := validateCIRunID(manifest.get("ci_run_id")); problem != "" {
		report.Failures = append(report.Failures, "manifest "+problem)
	}
	for _, fieldName := range []string{"source_commit", "translation_commit", "generated_commit"} {
		if problem := validateCommit(manifest.get(fieldName), fieldName); problem != "" {
			report.Failures = append(report.Failures, "manifest "+problem)
		}
	}

	entries := manifest.get("entries")
	if entries == nil || entries.kind != jsonArray {
		report.Failures = append(report.Failures, "manifest entries must be a list")
		return report, nil
	}

	checksumBytes, err := os.ReadFile(resolvedChecksums)
	if err != nil {
		return report, err
	}
	if !utf8.Valid(checksumBytes) {
		return report, fmt.Errorf("%s is not valid UTF-8", checksumsPath)
	}
	checksumDigests, legacyListing := parseChecksums(string(checksumBytes), &report)
	if legacyListing {
		report.Notes = append(report.Notes,
			fmt.Sprintf("%s lists objects under the retired shard/fan-out layout (%s<aa>/<digest>); "+
				"a release written now lists %s<digest>. Rebuild to migrate it; this manifest is still "+
				"readable and its objects are still resolvable.",
				checksumsName, objectsPathPrefix, objectsPathPrefix))
	}

	manifestDigests := map[string]struct{}{}
	checked := 0
	for index, entry := range entries.array {
		label := fmt.Sprintf("entry #%d", index)
		if entry.kind != jsonObject {
			report.Failures = append(report.Failures, label+" is not an object")
			continue
		}
		identity := entry.get("logical_key")
		if !jsonTruthy(identity) {
			identity = entry.get("logical_path")
		}
		label = fmt.Sprintf("entry #%d (%s)", index, pyStr(identity))

		missing := make([]string, 0)
		for _, fieldName := range requiredEntries {
			if entry.get(fieldName) == nil {
				missing = append(missing, fieldName)
			}
		}
		if len(missing) != 0 {
			report.Failures = append(report.Failures,
				fmt.Sprintf("%s: missing field(s) %s", label, strings.Join(missing, ", ")))
			continue
		}

		if clientVersion := entry.get("client_version"); clientVersion.kind != jsonNull {
			report.Failures = append(report.Failures, label+": client_version must be null")
		}
		if !jsonStringEquals(entry.get("asset_version"), version) {
			report.Failures = append(report.Failures,
				fmt.Sprintf("%s: asset_version %s != %s",
					label, pyRepr(entry.get("asset_version")), pyReprString(version)))
		}
		if resourceKind := entry.get("resource_kind"); !jsonStringIn(resourceKind, resourceKinds) {
			report.Failures = append(report.Failures,
				fmt.Sprintf("%s: resource_kind %s is not one of %s",
					label, pyRepr(resourceKind), strings.Join(resourceKinds, ", ")))
		}
		if problem := validateCIRunID(entry.get("ci_run_id")); problem != "" {
			report.Failures = append(report.Failures, label+": "+problem)
		}
		if reuseStatus := entry.get("reuse_status"); !jsonStringIn(reuseStatus, admissibleReuse) {
			report.Failures = append(report.Failures,
				fmt.Sprintf("%s: reuse_status %s is not admissible in a released manifest "+
					"(allowed: %s); %s",
					label, pyRepr(reuseStatus), strings.Join(admissibleReuse, ", "),
					rejectHint(reuseStatus)))
		}
		if translationStatus := entry.get("translation_status"); !jsonStringIn(translationStatus, admissibleTranslations) {
			report.Failures = append(report.Failures,
				fmt.Sprintf("%s: translation_status %s is not admissible in a released manifest "+
					"(allowed: %s); %s",
					label, pyRepr(translationStatus), strings.Join(admissibleTranslations, ", "),
					rejectHint(translationStatus)))
		}

		artifactValue := entry.get("artifact_sha256")
		artifact, ok := jsonString(artifactValue)
		if !ok || !hex64Pattern.MatchString(artifact) {
			report.Failures = append(report.Failures,
				fmt.Sprintf("%s: artifact_sha256 is not a sha256 hex digest: %s",
					label, pyRepr(artifactValue)))
			continue
		}
		manifestDigests[artifact] = struct{}{}

		expectedObject := canonicalObjectPath(artifact)
		legacyObject := legacyObjectPath(artifact)
		declaredValue := entry.get("object_path")
		declaredObject, declaredIsString := jsonString(declaredValue)
		switch {
		case !declaredIsString || (declaredObject != expectedObject && declaredObject != legacyObject):
			report.Failures = append(report.Failures,
				fmt.Sprintf("%s: object_path %s does not match artifact_sha256 %s (expected %s)",
					label, pyRepr(declaredValue), artifact, pyReprString(expectedObject)))
		case declaredObject == legacyObject:
			report.Notes = append(report.Notes,
				fmt.Sprintf("%s: object_path names the retired shard/fan-out layout (%s); "+
					"accepted for a manifest written before the flat switch (canonical now: %s)",
					label, legacyObject, expectedObject))
		}

		objectPath := ""
		if declaredIsString && (declaredObject == expectedObject || declaredObject == legacyObject) {
			objectPath, err = fileio.Resolve(root, declaredObject)
			if err != nil {
				return report, fmt.Errorf("%s: unsafe object path %s: %w",
					label, declaredObject, err)
			}
		}
		if objectPath == "" || !isRegularFile(objectPath) {
			report.Failures = append(report.Failures,
				fmt.Sprintf("%s: missing object %s", label, pyStr(declaredValue)))
			continue
		}
		actual, err := digest.HashFile(objectPath)
		if err != nil {
			return report, err
		}
		checked++
		if actual.SHA256 != artifact {
			report.Failures = append(report.Failures,
				fmt.Sprintf("%s: object %s hashes to %s, expected %s",
					label, expectedObject, actual.SHA256, artifact))
		}
		if _, listed := checksumDigests[artifact]; !listed {
			report.Failures = append(report.Failures,
				fmt.Sprintf("%s: artifact %s is not listed in %s", label, artifact, checksumsName))
		}
	}

	for _, orphan := range sortedSetDifference(checksumDigests, manifestDigests) {
		report.Failures = append(report.Failures,
			fmt.Sprintf("%s lists %s but no manifest entry references it", checksumsName, orphan))
	}
	for _, missing := range sortedSetDifference(manifestDigests, checksumDigests) {
		report.Failures = append(report.Failures,
			fmt.Sprintf("%s does not list %s, which the manifest names", checksumsName, missing))
	}

	report.CheckedObjects = checked
	report.OK = len(report.Failures) == 0
	return report, nil
}

func validateAssetVersion(value string) error {
	for _, marker := range []string{"+", "-assets-"} {
		if strings.Contains(value, marker) {
			return fmt.Errorf(
				"asset_version %s contains %s: client and assets versions are independent axes; "+
					"never combine them (e.g. '9.0.200+1077100' is invalid)",
				pyReprString(value), pyReprString(marker))
		}
	}
	if !assetVersionRE.MatchString(value) {
		return fmt.Errorf("asset_version %s must be digits only (e.g. '1077100')",
			pyReprString(value))
	}
	return nil
}

func validateCommit(value *jsonValue, fieldName string) string {
	text := strings.ToLower(pyStrip(pyStr(value)))
	if hex40Pattern.MatchString(text) {
		return ""
	}
	return fmt.Sprintf("%s must be a 40-char hex commit sha; got %s",
		fieldName, pyRepr(value))
}

func validateCIRunID(value *jsonValue) string {
	if value == nil || value.kind == jsonNull {
		return ""
	}
	text := pyStrip(pyStr(value))
	if text == "" {
		return ""
	}
	for _, marker := range []string{"+", "-assets-"} {
		if strings.Contains(text, marker) {
			return fmt.Sprintf(
				"ci_run_id %s contains %s: a run identity is never a version string",
				pyRepr(value), pyReprString(marker))
		}
	}
	if !ciRunIDPattern.MatchString(text) {
		return fmt.Sprintf("ci_run_id %s must be digits, optionally as '<run>.<attempt>'",
			pyRepr(value))
	}
	return ""
}

func parseChecksums(text string, report *Report) (map[string]struct{}, bool) {
	lines := pythonSplitLines(text)
	digests := map[string]struct{}{}
	legacyListing := false
	for index, line := range lines {
		number := index + 1
		if pyStrip(line) == "" {
			continue
		}
		digestValue, rel, ok := splitWhitespaceOnce(line)
		if !ok {
			report.Failures = append(report.Failures,
				fmt.Sprintf("checksums line %d is malformed: %s", number, pyReprString(line)))
			continue
		}
		digestValue = pyStrip(digestValue)
		rel = pyStrip(rel)
		if !hex64Pattern.MatchString(digestValue) {
			report.Failures = append(report.Failures,
				fmt.Sprintf("checksums line %d has a non-sha256 digest: %s",
					number, pyReprString(digestValue)))
			continue
		}
		if !strings.HasPrefix(rel, objectsPathPrefix) {
			report.Failures = append(report.Failures,
				fmt.Sprintf("checksums line %d does not point into %s: %s",
					number, objectsPathPrefix, pyReprString(rel)))
			continue
		}
		if purePosixName(rel) != digestValue {
			report.Failures = append(report.Failures,
				fmt.Sprintf("checksums line %d: digest %s does not match path %s",
					number, digestValue, pyReprString(rel)))
		}
		if rel == legacyObjectPath(digestValue) {
			legacyListing = true
		}
		digests[digestValue] = struct{}{}
	}
	return digests, legacyListing
}

func canonicalObjectPath(value string) string {
	return objectsPathPrefix + value
}

func legacyObjectPath(value string) string {
	return objectsPathPrefix + value[:2] + "/" + value
}

func sortedSetDifference(left, right map[string]struct{}) []string {
	values := make([]string, 0)
	for value := range left {
		if _, found := right[value]; !found {
			values = append(values, value)
		}
	}
	sort.Strings(values)
	return values
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func rejectHint(value *jsonValue) string {
	if text, ok := jsonString(value); ok {
		if hint, found := rejectHints[text]; found {
			return hint
		}
	}
	return "see the design document"
}

func jsonString(value *jsonValue) (string, bool) {
	if value == nil || value.kind != jsonStringKind {
		return "", false
	}
	return value.text, true
}

func jsonStringEquals(value *jsonValue, wanted string) bool {
	text, ok := jsonString(value)
	return ok && text == wanted
}

func jsonStringIn(value *jsonValue, allowed []string) bool {
	text, ok := jsonString(value)
	if !ok {
		return false
	}
	for _, candidate := range allowed {
		if text == candidate {
			return true
		}
	}
	return false
}

func jsonTruthy(value *jsonValue) bool {
	if value == nil {
		return false
	}
	switch value.kind {
	case jsonNull:
		return false
	case jsonBool:
		return value.boolean
	case jsonStringKind:
		return value.text != ""
	case jsonNumber:
		if strings.ContainsAny(value.number.String(), ".eE") {
			number, err := strconv.ParseFloat(value.number.String(), 64)
			return err == nil && number != 0
		}
		var number big.Int
		_, ok := number.SetString(value.number.String(), 10)
		return !ok || number.Sign() != 0
	case jsonArray:
		return len(value.array) != 0
	case jsonObject:
		return len(value.object) != 0
	default:
		return false
	}
}

const (
	jsonNull byte = iota
	jsonBool
	jsonStringKind
	jsonNumber
	jsonArray
	jsonObject
)

type jsonField struct {
	name  string
	value *jsonValue
}

type jsonValue struct {
	kind    byte
	boolean bool
	text    string
	number  json.Number
	array   []*jsonValue
	object  []jsonField
}

func (value *jsonValue) get(name string) *jsonValue {
	if value == nil || value.kind != jsonObject {
		return nil
	}
	for _, field := range value.object {
		if field.name == name {
			return field.value
		}
	}
	return nil
}

var errExtraJSONData = errors.New("extra data")

func decodeJSONDocument(raw []byte) (*jsonValue, error) {
	if !utf8.Valid(raw) {
		return nil, errors.New("invalid utf-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := decodeJSONValue(decoder)
	if err != nil {
		return nil, err
	}
	if _, err = decoder.Token(); err == nil {
		return nil, errExtraJSONData
	} else if !errors.Is(err, io.EOF) {
		return nil, err
	}
	return value, nil
}

func decodeJSONValue(decoder *json.Decoder) (*jsonValue, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch value := token.(type) {
	case nil:
		return &jsonValue{kind: jsonNull}, nil
	case bool:
		return &jsonValue{kind: jsonBool, boolean: value}, nil
	case string:
		return &jsonValue{kind: jsonStringKind, text: value}, nil
	case json.Number:
		return &jsonValue{kind: jsonNumber, number: value}, nil
	case json.Delim:
		switch value {
		case '{':
			result := &jsonValue{kind: jsonObject}
			for decoder.More() {
				keyToken, err := decoder.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyToken.(string)
				if !ok {
					return nil, errors.New("object key is not a string")
				}
				fieldValue, err := decodeJSONValue(decoder)
				if err != nil {
					return nil, err
				}
				result.setField(key, fieldValue)
			}
			if closing, err := decoder.Token(); err != nil {
				return nil, err
			} else if closing != json.Delim('}') {
				return nil, errors.New("unterminated JSON object")
			}
			return result, nil
		case '[':
			result := &jsonValue{kind: jsonArray}
			for decoder.More() {
				item, err := decodeJSONValue(decoder)
				if err != nil {
					return nil, err
				}
				result.array = append(result.array, item)
			}
			if closing, err := decoder.Token(); err != nil {
				return nil, err
			} else if closing != json.Delim(']') {
				return nil, errors.New("unterminated JSON array")
			}
			return result, nil
		}
	}
	return nil, fmt.Errorf("unsupported JSON token %T", token)
}

func (value *jsonValue) setField(name string, fieldValue *jsonValue) {
	for index := range value.object {
		if value.object[index].name == name {
			value.object[index].value = fieldValue
			return
		}
	}
	value.object = append(value.object, jsonField{name: name, value: fieldValue})
}

func pythonJSONError(err error) string {
	if errors.Is(err, errExtraJSONData) {
		return "Extra data"
	}
	return err.Error()
}

func pyStr(value *jsonValue) string {
	if value != nil && value.kind == jsonStringKind {
		return value.text
	}
	return pyRepr(value)
}

func pyRepr(value *jsonValue) string {
	if value == nil {
		return "None"
	}
	switch value.kind {
	case jsonNull:
		return "None"
	case jsonBool:
		if value.boolean {
			return "True"
		}
		return "False"
	case jsonStringKind:
		return pyReprString(value.text)
	case jsonNumber:
		return pyNumberRepr(value.number)
	case jsonArray:
		items := make([]string, len(value.array))
		for index, item := range value.array {
			items[index] = pyRepr(item)
		}
		return "[" + strings.Join(items, ", ") + "]"
	case jsonObject:
		items := make([]string, len(value.object))
		for index, field := range value.object {
			items[index] = pyReprString(field.name) + ": " + pyRepr(field.value)
		}
		return "{" + strings.Join(items, ", ") + "}"
	default:
		return "None"
	}
}

func pyNumberRepr(number json.Number) string {
	raw := number.String()
	if !strings.ContainsAny(raw, ".eE") {
		var integer big.Int
		if _, ok := integer.SetString(raw, 10); ok {
			return integer.String()
		}
		return raw
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil && !math.IsInf(value, 0) {
		return raw
	}
	switch {
	case math.IsInf(value, 1):
		return "inf"
	case math.IsInf(value, -1):
		return "-inf"
	case math.IsNaN(value):
		return "nan"
	}
	exponent := 0
	if value != 0 {
		normalized := strconv.FormatFloat(value, 'e', -1, 64)
		if split := strings.LastIndexByte(normalized, 'e'); split >= 0 {
			exponent, _ = strconv.Atoi(normalized[split+1:])
		}
	}
	if exponent < -4 || exponent >= 16 {
		return strconv.FormatFloat(value, 'e', -1, 64)
	}
	text := strconv.FormatFloat(value, 'f', -1, 64)
	if !strings.ContainsRune(text, '.') {
		text += ".0"
	}
	return text
}

func pyReprString(value string) string {
	quote := byte('\'')
	if strings.ContainsRune(value, '\'') && !strings.ContainsRune(value, '"') {
		quote = '"'
	}
	var output strings.Builder
	output.WriteByte(quote)
	for _, r := range value {
		switch r {
		case '\\':
			output.WriteString(`\\`)
		case '\n':
			output.WriteString(`\n`)
		case '\r':
			output.WriteString(`\r`)
		case '\t':
			output.WriteString(`\t`)
		default:
			if byte(r) == quote && r < utf8.RuneSelf {
				output.WriteByte('\\')
				output.WriteByte(quote)
			} else if unicode.IsPrint(r) {
				output.WriteRune(r)
			} else if r <= 0xff {
				fmt.Fprintf(&output, `\x%02x`, r)
			} else if r <= 0xffff {
				fmt.Fprintf(&output, `\u%04x`, r)
			} else {
				fmt.Fprintf(&output, `\U%08x`, r)
			}
		}
	}
	output.WriteByte(quote)
	return output.String()
}

func pythonSplitLines(value string) []string {
	if value == "" {
		return nil
	}
	runes := []rune(value)
	lines := make([]string, 0)
	start := 0
	for index := 0; index < len(runes); index++ {
		if !pythonLineSeparator(runes[index]) {
			continue
		}
		lines = append(lines, string(runes[start:index]))
		if runes[index] == '\r' && index+1 < len(runes) && runes[index+1] == '\n' {
			index++
		}
		start = index + 1
	}
	if start < len(runes) {
		lines = append(lines, string(runes[start:]))
	}
	return lines
}

func pythonLineSeparator(value rune) bool {
	switch value {
	case '\n', '\r', '\v', '\f', '\x1c', '\x1d', '\x1e', '\x85', '\u2028', '\u2029':
		return true
	default:
		return false
	}
}

func splitWhitespaceOnce(value string) (string, string, bool) {
	index := 0
	for index < len(value) {
		r, size := utf8.DecodeRuneInString(value[index:])
		if !isPythonSpace(r) {
			break
		}
		index += size
	}
	firstStart := index
	for index < len(value) {
		r, size := utf8.DecodeRuneInString(value[index:])
		if isPythonSpace(r) {
			break
		}
		index += size
	}
	if index == firstStart {
		return "", "", false
	}
	first := value[firstStart:index]
	for index < len(value) {
		r, size := utf8.DecodeRuneInString(value[index:])
		if !isPythonSpace(r) {
			break
		}
		index += size
	}
	if index == len(value) {
		return "", "", false
	}
	return first, pyStrip(value[index:]), true
}

func pyStrip(value string) string {
	return strings.TrimFunc(value, isPythonSpace)
}

func isPythonSpace(value rune) bool {
	return unicode.IsSpace(value) || (value >= '\x1c' && value <= '\x1f')
}

// PurePosixPath collapses empty and "." components, but retains ".." as a
// path component. Its .name property therefore differs from path.Base for a
// path ending in "..".
func purePosixName(value string) string {
	components := strings.Split(value, "/")
	filtered := make([]string, 0, len(components))
	for _, component := range components {
		if component == "" || component == "." {
			continue
		}
		filtered = append(filtered, component)
	}
	if len(filtered) == 0 {
		return "."
	}
	return filtered[len(filtered)-1]
}
