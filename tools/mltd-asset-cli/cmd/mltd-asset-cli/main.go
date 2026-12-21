package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"mltd.local/assetcli/internal/command"
)

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

func run(args []string, input io.Reader, output, diagnostics io.Writer) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "help" {
		fmt.Fprintln(diagnostics, "mltd-asset-cli <hash-files|cas-put|pack-build|generated-verify|mirror-validate|mirror-verify|r2-diff|r2-sync|r2-prune-plan|r2-request|r2-batch> [--request FILE]\nRead JSON arguments from stdin or a request file. 'serve' reads JSON command/arguments lines. R2 prune only produces a dry-run plan.")
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	encoder := json.NewEncoder(output)
	encoder.SetEscapeHTML(false)
	if args[0] == "serve" {
		if len(args) != 1 {
			fmt.Fprintln(diagnostics, "serve accepts no flags")
			return 2
		}
		scanner := bufio.NewScanner(input)
		scanner.Buffer(make([]byte, 64*1024), command.MaxRequestBytes)
		for scanner.Scan() {
			request, err := command.ReadRequest(bytes.NewReader(scanner.Bytes()))
			response := command.Response{}
			if err != nil {
				response.Error = &command.Failure{Kind: "validation", Message: err.Error()}
			} else {
				response = command.Execute(context.Background(), request)
			}
			if encoder.Encode(response) != nil {
				return 1
			}
		}
		if scanner.Err() != nil {
			fmt.Fprintln(diagnostics, "invalid or oversized request line")
			return 1
		}
		return 0
	}
	if len(args) == 3 && args[1] == "--request" {
		file, err := os.Open(args[2])
		if err != nil {
			fmt.Fprintln(diagnostics, err)
			return 1
		}
		defer file.Close()
		input = file
	} else if len(args) != 1 {
		fmt.Fprintln(diagnostics, "expected command [--request FILE]")
		return 2
	}
	raw, err := io.ReadAll(io.LimitReader(input, command.MaxRequestBytes+1))
	if err != nil || len(raw) > command.MaxRequestBytes {
		fmt.Fprintln(diagnostics, "invalid or oversized request")
		return 1
	}
	response := command.Execute(context.Background(), command.Request{Command: args[0], Arguments: raw})
	if encoder.Encode(response) != nil {
		return 1
	}
	if !response.OK {
		return 1
	}
	return 0
}
