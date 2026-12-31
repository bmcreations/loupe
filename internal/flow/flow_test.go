package flow

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestFixtures(t *testing.T) {
	t.Setenv("FLOW_PASSWORD", "literal ${email}: [foo]")
	f, err := Load("testdata/signin.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if f.Name != "sign in" || len(f.Steps) != 6 ||
		f.Steps[0].Input["package"] != "dev.example.app" || f.Steps[2].Input["text"] != "a@b.co" ||
		f.Steps[4].Input["text"] != os.Getenv("FLOW_PASSWORD") {
		t.Fatal("wrong substitution")
	}
	r := f.Steps[5]
	if r.Line != 12 || r.Times != 2 || len(r.Steps) != 2 ||
		r.Steps[1].Line != 16 || r.Steps[1].Input["action"] != "wait" || r.Steps[1].WaitMs != 10000 {
		t.Fatal("wrong retry or expect")
	}
	if len(f.Warnings) != 1 || !strings.Contains(f.Warnings[0], "video") {
		t.Fatal(f.Warnings)
	}
	_, err = Load("testdata/bad.yaml")
	if err == nil || !strings.Contains(err.Error(), "line 9: unknown") {
		t.Fatal(err)
	}
}

func TestInvalid(t *testing.T) {
	t.Setenv("FLOW_PASSWORD", "hidden-value")
	for _, tc := range []struct {
		src  string
		line int
		why  string
	}{
		{"", 1, "version"}, {"version: 2\nsteps: []", 1, "version"},
		{"version: 1\nextra: x", 2, "unknown"}, {"version: 1\nversion: 1", 2, "duplicate"},
		{"version: 1\nsteps: []", 2, "nonempty"},
		{"version: 1\nsteps: [{text: A}]\n---\nversion: 1", 3, "document"},
		{"version: 1\nsteps:\n - &a {text: A}\n - *a", 4, "alias"},
		{"version: 1\nsteps:\n - text: *missing", 3, "YAML"},
		{"version: 1\nvars: {x: '${y}', y: '${x}'}\nsteps: []", 2, "cyclic"},
		{"version: 1\nvars: {x: '${missing}'}\nsteps: []", 2, "undefined"},
		{"version: 1\nvars: {FLOW_PASSWORD: test}\nsecrets: [FLOW_PASSWORD]\nsteps: []", 3, "duplicate"},
		{"version: 1\nsecrets: [LOUPE_FLOW_MISSING_FOR_TEST]\nsteps: []", 2, "environment"},
		{"version: 1\nsteps:\n - text: ${FLOW_PASSWORD}", 3, "undefined"},
		{"version: 1\nsteps:\n - tap: {id: a,\n         id: b}", 4, "duplicate"},
		{"version: 1\nsteps:\n - retry:\n    times: 1\n    steps:\n     - retry: {times: 1, steps: []}", 6, "nested"},
	} {
		t.Run(tc.src, func(t *testing.T) {
			_, err := parse(strings.NewReader(tc.src))
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("line %d:", tc.line)) || !strings.Contains(err.Error(), tc.why) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestStepValidation(t *testing.T) {
	for _, step := range []string{
		"install: app", "clear-data: app", "privacy: {}", "keypad: {}", "shell: cmd", "wait: 100", "text: [x]", "text: ${unfinished",
		"tap: {}",
		"tap: {x: 1}",
		"tap: {id: a, x: 1, y: 1}",
		"tap: {text: a, contains: maybe}",
		"tap: {id: x, action: keypad}",
		"tap: {id: x, index: -1}", "swipe: {x: 1, y: 2}",
		"scroll: {direction: foo}",
		"scroll: {direction: up, find: {typo: x}}", "button: invalid", "rotate: 4", "sleep: -1", "key: a",
		"launch: {}",
		"launch: {package: 'bad;app'}", "openURL: bad",
		"expect: {text: x, waitMs: 120001}",
		"expect: {id: x, waitMs: 0}",
		"retry: {times: 0, steps: [{text: x}]}",
		"retry: {times: 6, steps: [{text: x}]}",
		"retry: {times: 1, steps: []}", "{text: x, tap: {id: a}}",
	} {
		t.Run(step, func(t *testing.T) {
			_, err := parse(strings.NewReader("version: 1\nsteps:\n - " + step))
			if err == nil || !strings.Contains(err.Error(), "line 3:") {
				t.Fatal(err)
			}
		})
	}
}

func TestActions(t *testing.T) {
	f, err := parse(strings.NewReader(`version: 1
app: com.example
vars: {zero: 0}
steps:
 - launch: {expect: Hi, waitMs: 120000}
 - terminate: {}
 - openURL: example://home
 - tap: {x: "${zero}", y: 0}
 - expect: {text: Home, textOnly: true, waitMs: 120000}
 - longPress: {id: foo, ms: 500}
 - swipe: {x: 0, y: 1, x2: 2, y2: 3}
 - scroll: {direction: down, find: {text: Next}}
 - key: 0
 - button: back
 - rotate: 0
 - sleep: 500
 - tap: {text: Open}
 - retry: {times: 1, steps: [{expect: {text: Open}}]}
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Warnings) != 2 || !strings.Contains(f.Warnings[0], "line 9:") || !strings.Contains(f.Warnings[1], "id") {
		t.Fatal(f.Warnings)
	}
	if f.Steps[3].Input["x"] != 0 || f.Steps[4].WaitMs != 120000 ||
		f.Steps[4].Input["match"].(map[string]any)["waitMs"] != 20000 ||
		f.Steps[10].Input["to"] != 0 || f.Steps[11].Input["ms"] != 500 {
		t.Fatal("wrong input")
	}
}

func TestLimits(t *testing.T) {
	base := "version: 1\nsteps:\n - text: ok\n#"
	file := base + strings.Repeat("x", (256<<10)-len(base))
	retry := "version: 1\nsteps:\n - retry:\n    times: 5\n    steps:\n" + strings.Repeat("     - text: ok\n", 100)
	t.Setenv("FLOW_PASSWORD", strings.Repeat("s", 8192))
	bomb := "version: 1\nsecrets: [FLOW_PASSWORD]\nsteps:\n - text: " + strings.Repeat("${FLOW_PASSWORD}", 1000)
	for _, tc := range []struct {
		src   string
		valid bool
	}{{file, true}, {file + "!", false}, {retry, true}, {retry + " - text: extra", false}, {bomb, false}} {
		if _, err := parse(strings.NewReader(tc.src)); (err == nil) != tc.valid {
			t.Errorf("length %d: %v", len(tc.src), err)
		}
	}
}

func TestSyntaxErrorLine(t *testing.T) {
	const prefix = "version: 1\nsteps:\n - text: ok\n"
	for _, tc := range []struct {
		source string
		line   int
	}{
		{prefix + "  bad: 1", 4},
		{prefix + "\t- text: a", 4},
		{prefix + " - tap: {id: a\n - text: b", 4},
		{prefix + "---\n: : [", 5},
		{prefix + " - text: \xff", 4},
		{prefix + " - text: ok\n - text: \x01", 5},
		{"version: 1\nname: 'see *zz'\nsteps:\n - text: ok\n - text: *zz", 5},
		{prefix + " # *zz\n - &zzz {text: ok}\n - *zzz\n - text: *zz\n", 7},
	} {
		_, err := parse(strings.NewReader(tc.source))
		if err == nil || err.Error() != fmt.Sprintf("line %d: invalid YAML", tc.line) {
			t.Errorf("%q: got %v, want line %d", tc.source, err, tc.line)
		}
	}
}

func TestTapWarnings(t *testing.T) {
	for _, tc := range []struct {
		steps string
		warn  bool
	}{
		{" - tap: {id: a}\n - sleep: 100\n - expect: Home", true},
		{" - retry: {times: 2, steps: [{expect: Home}, {tap: {id: a}}]}", true},
		{" - retry: {times: 1, steps: [{expect: Home}, {tap: {id: a}}]}", false},
		{" - tap: {id: a}\n - scroll: {direction: down, find: {text: Home}}", false},
	} {
		f, err := parse(strings.NewReader("version: 1\nsteps:\n" + tc.steps))
		if err != nil {
			t.Fatal(err)
		}
		if (len(f.Warnings) == 1) != tc.warn {
			t.Errorf("%s: warnings %v", tc.steps, f.Warnings)
		}
	}
}
