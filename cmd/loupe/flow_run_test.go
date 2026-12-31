package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
)

type flowServer struct {
	calls                       []string
	limit                       time.Duration
	foreign, leaked             bool
	batches                     []int
	inputs                      []map[string]any
	refuse, held, recordingBusy bool
	fail                        int
	status                      int
	code                        string
	malformed                   bool
}

func (s *flowServer) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" || r.URL.Path == "/api/auth" || s.foreign {
		s.leaked = s.leaked || r.Header.Get("Authorization") != ""
		if s.foreign {
			w.WriteHeader(404)
		} else {
			fmt.Fprint(w, `{"ok":true}`)
		}
		return
	}
	if r.Header.Get("X-Loupe-Session") != "flow-test" || r.Header.Get("X-Loupe-Agent") != "tester" || r.Header.Get("Authorization") != "Bearer token" {
		w.WriteHeader(401)
		return
	}
	op := r.Method + " " + r.URL.Path
	s.calls = append(s.calls, op)
	switch op {
	case "GET /api/version":
		fmt.Fprint(w, `{"capabilities":["launch-ready"]}`)
	case "GET /api/claims":
		if s.held {
			fmt.Fprint(w, `[{"target":"avd:demo","session":"flow-test"}]`)
		} else {
			fmt.Fprint(w, "[]")
		}
	case "POST /api/claims":
		if s.refuse {
			w.WriteHeader(409)
			fmt.Fprint(w, `{"code":"claimedBy","error":"secretValue"}`)
			return
		}
		fmt.Fprint(w, `{"target":"avd:demo","session":"flow-test"}`)
	case "DELETE /api/claims", "DELETE /api/record/abc123":
		w.WriteHeader(204)
	case "POST /api/record":
		if s.recordingBusy {
			w.WriteHeader(409)
		} else {
			w.WriteHeader(201)
		}
		fmt.Fprint(w, `{"id":"abc123"}`)
	case "POST /api/record/abc123/stop":
		fmt.Fprint(w, `{"frames":3}`)
	case "GET /api/record/abc123.mp4":
		fmt.Fprint(w, "video")
	case "POST /api/sequence":
		var req struct{ Steps []map[string]any }
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(400)
			return
		}
		s.batches = append(s.batches, len(req.Steps))
		seq := httpapi.SequenceResponse{OK: true}
		for i, step := range req.Steps {
			s.inputs = append(s.inputs, step)
			if len(s.inputs) == s.fail {
				if s.limit != 0 {
					<-r.Context().Done()
					return
				}
				seq.Failed, seq.OK, seq.Code = &i, false, s.code
				body, _ := json.Marshal(map[string]string{"error": "secretValue", "code": s.code})
				if !s.malformed {
					seq.Steps = append(seq.Steps, httpapi.SequenceStep{Status: s.status, Body: body})
				}
				w.WriteHeader(s.status)
				break
			}
			seq.Steps = append(seq.Steps, httpapi.SequenceStep{Status: 200, Body: json.RawMessage(`{"ok":true}`)})
		}
		json.NewEncoder(w).Encode(seq)
	default:
		w.WriteHeader(404)
	}
}

func (s *flowServer) run(t *testing.T, files []string, flags ...string) (int, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	defer srv.Close()
	t.Setenv("LOUPE_URL", srv.URL)
	t.Setenv("LOUPE_TOKEN", "token")
	t.Setenv("LOUPE_AGENT", "tester")
	t.Setenv("LOUPE_SESSION", "flow-test")
	t.Setenv("FLOW_SECRET", "secretValue")
	args := append([]string{"run"}, files...)
	args = append(args, "--target", "avd:demo")
	var out bytes.Buffer
	var exit int
	if s.limit != 0 {
		exit = runFlowFilesWithLimit(append(args[1:], flags...), &out, &out, s.limit)
	} else {
		exit = runFlow(append(args, flags...), &out, &out)
	}
	if s.leaked {
		t.Fatal("token sent before endpoint probe")
	}
	if strings.Contains(out.String(), "secretValue") {
		t.Fatal("secret in output")
	}
	return exit, out.String()
}

func flowFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name+".yaml")
	if err := os.WriteFile(path, []byte("version: 1\n"+content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFlowRunBatches(t *testing.T) {
	for _, n := range []int{50, 51} {
		file := flowFile(t, t.TempDir(), "many", "vars: {x: old}\nsteps:\n"+strings.Repeat(" - text: ${x}\n", n))
		s := new(flowServer)
		exit, out := s.run(t, []string{file}, "--var", "x=new", "--no-video")
		want := []int{50}
		if n > 50 {
			want = append(want, 1)
		}
		if exit != 0 || !slices.Equal(s.batches, want) || s.inputs[n-1]["text"] != "new" || slices.Contains(s.calls, "POST /api/record") || !slices.Contains(s.calls, "DELETE /api/claims") {
			t.Errorf("exit %d, %s, batches %v, calls %v", exit, out, s.batches, s.calls)
		}
	}
}

func TestFlowRunRetry(t *testing.T) {
	file := flowFile(t, t.TempDir(), "retry", "steps:\n - sleep: 1\n - retry:\n    times: 2\n    steps:\n     - tap: {id: next}\n     - expect: Done\n - button: home")
	for _, tc := range []struct {
		code         string
		status, exit int
		malformed    bool
	}{
		{"noMatch", 404, 0, false}, {"expectMissing", 504, 0, false}, {"expectMismatch", 409, 0, false},
		{"claimedBy", 409, 3, false}, {"handsOff", 409, 3, false}, {"humanHeld", 409, 3, false},
		{"phoneDeliveryUnknown", 503, 3, false}, {"phoneUnreachable", 503, 3, false}, {"touchRejected", 409, 1, false},
		{"noMatch", 502, 3, false}, {"noMatch", 404, 3, true}, {"secretValue", 504, 3, false},
	} {
		t.Run(tc.code, func(t *testing.T) {
			s := &flowServer{fail: 3, status: tc.status, code: tc.code, malformed: tc.malformed}
			exit, out := s.run(t, []string{file}, "--no-video")
			want := 3
			if tc.exit == 0 {
				want = 6
			}
			if exit != tc.exit || len(s.inputs) != want || want == 6 && (s.inputs[3]["action"] != "tap" || s.inputs[5]["action"] != "button") {
				t.Errorf("exit %d, %s, inputs %v", exit, out, s.inputs)
			}
		})
	}
}

func TestFlowRunResults(t *testing.T) {
	dir := t.TempDir()
	a := flowFile(t, dir, "first", "secrets: [FLOW_SECRET]\nname: ${FLOW_SECRET}\nsteps:\n - text: ${FLOW_SECRET}\n - expect: Done")
	b := flowFile(t, dir, "second", "steps:\n - sleep: 2")
	xml := filepath.Join(dir, "report.xml")
	for _, refused := range []bool{false, true} {
		s := &flowServer{held: true, refuse: refused, fail: 2, status: 404, code: "noMatch"}
		if refused {
			s.held = false
		}
		exit, out := s.run(t, []string{a, b}, "--junit", xml, "--out", dir)
		report, err := os.ReadFile(xml)
		if err != nil {
			t.Fatal(err)
		}
		doc := string(report)
		if strings.Contains(doc, "secretValue") || strings.Count(doc, "<testcase ") != 2 || slices.Contains(s.calls, "DELETE /api/claims") {
			t.Fatal(doc, s.calls)
		}
		if refused {
			if exit != 3 || strings.Count(doc, "<error ") != 2 || !strings.Contains(doc, "claimedBy") || len(s.inputs) != 0 {
				t.Fatal(exit, out, doc)
			}
		} else {
			video, err := os.ReadFile(filepath.Join(dir, "first.mp4"))
			if exit != 1 || err != nil || string(video) != "video" || !strings.Contains(doc, "<failure ") || !strings.Contains(doc, "step 2") || !strings.Contains(doc, "line 6") || !strings.Contains(doc, "noMatch") || !strings.Contains(out, "•••") {
				t.Fatal(exit, out, doc, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "second.mp4")); !os.IsNotExist(err) || !slices.Contains(s.calls, "DELETE /api/record/abc123") {
				t.Fatal(s.calls, err)
			}
		}
		if tool, err := exec.LookPath("xmllint"); err == nil {
			if result, err := exec.Command(tool, "--noout", "--schema", "testdata/flow-junit.xsd", xml).CombinedOutput(); err != nil {
				t.Fatal(string(result))
			}
		}
	}
}

func TestFlowRunPreflightAndBusyVideo(t *testing.T) {
	file := flowFile(t, t.TempDir(), "pass", "steps: [{sleep: 1}]")
	s := &flowServer{recordingBusy: true}
	if exit, _ := s.run(t, []string{file, file + ".bad"}); exit != 2 || len(s.calls) > 0 {
		t.Fatal(exit, s.calls)
	}
	if exit, out := s.run(t, []string{file}); exit != 0 || !strings.Contains(out, "no video") || slices.Contains(s.calls, "POST /api/record/abc123/stop") {
		t.Fatal(exit, out, s.calls)
	}
}

func TestFlowRunWaitContinuesWithoutReplayingTap(t *testing.T) {
	file := flowFile(t, t.TempDir(), "wait", "steps:\n - tap: {id: next}\n - expect: {id: dest, waitMs: 22000}\n - button: home")
	s := &flowServer{fail: 2, status: 404, code: "noMatch"}
	exit, out := s.run(t, []string{file}, "--no-video")
	if exit != 0 || len(s.inputs) != 4 || s.inputs[2]["match"].(map[string]any)["waitMs"] != float64(2000) || s.inputs[3]["action"] != "button" {
		t.Fatal(exit, out, s.inputs)
	}
}

func TestFlowRunStopsAfterLostClaim(t *testing.T) {
	file := flowFile(t, t.TempDir(), "held", "steps:\n - button: home")
	s := &flowServer{fail: 1, status: 409, code: "claimLapsed"}
	exit, out := s.run(t, []string{file, file}, "--no-video")
	if exit != 3 || len(s.inputs) != 1 {
		t.Fatal(exit, out, s.inputs)
	}
}

func TestFlowRunSecretOverrideAndLaunchEvidence(t *testing.T) {
	dir := t.TempDir()
	file := flowFile(t, dir, "secret", "secrets: [FLOW_SECRET]\nsteps:\n - text: ${FLOW_SECRET}")
	s := new(flowServer)
	if exit, _ := s.run(t, []string{file}, "--var", "FLOW_SECRET=unsafe"); exit != 2 || len(s.calls) > 0 {
		t.Fatal(exit, s.calls)
	}
	file = flowFile(t, dir, "launch", "app: dev.example\nsteps:\n - retry: {times: 2, steps: [{launch: {expect: ready}}]}")
	if exit, out := s.run(t, []string{file}, "--no-video"); exit != 3 || len(s.inputs) != 1 || !strings.Contains(out, "unconfirmedLaunch") {
		t.Fatal(exit, out, s.calls)
	}
}

func TestFlowRunContinuesAfterFileFailure(t *testing.T) {
	dir := t.TempDir()
	a := flowFile(t, dir, "first", "steps:\n - sleep: 1\n - button: home")
	b := flowFile(t, dir, "next", "steps:\n - sleep: 1")
	for _, tc := range []struct {
		status int
		code   string
		limit  time.Duration
	}{
		{409, "promptBlocked", 0}, {400, "", 0}, {422, "notSupported", 0}, {409, "appNotRunning", 0}, {0, "timeout", 200 * time.Millisecond},
	} {
		t.Run(tc.code, func(t *testing.T) {
			s := &flowServer{fail: 2, status: tc.status, code: tc.code, limit: tc.limit}
			report := filepath.Join(dir, "report.xml")
			exit, out := s.run(t, []string{a, b}, "--no-video", "--junit", report)
			xml, err := os.ReadFile(report)
			if err != nil || exit != 1 || len(s.inputs) != 3 || !strings.Contains(out, "next.yaml: ok") || !strings.Contains(string(xml), `failures="1" errors="0"`) {
				t.Fatal(err, exit, out, string(xml))
			}
			if tc.limit != 0 && !strings.Contains(string(xml), "batch starting at step 1, line 3: timeout") {
				t.Fatal(string(xml))
			}
		})
	}
}

func TestFlowRunReportDirectoryAndForeignListener(t *testing.T) {
	dir := t.TempDir()
	file := flowFile(t, dir, "pass", "steps: [{sleep: 1}]")
	s := &flowServer{foreign: true}
	if exit, _ := s.run(t, []string{file}); exit != 3 || len(s.calls) > 0 {
		t.Fatal(exit, s.calls)
	}
	s.foreign = false
	dst := filepath.Join(dir, "failures")
	report := filepath.Join(dst, "report.xml")
	exit, out := s.run(t, []string{file}, "--out", dst, "--junit", report)
	if _, err := os.Stat(report); err != nil || exit != 0 {
		t.Fatal(err, exit, out)
	}
}
