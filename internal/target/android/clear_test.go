package android

import (
	"context"
	"strings"
	"testing"
)

func TestClearPackage(t *testing.T) {
	var cmd, reply string
	sh := func(ctx context.Context, args ...string) (string, error) {
		cmd = strings.Join(args, " ")
		return reply, nil
	}
	if clearPackage(t.Context(), sh, "bad;echo hi") == nil || cmd != "" {
		t.Fatal(cmd)
	}
	reply = "Failed"
	if clearPackage(t.Context(), sh, "dev.example.app") == nil {
		t.Fatal("ignored failure")
	}
	reply = "Success\n"
	if err := clearPackage(t.Context(), sh, "dev.example.app"); err != nil || cmd != "pm clear 'dev.example.app'" {
		t.Fatal(cmd, err)
	}
}
