package mcpserver

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/httpapi"
)

func TestFormatListing(t *testing.T) {
	l := &httpapi.FilesListResponse{
		Path: "/data/user/0/com.example.debug/files",
		Entries: []httpapi.FilesEntry{
			{Name: "cur", Type: "symlink"},
			{Name: "empty", Type: "file", Size: 0, Modified: 1765375320},
			{Name: "logs", Type: "dir"},
			{Name: "sock", Type: "other"},
			{Name: "trace.log", Type: "file", Size: 18234, Modified: 1765375320},
		},
		Total:     7,
		Truncated: true,
		Skipped:   1,
	}
	want := strings.Join([]string{
		"/data/user/0/com.example.debug/files",
		"l cur",
		"f 0 2025-12-10T14:02Z empty",
		"d logs/",
		"o sock",
		"f 18234 2025-12-10T14:02Z trace.log",
		"… 2 more",
		"… 1 skipped: names a path cannot carry",
	}, "\n")
	if got := formatListing(l); got != want {
		t.Errorf("formatListing =\n%s\nwant\n%s", got, want)
	}
	if got := formatListing(&httpapi.FilesListResponse{Path: "/sdcard/empty", Entries: []httpapi.FilesEntry{}}); got != "/sdcard/empty" {
		t.Errorf("empty folder = %q, want just the path", got)
	}
}

// list_files claims the target before it lists, sends list=1 with the
// package and limit, and prints the listing.
func TestListFilesClaimsAndLists(t *testing.T) {
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/files" {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"path":"/data/user/0/com.example.debug/files","entries":[{"name":"a","type":"dir","size":0,"modified":0}],"total":1,"truncated":false,"skipped":0}`)
		return true
	}}
	cs, stop := connect(t, fake)
	defer stop()
	res := call(t, cs, "list_files", map[string]any{"target": "emulator-5554", "path": "files", "package": "com.example.debug", "limit": 50})
	if res.IsError {
		t.Fatalf("list_files: %s", text(res))
	}
	if got, want := text(res), "/data/user/0/com.example.debug/files\nd a/"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
	reqs := fake.requests()
	claim, list := -1, -1
	for i, r := range reqs {
		if strings.HasPrefix(r, "POST /api/claims?target=emulator-5554") && claim < 0 {
			claim = i
		}
		if strings.HasPrefix(r, "GET /api/files?") {
			list = i
			for _, part := range []string{"list=1", "limit=50", "package=com.example.debug", "path=files", "target=emulator-5554"} {
				if !strings.Contains(r, part) {
					t.Errorf("%s: missing %s", r, part)
				}
			}
		}
	}
	if claim < 0 || list < 0 || claim > list {
		t.Errorf("requests = %v; want a claim before the listing", reqs)
	}
}

// A refusal comes back as the tool's error with the server's status and
// body, so the agent sees why.
func TestListFilesPassesARefusalThrough(t *testing.T) {
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/files" {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"error":"path is outside the app's data folder"}`)
		return true
	}}
	cs, stop := connect(t, fake)
	defer stop()
	res := call(t, cs, "list_files", map[string]any{"target": "emulator-5554", "path": "files/out", "package": "com.example.debug"})
	if !res.IsError || !strings.Contains(text(res), "403") || !strings.Contains(text(res), "outside the app's data folder") {
		t.Errorf("result = %v %q; want a 403 error naming the reason", res.IsError, text(res))
	}
}

// An explicit limit goes to the server as given, 0 and negatives included,
// so the server's 400 answers it; an omitted one sends none.
func TestListFilesSendsAnyExplicitLimit(t *testing.T) {
	for _, tc := range []struct {
		limit any
		want  string
	}{{0, "limit=0"}, {-1, "limit=-1"}, {nil, ""}} {
		fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/api/files" {
				return false
			}
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Has("limit") {
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `{"error":"limit must be 1 to 5000"}`)
				return true
			}
			io.WriteString(w, `{"path":"/sdcard","entries":[],"total":0,"truncated":false,"skipped":0}`)
			return true
		}}
		cs, stop := connect(t, fake)
		args := map[string]any{"target": "emulator-5554", "path": "/sdcard"}
		if tc.limit != nil {
			args["limit"] = tc.limit
		}
		res := call(t, cs, "list_files", args)
		stop()
		sent := ""
		for _, r := range fake.requests() {
			if strings.HasPrefix(r, "GET /api/files?") {
				for _, part := range strings.FieldsFunc(r[len("GET /api/files?"):], func(c rune) bool { return c == '&' || c == ' ' }) {
					if strings.HasPrefix(part, "limit=") {
						sent = part
					}
				}
			}
		}
		if sent != tc.want {
			t.Errorf("limit %v: sent %q, want %q", tc.limit, sent, tc.want)
		}
		if wantErr := tc.want != ""; res.IsError != wantErr || (wantErr && !strings.Contains(text(res), "400")) {
			t.Errorf("limit %v: result %v %q; want error %v", tc.limit, res.IsError, text(res), wantErr)
		}
	}
}

func TestListFilesNeedsAPathOrPackage(t *testing.T) {
	fake := &fakeLoupe{}
	cs, stop := connect(t, fake)
	defer stop()
	res := call(t, cs, "list_files", map[string]any{"target": "emulator-5554"})
	if !res.IsError {
		t.Errorf("no path or package answered %q; want an error", text(res))
	}
	if n := count(fake, "GET /api/files"); n != 0 {
		t.Errorf("%d listings sent; want none", n)
	}
}
