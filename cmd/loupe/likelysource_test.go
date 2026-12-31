package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/mcpserver"
)

func TestLikelySourceCommand(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "A.swift"), []byte("Text(\"Porchlight\")\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	run := func(in string, args ...string) (int, string, string) {
		var out, errs strings.Builder
		code := runLikelySource(args, strings.NewReader(in), &out, &errs)
		return code, out.String(), errs.String()
	}

	code, out, errs := run(`{"id":"","text":"Porchlight","desc":"","parentId":""}`)
	var res mcpserver.LikelyResult
	if err := json.Unmarshal([]byte(out), &res); code != 0 || errs != "" || err != nil {
		t.Fatalf("exit %d, %q, %q: %v", code, out, errs, err)
	}
	if len(res.Hits) != 1 || res.Hits[0].File != "A.swift" || res.Hits[0].Line != 1 || res.Partial {
		t.Errorf("result %+v", res)
	}
	if _, out, _ := run(`{"text":"nothing names this"}`); out != `{"hits":[],"partial":false}`+"\n" {
		t.Errorf("no hit printed %q", out)
	}
	if code, out, _ := run("", "-h"); code != 0 || !strings.Contains(out, "likely-source") {
		t.Errorf("-h: exit %d, %q", code, out)
	}

	secret := "hunter2"
	for name, in := range map[string]string{
		"empty stdin":      "",
		"not JSON":         secret,
		"null":             "null",
		"an array":         `["` + secret + `"]`,
		"an unknown field": `{"text":"a","` + secret + `":1}`,
		"a wrong type":     `{"text":7}`,
		"two nodes":        `{"text":"a"}{"text":"b"}`,
		"trailing junk":    `{"text":"a"}]`,
		"nothing to find":  `{"parentId":"` + secret + `"}`,
		"a long field":     `{"text":"` + strings.Repeat("a", likelyFieldMax+1) + `"}`,
		"too much to read": `{"text":"a"}` + strings.Repeat(" ", likelyInputMax),
	} {
		if code, out, errs := run(in); code != 2 || out != "" || errs == "" || strings.Contains(errs, secret) {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", name, code, out, errs)
		}
	}
	if code, out, _ := run(`{"text":"Porchlight"}`, "Porchlight"); code != 2 || out != "" {
		t.Errorf("an argument: exit %d, %q", code, out)
	}
}
