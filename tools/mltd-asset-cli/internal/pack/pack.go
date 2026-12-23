// Package pack deterministically groups verified small immutable objects into
// content-addressed byte concatenation packs.
package pack

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"

	"mltd.local/assetcli/internal/digest"
	"mltd.local/assetcli/internal/fileio"
)

const (
	defaultMaxMemberBytes int64 = 256 * 1024
	defaultTargetBytes    int64 = 1024 * 1024
	defaultBuckets        int   = 128
	maxBuckets            int   = 256
)

type Source struct {
	Digest string `json:"digest"`
	Path   string `json:"path"`
	Size   int64  `json:"size"`
}

type Limits struct {
	MaxMemberBytes int64 `json:"max_member_bytes"`
	TargetBytes    int64 `json:"target_bytes"`
	Buckets        int   `json:"buckets,omitempty"`
}

// Pin is encoded as [packDigest, byteOffset].
type Pin [2]any

type Result struct {
	PackedObjects map[string]Pin   `json:"packed_objects"`
	PackSizes     map[string]int64 `json:"pack_sizes"`

	files map[string]string
}

func DefaultLimits() Limits {
	return Limits{
		MaxMemberBytes: defaultMaxMemberBytes,
		TargetBytes:    defaultTargetBytes,
		Buckets:        defaultBuckets,
	}
}

func bucketIndex(hexDigest string, buckets int) (int, error) {
	firstByte, err := strconv.ParseUint(hexDigest[:2], 16, 8)
	if err != nil {
		return 0, fmt.Errorf("invalid digest prefix %q: %w", hexDigest, err)
	}
	return (int(firstByte) * buckets) >> 8, nil
}

func emptyResult() Result {
	return Result{
		PackedObjects: make(map[string]Pin),
		PackSizes:     make(map[string]int64),
		files:         make(map[string]string),
	}
}

func validateLimits(limits Limits) error {
	if limits.MaxMemberBytes <= 0 {
		return fmt.Errorf("max_member_bytes must be positive")
	}
	if limits.MaxMemberBytes > defaultMaxMemberBytes {
		return fmt.Errorf("max_member_bytes exceeds hard maximum %d", defaultMaxMemberBytes)
	}
	if limits.TargetBytes <= 0 {
		return fmt.Errorf("target_bytes must be positive")
	}
	if limits.TargetBytes > defaultTargetBytes {
		return fmt.Errorf("target_bytes exceeds hard maximum %d", defaultTargetBytes)
	}
	if limits.MaxMemberBytes > limits.TargetBytes {
		return fmt.Errorf("max_member_bytes must not exceed target_bytes")
	}
	if limits.Buckets < 1 || limits.Buckets > maxBuckets {
		return fmt.Errorf("buckets must be between 1 and %d", maxBuckets)
	}
	return nil
}

func uniqueSources(sources []Source) ([]Source, error) {
	byDigest := make(map[string]Source, len(sources))
	for _, source := range sources {
		if !digest.Valid(source.Digest) {
			return nil, fmt.Errorf("invalid source digest %q", source.Digest)
		}
		if source.Size < 0 {
			return nil, fmt.Errorf("source %s has negative size", source.Digest)
		}
		previous, exists := byDigest[source.Digest]
		if exists {
			if previous.Path != source.Path || previous.Size != source.Size {
				return nil, fmt.Errorf("conflicting duplicate source %s", source.Digest)
			}
			continue
		}
		byDigest[source.Digest] = source
	}
	result := make([]Source, 0, len(byDigest))
	for _, source := range byDigest {
		result = append(result, source)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Digest < result[j].Digest
	})
	return result, nil
}

func appendVerified(destination *os.File, source Source, buffer []byte) error {
	incoming, err := os.Open(source.Path)
	if err != nil {
		return fmt.Errorf("open source %s: %w", source.Digest, err)
	}
	defer incoming.Close()
	before, err := incoming.Stat()
	if err != nil {
		return err
	}
	if !before.Mode().IsRegular() || before.Size() != source.Size {
		return fmt.Errorf("source changed before packing: %s", source.Digest)
	}

	hash := sha256.New()
	written, err := io.CopyBuffer(
		io.MultiWriter(destination, hash),
		io.LimitReader(incoming, source.Size+1),
		buffer,
	)
	if err != nil {
		return fmt.Errorf("copy source %s: %w", source.Digest, err)
	}
	if written != source.Size {
		return fmt.Errorf("source size changed for %s: expected %d, copied %d", source.Digest, source.Size, written)
	}
	if actual := hex.EncodeToString(hash.Sum(nil)); actual != source.Digest {
		return fmt.Errorf("source digest changed for %s: got %s", source.Digest, actual)
	}
	after, err := incoming.Stat()
	if err != nil {
		return err
	}
	if after.Size() != source.Size || !before.ModTime().Equal(after.ModTime()) {
		return fmt.Errorf("source changed while packing: %s", source.Digest)
	}
	return nil
}

