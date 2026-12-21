package cas

import (
	"fmt"
	"os"

	"mltd.local/assetcli/internal/digest"
	"mltd.local/assetcli/internal/fileio"
)

type Object struct {
	Digest     string `json:"digest"`
	ObjectPath string `json:"object_path"`
	Size       int64  `json:"size"`
	Deduped    bool   `json:"deduped"`
}

func Put(root, source string) (Object, error) {
	value, err := digest.HashFile(source)
	if err != nil {
		return Object{}, err
	}
	if value.Size == 0 {
		return Object{}, fmt.Errorf("refusing to store an empty file: %s", source)
	}
	rel := "objects/sha256/" + value.SHA256
	target, err := fileio.Resolve(root, rel)
	if err != nil {
		return Object{}, err
	}
	result := Object{value.SHA256, rel, value.Size, false}
	if _, err = os.Stat(target); err == nil {
		existing, err := digest.HashFile(target)
		if err != nil {
			return Object{}, err
		}
		if existing.SHA256 != value.SHA256 {
			return Object{}, fmt.Errorf("store is corrupt: %s hashes to %s; refusing to overwrite", rel, existing.SHA256)
		}
		result.Deduped = true
		return result, nil
	} else if !os.IsNotExist(err) {
		return Object{}, err
	}
	// Adopt a legacy shard only after verifying it. A corrupt legacy object may
	// not become a newly published flat object.
	legacy, err := fileio.Resolve(root, "objects/sha256/"+value.SHA256[:2]+"/"+value.SHA256)
	if err != nil {
		return Object{}, err
	}
	if _, err = os.Stat(legacy); err == nil {
		existing, err := digest.HashFile(legacy)
		if err != nil {
			return Object{}, err
		}
		if existing.SHA256 != value.SHA256 {
			return Object{}, fmt.Errorf("store is corrupt: legacy object %s hashes to %s; refusing to adopt", value.SHA256, existing.SHA256)
		}
		source = legacy
		result.Deduped = true
	} else if !os.IsNotExist(err) {
		return Object{}, err
	}
	input, err := os.Open(source)
	if err != nil {
		return Object{}, err
	}
	defer input.Close()
	written, err := fileio.Publish(root, rel, value.SHA256, input)
	if err != nil {
		return Object{}, err
	}
	result.Deduped = result.Deduped || !written
	return result, nil
}
