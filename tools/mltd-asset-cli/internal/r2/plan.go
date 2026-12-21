// Package r2 implements the existing immutable publisher protocol. Planning is
// separate from transport; no operation in this package deletes remote objects.
package r2

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"

	"mltd.local/assetcli/internal/digest"
)

const MaxBatchObjects = 32
const MaxBatchBytes int64 = 4 * 1024 * 1024
const MaxPackBytes int64 = 1024 * 1024
const MaxMemberBytes int64 = 256 * 1024

type Source struct {
	Digest string `json:"digest"`
	Path   string `json:"path"`
	Size   int64  `json:"size"`
}

type Plan struct {
	Upload       []Source `json:"upload"`
	Skipped      []Source `json:"skipped"`
	UploadBytes  int64    `json:"upload_bytes"`
	SkippedBytes int64    `json:"skipped_bytes"`
}

func ValidKey(key string) bool {
	for _, prefix := range []string{"objects/sha256/", "packs/sha256/", "build-cache/sha256/"} {
		if strings.HasPrefix(key, prefix) {
			return digest.Valid(strings.TrimPrefix(key, prefix))
		}
	}
	return false
}

func ValidateInventory(inventory map[string]int64) error {
	for key, size := range inventory {
		if !ValidKey(key) || size < 0 {
			return fmt.Errorf("R2 inventory contains an invalid key or size")
		}
	}
	return nil
}

func Diff(ctx context.Context, sources []Source, inventory map[string]int64, workers int) (Plan, error) {
	result := Plan{Upload: []Source{}, Skipped: []Source{}}
	if err := ValidateInventory(inventory); err != nil {
		return result, err
	}
	unique := map[string]Source{}
	for _, source := range sources {
		if !digest.Valid(source.Digest) || source.Size < 0 || source.Path == "" {
			return result, fmt.Errorf("invalid local object source")
		}
		if old, exists := unique[source.Digest]; exists && old != source {
			return result, fmt.Errorf("conflicting duplicate object source")
		}
		unique[source.Digest] = source
	}
	ordered := make([]Source, 0, len(unique))
	for _, source := range unique {
		ordered = append(ordered, source)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Digest < ordered[j].Digest })
	paths := make([]string, len(ordered))
	for i, source := range ordered {
		paths[i] = source.Path
	}
	hashes, err := digest.HashFiles(ctx, paths, workers)
	if err != nil {
		return result, err
	}
	for i, source := range ordered {
		if hashes[i].SHA256 != source.Digest || hashes[i].Size != source.Size {
			return result, fmt.Errorf("local object has wrong SHA-256 or size: %s", source.Digest)
		}
		key := "objects/sha256/" + source.Digest
		if size, exists := inventory[key]; exists {
			if size != source.Size {
				return result, fmt.Errorf("R2 size mismatch: %s", key)
			}
			result.Skipped = append(result.Skipped, source)
			result.SkippedBytes += source.Size
		} else {
			result.Upload = append(result.Upload, source)
			result.UploadBytes += source.Size
		}
	}
	return result, nil
}

type PruneReport struct {
	RetainedVersions []string `json:"retained_versions"`
	DeleteObjects    int      `json:"delete_objects"`
	DeleteBytes      int64    `json:"delete_bytes"`
	Applied          bool     `json:"applied"`
}
type PrunePlan struct {
	Report     PruneReport `json:"report"`
	RemoveKeys []string    `json:"remove_keys"`
}

// Prune accepts the retention union assembled by the existing publisher,
// including staged overlays, cache chunks and pack pins. It only returns a plan.
func Prune(versions, keep []string, inventory map[string]int64) (PrunePlan, error) {
	result := PrunePlan{Report: PruneReport{RetainedVersions: versions}, RemoveKeys: []string{}}
	if versions == nil {
		result.Report.RetainedVersions = []string{}
	}
	for _, version := range versions {
		if version == "" {
			return result, fmt.Errorf("invalid retained release version")
		}
		for _, c := range version {
			if c < '0' || c > '9' {
				return result, fmt.Errorf("invalid retained release version")
			}
		}
	}
	if err := ValidateInventory(inventory); err != nil {
		return result, err
	}
	set := map[string]bool{}
	missing := 0
	for _, key := range keep {
		if !ValidKey(key) {
			return result, fmt.Errorf("invalid retained object key")
		}
		if !set[key] {
			if _, exists := inventory[key]; !exists {
				missing++
			}
			set[key] = true
		}
	}
	if missing > 0 {
		return result, fmt.Errorf("Refusing GC: %d live objects are missing", missing)
	}
	for key, size := range inventory {
		if !set[key] {
			if size > math.MaxInt64-result.Report.DeleteBytes {
				return result, fmt.Errorf("R2 inventory total size exceeds supported range")
			}
			result.RemoveKeys = append(result.RemoveKeys, key)
			result.Report.DeleteBytes += size
		}
	}
	sort.Strings(result.RemoveKeys)
	result.Report.DeleteObjects = len(result.RemoveKeys)
	return result, nil
}
