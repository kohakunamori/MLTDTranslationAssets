// Package command is the machine-readable boundary shared by the standalone
// CLI and Python's persistent compatibility adapter.
package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"mltd.local/assetcli/internal/cas"
	"mltd.local/assetcli/internal/digest"
	"mltd.local/assetcli/internal/generated"
	"mltd.local/assetcli/internal/mirror"
	"mltd.local/assetcli/internal/pack"
	"mltd.local/assetcli/internal/r2"
)

const MaxRequestBytes = 16 * 1024 * 1024

type Request struct {
	Command   string          `json:"command"`
	Arguments json.RawMessage `json:"arguments"`
}
type Failure struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}
type Response struct {
	OK     bool     `json:"ok"`
	Result any      `json:"result,omitempty"`
	Error  *Failure `json:"error,omitempty"`
}

func decode(raw []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return fmt.Errorf("invalid command arguments: %w", err)
	}
	if decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("unexpected trailing command arguments")
	}
	return nil
}

func Execute(ctx context.Context, request Request) Response {
	value, err := run(ctx, request)
	if err == nil {
		return Response{OK: true, Result: value}
	}
	kind := "validation"
	var classified interface{ Kind() string }
	if errors.As(err, &classified) {
		kind = classified.Kind()
	} else if os.IsNotExist(err) {
		kind = "not_found"
	}
	return Response{Error: &Failure{kind, err.Error()}}
}

func run(ctx context.Context, request Request) (any, error) {
	if len(request.Arguments) > MaxRequestBytes {
		return nil, fmt.Errorf("command arguments are too large")
	}
	switch request.Command {
	case "hash-files":
		var args struct {
			Paths   []string `json:"paths"`
			Workers int      `json:"workers"`
		}
		if err := decode(request.Arguments, &args); err != nil {
			return nil, err
		}
		return digest.HashFiles(ctx, args.Paths, args.Workers)
	case "cas-put":
		var args struct {
			Root   string `json:"root"`
			Source string `json:"source"`
		}
		if err := decode(request.Arguments, &args); err != nil {
			return nil, err
		}
		if args.Root == "" || args.Source == "" {
			return nil, fmt.Errorf("cas-put requires root and source")
		}
		return cas.Put(args.Root, args.Source)
	case "pack-build":
		var args struct {
			Sources []pack.Source `json:"sources"`
			OutDir  string        `json:"out_dir"`
			Limits  *pack.Limits  `json:"limits"`
		}
		if err := decode(request.Arguments, &args); err != nil {
			return nil, err
		}
		if args.OutDir == "" {
			return nil, fmt.Errorf("pack-build requires out_dir")
		}
		limits := pack.DefaultLimits()
		if args.Limits != nil {
			limits = *args.Limits
		}
		return pack.Build(args.Sources, args.OutDir, limits)
	case "generated-verify":
		var args struct {
			Root         string `json:"root"`
			AssetVersion string `json:"asset_version"`
		}
		if err := decode(request.Arguments, &args); err != nil {
			return nil, err
		}
		if args.Root == "" {
			return nil, fmt.Errorf("generated-verify requires root")
		}
		return generated.Verify(args.Root, args.AssetVersion)
	case "mirror-validate":
		var args struct {
			Document     any     `json:"document"`
			AssetVersion string  `json:"asset_version"`
			ExpectedHead *string `json:"expected_head_commit"`
		}
		if err := decode(request.Arguments, &args); err != nil {
			return nil, err
		}
		return mirror.ValidateManifest(args.Document, args.AssetVersion, args.ExpectedHead), nil
	case "mirror-verify":
		var args struct {
			Document  any    `json:"document"`
			Root      string `json:"root"`
			Checksums string `json:"checksums_text"`
		}
		if err := decode(request.Arguments, &args); err != nil {
			return nil, err
		}
		if args.Root == "" {
			return nil, fmt.Errorf("mirror-verify requires root")
		}
		return mirror.VerifyObjects(args.Document, args.Root, args.Checksums)
	case "r2-diff":
		var args struct {
			Sources   []r2.Source      `json:"sources"`
			Inventory map[string]int64 `json:"inventory"`
			Workers   int              `json:"workers"`
		}
		if err := decode(request.Arguments, &args); err != nil {
			return nil, err
		}
		return r2.Diff(ctx, args.Sources, args.Inventory, args.Workers)
	case "r2-prune-plan":
		var args struct {
			Versions  []string         `json:"versions"`
			Keep      []string         `json:"keep"`
			Inventory map[string]int64 `json:"inventory"`
		}
		if err := decode(request.Arguments, &args); err != nil {
			return nil, err
		}
		return r2.Prune(args.Versions, args.Keep, args.Inventory)
	case "r2-sync", "r2-request", "r2-batch":
		var args struct {
			Endpoint string         `json:"endpoint"`
			Token    string         `json:"token"`
			Sources  []r2.Source    `json:"sources"`
			Workers  int            `json:"workers"`
			Key      string         `json:"key"`
			Path     string         `json:"path"`
			Put      bool           `json:"put"`
			Items    []r2.BatchItem `json:"items"`
		}
		if err := decode(request.Arguments, &args); err != nil {
			return nil, err
		}
		if args.Token == "" {
			args.Token = os.Getenv("R2_PUBLISH_TOKEN")
		}
		client, err := r2.NewClient(args.Endpoint, args.Token)
		if err != nil {
			return nil, err
		}
		defer client.Close()
		if request.Command == "r2-sync" {
			return client.Sync(ctx, args.Sources, args.Workers)
		}
		if request.Command == "r2-request" {
			return client.RequestOnce(ctx, args.Key, args.Path, args.Put)
		}
		if err := client.DownloadBatchOnce(ctx, args.Items); err != nil {
			return nil, err
		}
		return map[string]bool{"downloaded": true}, nil
	default:
		return nil, fmt.Errorf("unknown command: %s", request.Command)
	}
}

func ReadRequest(reader io.Reader) (Request, error) {
	raw, err := io.ReadAll(io.LimitReader(reader, MaxRequestBytes+1))
	if err != nil {
		return Request{}, err
	}
	if len(raw) > MaxRequestBytes {
		return Request{}, fmt.Errorf("request is too large")
	}
	var request Request
	if err = decode(raw, &request); err != nil {
		return request, err
	}
	return request, nil
}