type memberPin struct {
	digest string
	offset int64
}

type stagedPack struct {
	digest  string
	size    int64
	path    string
	members []memberPin
}

func Build(sources []Source, outDir string, limits Limits) (Result, error) {
	result := emptyResult()
	if limits.Buckets == 0 {
		limits.Buckets = defaultBuckets
	}
	if err := validateLimits(limits); err != nil {
		return result, err
	}
	unique, err := uniqueSources(sources)
	if err != nil {
		return result, err
	}

	eligible := make([]Source, 0, len(unique))
	for _, source := range unique {
		if source.Size > 0 && source.Size <= limits.MaxMemberBytes {
			eligible = append(eligible, source)
		}
	}
	if len(eligible) < 2 {
		return result, nil
	}
	if outDir == "" {
		return result, fmt.Errorf("output directory must not be empty")
	}

	stagingDir, err := os.MkdirTemp("", "mltd-asset-packs-")
	if err != nil {
		return result, fmt.Errorf("create pack staging directory: %w", err)
	}
	defer os.RemoveAll(stagingDir)

	staged := make([]stagedPack, 0)
	var current *os.File
	var currentPath string
	var currentSize int64
	var currentMembers []memberPin
	defer func() {
		if current != nil {
			_ = current.Close()
		}
	}()

	flush := func() error {
		if current == nil {
			return nil
		}
		file := current
		current = nil
		if err := file.Sync(); err != nil {
			_ = file.Close()
			return fmt.Errorf("sync staged pack: %w", err)
		}
		if err := file.Close(); err != nil {
			return fmt.Errorf("close staged pack: %w", err)
		}
		value, err := digest.HashFile(currentPath)
		if err != nil {
			return fmt.Errorf("hash staged pack: %w", err)
		}
		if value.Size != currentSize {
			return fmt.Errorf("staged pack size changed: expected %d, got %d", currentSize, value.Size)
		}
		staged = append(staged, stagedPack{
			digest:  value.SHA256,
			size:    value.Size,
			path:    currentPath,
			members: append([]memberPin(nil), currentMembers...),
		})
		currentPath = ""
		currentSize = 0
		currentMembers = nil
		return nil
	}

	bucketed := make([][]Source, limits.Buckets)
	for _, source := range eligible {
		bucket, err := bucketIndex(source.Digest, limits.Buckets)
		if err != nil {
			return result, err
		}
		bucketed[bucket] = append(bucketed[bucket], source)
	}

	buffer := make([]byte, digest.BufferBytes)
	for _, group := range bucketed {
		if len(group) == 0 {
			continue
		}
		for _, source := range group {
			if current != nil && currentSize+source.Size > limits.TargetBytes {
				if err := flush(); err != nil {
					return result, err
				}
			}
			if current == nil {
				file, err := os.CreateTemp(stagingDir, "pack-*.bin")
				if err != nil {
					return result, fmt.Errorf("create staged pack: %w", err)
				}
				current = file
				currentPath = file.Name()
			}

			offset := currentSize
			if err := appendVerified(current, source, buffer); err != nil {
				return result, err
			}
			currentMembers = append(currentMembers, memberPin{digest: source.Digest, offset: offset})
			currentSize += source.Size
		}
		if err := flush(); err != nil {
			return result, err
		}
	}

	sort.Slice(staged, func(i, j int) bool {
		return staged[i].digest < staged[j].digest
	})
	for _, item := range staged {
		for _, member := range item.members {
			result.PackedObjects[member.digest] = Pin{item.digest, member.offset}
		}
		result.PackSizes[item.digest] = item.size

		incoming, err := os.Open(item.path)
		if err != nil {
			return result, fmt.Errorf("open finalized pack %s: %w", item.digest, err)
		}
		_, publishErr := fileio.Publish(outDir, item.digest, item.digest, incoming)
		closeErr := incoming.Close()
		if publishErr != nil {
			return result, fmt.Errorf("publish pack %s: %w", item.digest, publishErr)
		}
		if closeErr != nil {
			return result, fmt.Errorf("close finalized pack %s: %w", item.digest, closeErr)
		}
		result.files[item.digest] = filepath.Join(outDir, item.digest)
	}
	return result, nil
}
