package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFlowCheck(t *testing.T) {
	t.Setenv("LOUPE_URL", "://invalid")
	const secret = "sensitive-marker"
	t.Setenv("FLOW_PASSWORD", secret)
	good := "../../internal/flow/testdata/signin.yaml"
	bad := "../../internal/flow/testdata/bad.yaml"
	dir := t.TempDir()
	files := []string{bad, good}
	for i, step := range []string{"button: ${FLOW_PASSWORD}", "openURL: '${FLOW_PASSWORD}:'", "text: *" + secret, secret + ": invalid", "text: ${FLOW_PASSWORD}"} {
		file := filepath.Join(dir, string(rune('a'+i))+".yaml")
		if err := os.WriteFile(file, []byte("version: 1\nsecrets: [FLOW_PASSWORD]\nname: ${FLOW_PASSWORD}\nsteps:\n - "+step), 0600); err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	var out, diag bytes.Buffer
	got := runFlow(append([]string{"check"}, files...), &out, &diag)
	if got != 2 || !strings.Contains(diag.String(), "bad.yaml:line 9") ||
		!strings.Contains(out.String(), "signin.yaml") || !strings.Contains(out.String(), "e.yaml") ||
		!strings.Contains(diag.String(), "•••") || strings.Contains(out.String()+diag.String(), secret) {
		t.Fatalf("exit %d, output %q, diagnostics %q", got, out.String(), diag.String())
	}
	for _, tc := range []struct {
		args []string
		code int
	}{
		{nil, 2},
		{[]string{"run", good}, 2},
		{[]string{"check"}, 2},
		{[]string{"check", "--unknown"}, 2},
		{[]string{"check", good}, 0},
		{[]string{"check", "missing.yaml"}, 2},
		{[]string{"check", "-h"}, 0},
	} {
		if got := runFlow(tc.args, &out, &diag); got != tc.code {
			t.Errorf("%v: exit %d", tc.args, got)
		}
	}
}
