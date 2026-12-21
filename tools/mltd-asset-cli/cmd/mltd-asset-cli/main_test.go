package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestMachineCommandsAndServeRecovery(t *testing.T) {
	for _, test := range []struct {
		args  []string
		input string
		exit  int
		ok    bool
	}{
		{[]string{"hash-files"}, `{"paths":[],"workers":2}`, 0, true},
		{[]string{"hash-files"}, `{"paths":[],"workers":65}`, 1, false},
		{[]string{"cas-put"}, `{"root":"","source":"anything"}`, 1, false},
		{[]string{"r2-prune-plan"}, `{"versions":["100"],"keep":[],"inventory":{}}`, 0, true},
		{[]string{"unknown"}, `{}`, 1, false},
	} {
		var out, diagnostics bytes.Buffer
		if exit := run(test.args, strings.NewReader(test.input), &out, &diagnostics); exit != test.exit {
			t.Fatal(exit, diagnostics.String())
		}
		var envelope struct {
			OK bool `json:"ok"`
		}
		if err := json.Unmarshal(out.Bytes(), &envelope); err != nil || envelope.OK != test.ok {
			t.Fatal(out.String(), err)
		}
	}
	var out, diagnostics bytes.Buffer
	input := "invalid JSON\n" + `{"command":"hash-files","arguments":{"paths":[]}}` + "\n"
	if exit := run([]string{"serve"}, strings.NewReader(input), &out, &diagnostics); exit != 0 {
		t.Fatal(exit, diagnostics.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatal(out.String())
	}
	for i, line := range lines {
		var result struct {
			OK bool `json:"ok"`
		}
		if json.Unmarshal([]byte(line), &result) != nil || result.OK != (i == 1) {
			t.Fatal(lines)
		}
	}
}

func TestCredentialErrorsDoNotEchoCredentials(t *testing.T) {
	secret := "fixture-private-credential"
	var out, diagnostics bytes.Buffer
	input, _ := json.Marshal(map[string]any{"endpoint": "http://example.invalid", "token": secret, "key": "inventory?prefix=objects%2Fsha256%2F"})
	if exit := run([]string{"r2-request"}, bytes.NewReader(input), &out, &diagnostics); exit != 1 {
		t.Fatal("unsafe endpoint accepted")
	}
	if strings.Contains(out.String()+diagnostics.String(), secret) {
		t.Fatal("credential leaked")
	}
}
