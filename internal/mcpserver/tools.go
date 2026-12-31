package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target/android"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/target"
)

// toolRoute is the HTTP route a tool calls, which TestEveryToolNamesARoute
// checks against httpapi.Routes so a renamed route cannot leave a tool
// calling nothing.
type toolRoute struct {
	Tool, Method, Path string
}

// toolRoutes lists every tool and the route behind it. The input tools all
// go to POST /api/input, each with its action fixed: one tool per action
// gives the model a schema with only that action's fields, where the route's
// own schema is a oneOf over all of them.
var toolRoutes = []toolRoute{
	{"targets", http.MethodGet, "/api/targets"},
	{"view", http.MethodPost, "/api/pairings"},
	{"ui", http.MethodGet, "/api/ui"},
	{"screenshot", http.MethodGet, "/api/screenshot"},
	{"point", http.MethodPost, "/api/input"},
	{"tap", http.MethodPost, "/api/input"},
	{"long_press", http.MethodPost, "/api/input"},
	{"swipe", http.MethodPost, "/api/input"},
	{"scroll", http.MethodPost, "/api/input"},
	{"type_text", http.MethodPost, "/api/input"},
	{"key", http.MethodPost, "/api/input"},
	{"button", http.MethodPost, "/api/input"},
	{"launch", http.MethodPost, "/api/input"},
	{"terminate", http.MethodPost, "/api/input"},
	{"app_pid", http.MethodGet, "/api/app"},
	{"open_url", http.MethodPost, "/api/input"},
	{"answer_prompt", http.MethodPost, "/api/input"},
	{"prompt_policy", http.MethodPut, "/api/prompts/policy"},
	{"sequence", http.MethodPost, "/api/sequence"},
	{"logcat", http.MethodGet, "/api/logcat"},
	{"crashes", http.MethodGet, "/api/crashes"},
	{"crash", http.MethodGet, "/api/crashes/"},
	{"install", http.MethodPost, "/api/install"},
	{"uninstall", http.MethodDelete, "/api/install"},
	{"camera", http.MethodPost, "/api/camera"},
	{"drop", http.MethodPost, "/api/drop"},
	{"push", http.MethodPost, "/api/push"},
	{"boot", http.MethodPost, "/api/devices/boot"},
	{"boot_status", http.MethodGet, "/api/devices/boot"},
	{"preview_start", http.MethodPost, "/api/preview/start"},
	{"preview", http.MethodPost, "/api/preview"},
	{"preview_status", http.MethodGet, "/api/preview"},
	{"apply_preset", http.MethodPost, "/api/presets/apply"},
	{"borrow", http.MethodPost, "/api/borrow"},
	{"return", http.MethodPost, "/api/return"},
	{"claim", http.MethodPost, "/api/claims"},
	{"release", http.MethodDelete, "/api/claims"},
	{"flags", http.MethodGet, "/api/flags"},
	{"flag", http.MethodGet, "/api/flags"},
	{"submit_feedback", http.MethodPost, "/api/feedback"},
	{"list_extensions", http.MethodGet, "/api/extensions"},
	{"call_extension", http.MethodPost, "/api/ext/"},
	{"record_start", http.MethodPost, "/api/record"},
	{"record_stop", http.MethodPost, "/api/record/"},
	{"record_save", http.MethodGet, "/api/record/"},
	{"recordings", http.MethodGet, "/api/record"},
	{"record_frames", http.MethodGet, "/api/record/"},
	{"record_delete", http.MethodDelete, "/api/record/"},
	{"snapshot", http.MethodPost, "/api/snapshots"},
	{"shutdown", http.MethodPost, "/api/devices/shutdown"},
	{"clipboard", http.MethodPost, "/api/clipboard"},
	{"settings", http.MethodPut, "/api/settings"},
	{"presets", http.MethodGet, "/api/presets"},
	{"add_media", http.MethodPost, "/api/media"},
	{"camera_sources", http.MethodGet, "/api/camera/sources"},
	{"pull", http.MethodGet, "/api/files"},
	{"list_files", http.MethodGet, "/api/files"},
}

// Targeted is the one field every device tool takes.
type Targeted struct {
	Target string `json:"target,omitempty" jsonschema:"target id"`
}

type uiIn struct {
	Targeted
	Interactive bool `json:"interactive,omitempty" jsonschema:"drop layout containers and occluded nodes"`
	JSON        bool `json:"json,omitempty" jsonschema:"return raw /api/ui JSON instead of compact lines"`
	Compose     bool `json:"compose,omitempty" jsonschema:"Android debuggable Compose: add composable name and File.kt:line"`
}

type pointIn struct {
	Targeted
	X int `json:"x" jsonschema:"device pixels"`
	Y int `json:"y" jsonschema:"device pixels"`
}

// tapIn takes a point, or a node named by its id, text or desc.
type tapIn struct {
	Targeted
	X        *int          `json:"x,omitempty" jsonschema:"device pixels (omit when matching a node)"`
	Y        *int          `json:"y,omitempty" jsonschema:"device pixels"`
	Text     string        `json:"text,omitempty" jsonschema:"match node text; else desc (see textOnly)"`
	TextOnly bool          `json:"textOnly,omitempty" jsonschema:"text: never fall back to desc"`
	ID       string        `json:"id,omitempty" jsonschema:"match resource-id or accessibility id (bare Android name: any package)"`
	Desc     string        `json:"desc,omitempty" jsonschema:"match content description"`
	Contains bool          `json:"contains,omitempty" jsonschema:"case-insensitive substring match for text/desc"`
	Index    *int          `json:"index,omitempty" jsonschema:"0-based index when several nodes match"`
	WaitMs   int           `json:"waitMs,omitempty" jsonschema:"poll up to ms (max 20000) for node"`
	Expect   *target.Match `json:"expect,omitempty" jsonschema:"with x,y: tap only if point hits this node (409 expectMismatch otherwise; waitMs up to 20000)"`
}

func (in tapIn) request() httpapi.InputRequest {
	if in.Text != "" || in.ID != "" || in.Desc != "" {
		return httpapi.InputRequest{Action: "tap", Match: &target.Match{
			ID: in.ID, Text: in.Text, TextOnly: in.TextOnly, Desc: in.Desc, Contains: in.Contains, Index: in.Index, WaitMs: in.WaitMs,
		}}
	}
	req := httpapi.InputRequest{Action: "tap", Expect: in.Expect}
	if in.X != nil {
		req.X = *in.X
	}
	if in.Y != nil {
		req.Y = *in.Y
	}
	return req
}

// longPressIn takes what tapIn takes, plus how long to hold.
type longPressIn struct {
	tapIn
	Ms int `json:"ms,omitempty" jsonschema:"hold duration ms (default 1000, max 10000)"`
}

func (in longPressIn) request() httpapi.InputRequest {
	req := in.tapIn.request()
	req.Action = "longPress"
	req.Ms = in.Ms
	return req
}

// stepIn is one step of a sequence: a POST /api/input body. Its numbers are
// pointers so a 0 is sent rather than dropped, which the server would read
// as a missing field.
type stepIn struct {
	Action    string        `json:"action" jsonschema:"tap, longPress, swipe, scroll, text, key, button, launch, terminate, openURL, move, or wait"`
	X         *int          `json:"x,omitempty" jsonschema:"device pixels"`
	Y         *int          `json:"y,omitempty" jsonschema:"device pixels"`
	X2        *int          `json:"x2,omitempty" jsonschema:"swipe end x"`
	Y2        *int          `json:"y2,omitempty" jsonschema:"swipe end y"`
	Ms        *int          `json:"ms,omitempty" jsonschema:"duration/pause ms"`
	Text      string        `json:"text,omitempty" jsonschema:"text to type"`
	Keycode   *int          `json:"keycode,omitempty" jsonschema:"Android KeyEvent keycode"`
	Modifiers []string      `json:"modifiers,omitempty" jsonschema:"shift, ctrl, alt, meta"`
	Button    string        `json:"button,omitempty"`
	Package   string        `json:"package,omitempty" jsonschema:"Android package or iOS bundle ID"`
	Activity  string        `json:"activity,omitempty"`
	URL       string        `json:"url,omitempty" jsonschema:"openURL target"`
	Match     *target.Match `json:"match,omitempty" jsonschema:"tap/longPress/wait node match (wait defaults 10s)"`
	Expect    *target.Match `json:"expect,omitempty" jsonschema:"tap x,y guard (409 expectMismatch)"`
	Direction string        `json:"direction,omitempty" jsonschema:"scroll: up, down, left, right"`
	Until     string        `json:"until,omitempty" jsonschema:"scroll: edge"`
	Find      *target.Match `json:"find,omitempty" jsonschema:"scroll: find node"`
	Max       *int          `json:"max,omitempty" jsonschema:"scroll: max strokes"`
	Ready     *stepReady    `json:"ready,omitempty" jsonschema:"launch: {} waits until usable"`
}

// stepReady is a launch step's "ready", httpapi.ReadyRequest with a schema.
type stepReady struct {
	Expect string `json:"expect,omitempty" jsonschema:"text to await"`
	Ms     int    `json:"ms,omitempty"`
}

type sequenceIn struct {
	Targeted
	Steps    []stepIn `json:"steps" jsonschema:"1-50 ordered steps; stops on first failure"`
	NoScreen bool     `json:"noScreen,omitempty" jsonschema:"omit ending screen tree"`
}

type swipeIn struct {
	Targeted
	X  int `json:"x" jsonschema:"start x (device pixels)"`
	Y  int `json:"y" jsonschema:"start y (device pixels)"`
	X2 int `json:"x2" jsonschema:"end x (device pixels)"`
	Y2 int `json:"y2" jsonschema:"end y (device pixels)"`
	Ms int `json:"ms,omitempty" jsonschema:"duration ms (short=fling)"`
}

type scrollIn struct {
	Targeted
	Direction string        `json:"direction" jsonschema:"up, down, left, right (content direction; down reveals below)"`
	Until     string        `json:"until,omitempty" jsonschema:"edge: scroll until list stops moving"`
	Find      *target.Match `json:"find,omitempty" jsonschema:"scroll until node appears (404 noMatch if edge reached)"`
	X         int           `json:"x,omitempty" jsonschema:"point inside list (omit for largest scrollable)"`
	Y         int           `json:"y,omitempty" jsonschema:"device pixels"`
	Max       int           `json:"max,omitempty" jsonschema:"max strokes (max 30; default 1, or 20 with until/find)"`
	Ms        int           `json:"ms,omitempty" jsonschema:"stroke duration ms"`
}

type textIn struct {
	Targeted
	Text string `json:"text" jsonschema:"text to type into focused field"`
}

type keyIn struct {
	Targeted
	Keycode   int      `json:"keycode" jsonschema:"Android KeyEvent keycode (e.g. 66 Enter, 67 Backspace)"`
	Modifiers []string `json:"modifiers,omitempty" jsonschema:"shift, ctrl, alt, meta"`
}

type buttonIn struct {
	Targeted
	Button string `json:"button"`
}

type launchIn struct {
	Targeted
	Package  string            `json:"package" jsonschema:"Android package or iOS bundle ID"`
	Activity string            `json:"activity,omitempty" jsonschema:"Android activity (omit for launcher)"`
	Args     []string          `json:"args,omitempty" jsonschema:"iOS argv entries (implies relaunch)"`
	Env      map[string]string `json:"env,omitempty" jsonschema:"iOS env vars (implies relaunch)"`
	Relaunch bool              `json:"relaunch,omitempty" jsonschema:"stop running process first"`
	With     []string          `json:"with,omitempty" jsonschema:"launch extensions: omit=all compatible, []/[\"none\"]=none, or names"`
	readyFields
}

// readyFields is the opt-in wait of a launch: any of them asks for it.
type readyFields struct {
	Ready   bool   `json:"ready,omitempty"`
	Expect  string `json:"expect,omitempty" jsonschema:"text to await"`
	ReadyMs int    `json:"ready_ms,omitempty"`
}

// readyRequest is the wait in asks for, nil for none.
func (in readyFields) readyRequest() *httpapi.ReadyRequest {
	if !in.Ready && in.Expect == "" && in.ReadyMs == 0 {
		return nil
	}
	q := &httpapi.ReadyRequest{}
	if in.Expect != "" {
		q.Expect = &in.Expect
	}
	if in.ReadyMs != 0 {
		q.Ms = &in.ReadyMs
	}
	return q
}

type terminateIn struct {
	Targeted
	Package string `json:"package" jsonschema:"Android package or iOS simulator bundle ID"`
}

type answerPromptIn struct {
	Targeted
	Prompt string `json:"prompt" jsonschema:"prompt id (p_...)"`
	Choice string `json:"choice" jsonschema:"one of its choices, e.g. allow"`
}

type urlIn struct {
	Targeted
	URL string `json:"url" jsonschema:"deep link, universal link, or https URL"`
}

type bootIn struct {
	Targeted
	Wait string `json:"wait,omitempty" jsonschema:"wait duration/seconds (default 4m, max 15m; 0 returns immediately)"`
}

type claimIn struct {
	Targeted
	Wait string `json:"wait,omitempty" jsonschema:"queue up to duration/seconds (max 1m) while another agent holds target"`
}

type logcatIn struct {
	Targeted
	Lines      int    `json:"lines,omitempty" jsonschema:"max lines (default 500)"`
	Since      string `json:"since,omitempty" jsonschema:"duration (5m) or RFC 3339"`
	Package    string `json:"package,omitempty" jsonschema:"filter to app process"`
	Foreground bool   `json:"foreground,omitempty" jsonschema:"filter to foreground app"`
	Format     string `json:"format,omitempty" jsonschema:"simulators: text (default) or ndjson"`
	Tag        string `json:"tag,omitempty" jsonschema:"tag/subsystem filter (case-insensitive)"`
	Text       string `json:"text,omitempty" jsonschema:"message substring filter (case-insensitive)"`
}

type crashesIn struct {
	Targeted
	Limit int    `json:"limit,omitempty" jsonschema:"max crash reports and max log errors each (default 20)"`
	Since string `json:"since,omitempty" jsonschema:"duration (5m) or RFC 3339"`
}

type crashIn struct {
	Targeted
	ID string `json:"id" jsonschema:"report id from crashes"`
}

type appPIDIn struct {
	Targeted
	Package string `json:"package" jsonschema:"Android package or iOS bundle ID"`
}

type applyPresetIn struct {
	Targeted
	Name string `json:"name" jsonschema:"preset name (from presets)"`
}

type installIn struct {
	Targeted
	Timings   bool     `json:"timings,omitempty" jsonschema:"include install timings"`
	Paths     []string `json:"paths" jsonschema:"local APK(s) or .aab (Android); one .app dir, .ipa or .zip (iOS)"`
	AllowTest bool     `json:"allowTest,omitempty" jsonschema:"allow testOnly APK"`
	Launch    bool     `json:"launch,omitempty" jsonschema:"launch after install"`
	Downgrade bool     `json:"downgrade,omitempty" jsonschema:"Android: allow version downgrade (debuggable only)"`
	readyFields
}

type uninstallIn struct {
	Targeted
	Package string `json:"package" jsonschema:"Android package name"`
}

type cameraIn struct {
	Targeted
	Path       string `json:"path,omitempty" jsonschema:"local PNG/JPEG path"`
	Clear      bool   `json:"clear,omitempty" jsonschema:"restore default camera"`
	HostCamera string `json:"hostCamera,omitempty" jsonschema:"AVD only: Mac camera name (from camera_sources)"`
}

type dropIn struct {
	Targeted
	X    int    `json:"x" jsonschema:"device pixels"`
	Y    int    `json:"y" jsonschema:"device pixels"`
	Path string `json:"path" jsonschema:"local PNG/JPEG/GIF/WebP/HEIC path"`
}

type pushIn struct {
	Targeted
	Package string         `json:"package" jsonschema:"bundle ID"`
	Payload map[string]any `json:"payload" jsonschema:"APNs payload with aps"`
}

// addTools registers every tool in toolRoutes on s.
func addTools(s *mcp.Server, c *Client) {
	targetsDesc := "List Android/iOS devices and simulators with id, state, and claim status. Skip when only one device is running."
	if c.defaultTarget != "" {
		targetsDesc = "List devices with id, state, and claim status. Default target is " + c.defaultTarget + ", so skip unless switching devices."
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "targets",
		Description: targetsDesc,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		body, err := c.getJSON(ctx, "/api/targets", nil)
		return c.withViewURL("", body, err)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "view",
		Description: "Get a one-use sign-in link valid for two minutes. Open viewUrl in the host browser panel (T3: preview_open). Do not share it. No claim.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in viewIn) (*mcp.CallToolResult, any, error) {
		return jsonResult(c.view(ctx, in))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ui",
		Description: "Read view hierarchy. Header: WxH [rot=N] [pkg=P]. Lines: Role \"text\" d=\"desc\" =\"value\" #id @x,y flags (@x,y on interactive nodes; #id omits pkg:id/). Pass interactive: true. Prefer over screenshot; sequence/scroll already return this.",
		Meta:        checkMeta(c),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in uiIn) (*mcp.CallToolResult, any, error) {
		q := url.Values{"target": {in.Target}}
		if in.Interactive {
			q.Set("interactive", "1")
		}
		if in.Compose {
			q.Set("compose", "1")
		}
		b, err := c.getJSON(ctx, "/api/ui", q)
		if err != nil || in.JSON {
			return jsonResult(b, err)
		}
		return textResult(compactScreen(b)), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "screenshot",
		Description: "PNG screenshot at device resolution. Use only for visual checks, not to find or read text (use ui).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in Targeted) (*mcp.CallToolResult, any, error) {
		b, _, err := c.do(ctx, http.MethodGet, "/api/screenshot", url.Values{"target": {in.Target}}, "", nil)
		if err != nil {
			return errResult(err), nil, nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{Data: b, MIMEType: "image/png"}}}, nil, nil
	})

	const driving = " Claims target."

	addInput(s, c, "point", "Move agent cursor to x,y without touching. Claims target (allowed while human is driving).",
		func(in pointIn) (string, httpapi.InputRequest) {
			return in.Target, httpapi.InputRequest{Action: "move", X: in.X, Y: in.Y}
		})
	addInput(s, c, "tap", "Tap x,y (device pixels) or a node by text, id, or desc; returns ok [#id]. Ambiguous matches error (pass index). Add expect with x,y to guard stale coordinates."+driving,
		func(in tapIn) (string, httpapi.InputRequest) {
			return in.Target, in.request()
		})
	addInput(s, c, "long_press", "Long-press x,y or a node by text, id, or desc for ms (default 1000)."+driving,
		func(in longPressIn) (string, httpapi.InputRequest) {
			return in.Target, in.request()
		})
	addInput(s, c, "swipe", "Drag from x,y to x2,y2 (device pixels)."+driving,
		func(in swipeIn) (string, httpapi.InputRequest) {
			return in.Target, httpapi.InputRequest{Action: "swipe", X: in.X, Y: in.Y, X2: in.X2, Y2: in.Y2, Ms: in.Ms}
		})
	addInput(s, c, "scroll", "Scroll a list and return swipes, atEdge, and the ending screen. until=edge scrolls to the end; find scrolls until a node appears."+driving,
		func(in scrollIn) (string, httpapi.InputRequest) {
			return in.Target, httpapi.InputRequest{Action: "scroll", Direction: in.Direction, Until: in.Until, Find: in.Find, X: in.X, Y: in.Y, Max: in.Max, Ms: in.Ms}
		})
	addInput(s, c, "type_text", "Type text into the focused field."+driving,
		func(in textIn) (string, httpapi.InputRequest) {
			return in.Target, httpapi.InputRequest{Action: "text", Text: in.Text}
		})
	addInput(s, c, "key", "Press one key by Android KeyEvent keycode."+driving,
		func(in keyIn) (string, httpapi.InputRequest) {
			return in.Target, httpapi.InputRequest{Action: "key", Keycode: in.Keycode, Modifiers: in.Modifiers}
		})
	addInput(s, c, "button", "Press device button: "+strings.Join(android.ButtonNames(), ", ")+"."+driving,
		func(in buttonIn) (string, httpapi.InputRequest) {
			return in.Target, httpapi.InputRequest{Action: "button", Button: in.Button}
		})
	addInput(s, c, "launch", "Launch app (returns pid, relaunched, with). Brings running app to front unless relaunch/args/env is set. ready waits until usable; add expect for a known screen."+driving,
		func(in launchIn) (string, httpapi.InputRequest) {
			req := httpapi.InputRequest{Action: "launch", Package: in.Package, Activity: in.Activity, Args: in.Args, Env: in.Env, Relaunch: in.Relaunch, Ready: in.readyRequest()}
			// Left out stays left out; an empty list is an explicit none.
			if in.With != nil {
				req.With = &in.With
			}
			return in.Target, req
		})
	addInput(s, c, "terminate", "Stop a running app (404 if not installed)."+driving,
		func(in terminateIn) (string, httpapi.InputRequest) {
			return in.Target, httpapi.InputRequest{Action: "terminate", Package: in.Package}
		})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "app_pid",
		Description: "Get a running app's PID on this target (or appNotRunning). No claim.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in appPIDIn) (*mcp.CallToolResult, any, error) {
		return jsonResult(c.getJSON(ctx, "/api/app", url.Values{"target": {in.Target}, "package": {in.Package}}))
	})
	addInput(s, c, "open_url", "Open a URL on the device."+driving,
		func(in urlIn) (string, httpapi.InputRequest) {
			return in.Target, httpapi.InputRequest{Action: "openURL", URL: in.URL}
		})
	addInput(s, c, "answer_prompt", "Answer a system permission prompt (Android, iOS simulators). Returns the next prompt if one follows."+driving,
		func(in answerPromptIn) (string, httpapi.InputRequest) {
			return in.Target, httpapi.InputRequest{Action: "answer", Prompt: in.Prompt, Choice: in.Choice}
		})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "logcat",
		Description: "Recent device logs (Android logcat / iOS unified log), filterable by package or foreground (not both), tag, and text (15s read cap).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in logcatIn) (*mcp.CallToolResult, any, error) {
		q := url.Values{"target": {in.Target}}
		if in.Lines > 0 {
			q.Set("lines", strconv.Itoa(in.Lines))
		}
		if in.Since != "" {
			q.Set("since", in.Since)
		}
		if in.Package != "" {
			q.Set("package", in.Package)
		}
		if in.Foreground {
			q.Set("foreground", "1")
		}
		if in.Format != "" {
			q.Set("format", in.Format)
		}
		if in.Tag != "" {
			q.Set("tag", in.Tag)
		}
		if in.Text != "" {
			q.Set("text", in.Text)
		}
		b, h, err := c.do(ctx, http.MethodGet, "/api/logcat", q, "", nil)
		if err != nil {
			return errResult(err), nil, nil
		}
		res := textResult(string(b))
		if note := logTruncatedNote(h.Get(httpapi.HeaderLogTruncated)); note != "" {
			// Its own item, tagged, so ndjson stays one object per line
			// and the CLI can print it to stderr.
			res.Content = append(res.Content, &mcp.TextContent{Text: note, Meta: mcp.Meta{MetaNote: true}})
		}
		return res, nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "crashes",
		Description: "List crash reports (.ips on iOS, dropbox/ANR on Android) plus jsError/dartError log rows, newest first. Simulator .ips reports can take up to 40s.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in crashesIn) (*mcp.CallToolResult, any, error) {
		q := url.Values{"target": {in.Target}}
		if in.Limit > 0 {
			q.Set("limit", strconv.Itoa(in.Limit))
		}
		if in.Since != "" {
			q.Set("since", in.Since)
		}
		return jsonResult(c.getJSON(ctx, "/api/crashes", q))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "crash",
		Description: "Read one crash report (.ips, Android dropbox, or jsError/dartError) by id from crashes.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in crashIn) (*mcp.CallToolResult, any, error) {
		b, _, err := c.do(ctx, http.MethodGet, "/api/crashes/"+url.PathEscape(in.ID), url.Values{"target": {in.Target}}, "", nil)
		if err != nil {
			return errResult(err), nil, nil
		}
		return textResult(string(b)), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "install",
		Description: "Install a local build. Returns package (iOS bundle ID). Android downgrade requires a debuggable build or uninstall first. Launch claims the target. Use ready to wait and expect for known text.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in installIn) (*mcp.CallToolResult, any, error) {
		if c.scope != nil && in.Launch {
			return errResult(fmt.Errorf("scoped tokens cannot launch apps")), nil, nil
		}
		if len(in.Paths) == 0 {
			return errResult(fmt.Errorf("paths: at least one APK, .aab, .ipa or .app")), nil, nil
		}
		ready := in.readyRequest()
		if ready != nil && !in.Launch {
			return errResult(fmt.Errorf("ready waits for a launch: set launch")), nil, nil
		}
		began := time.Now()
		var ms installClientMs
		body, ct, err := installBody(ctx, in)
		ms.Zip = time.Since(began).Milliseconds()
		if err != nil {
			return errResult(err), nil, nil
		}
		q := url.Values{"target": {in.Target}}
		if in.Timings {
			q.Set("timings", "1")
		}
		if in.AllowTest {
			q.Set("allowTest", "1")
		}
		if in.Downgrade {
			q.Set("downgrade", "1")
		}
		if ready != nil {
			q.Set("ready", "1")
			if ready.Expect != nil {
				q.Set("expect", *ready.Expect)
			}
			if ready.Ms != nil {
				q.Set("readyMs", strconv.Itoa(*ready.Ms))
			}
		}
		if ready != nil {
			if err := c.needLaunchReady(ctx); err != nil {
				return errResult(err), nil, nil
			}
		}
		var claiming, sending time.Time
		send := func() (json.RawMessage, error) {
			sending = time.Now()
			b, _, err := c.do(ctx, http.MethodPost, "/api/install", q, ct, bytes.NewReader(body))
			ms.Request = time.Since(sending).Milliseconds()
			return b, err
		}
		var b json.RawMessage
		if in.Launch {
			q.Set("launch", "1")
			claiming = time.Now()
			b, err = c.drive(ctx, in.Target, send)
			// A refused claim never sends.
			if sending.IsZero() {
				ms.Claim = time.Since(claiming).Milliseconds()
			} else {
				ms.Claim = sending.Sub(claiming).Milliseconds()
			}
		} else {
			b, err = send()
		}
		if err == nil && ready != nil {
			err = checkInstallReady(b, ready.Expect != nil)
		}
		ms.Total = time.Since(began).Milliseconds()
		c.logInstall(in.Target, ms, b, err)
		if err != nil {
			return errResult(err), nil, nil
		}
		if in.Timings || ready != nil {
			b = withClientMs(b, ms)
		}
		return textResult(string(b)), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "uninstall",
		Description: "Android only: uninstall an app and its data (404 notInstalled). Claims target.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in uninstallIn) (*mcp.CallToolResult, any, error) {
		q := url.Values{"target": {in.Target}, "package": {in.Package}}
		return jsonResult(c.drive(ctx, in.Target, func() (json.RawMessage, error) {
			b, _, err := c.do(ctx, http.MethodDelete, "/api/install", q, "", nil)
			return b, err
		}))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "camera",
		Description: "Set back camera to a local image, a Mac camera (AVD hostCamera), or clear to restore. Answer's applies says when it takes effect (cameraOpen, boot, live, launch).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in cameraIn) (*mcp.CallToolResult, any, error) {
		q := url.Values{"target": {in.Target}}
		if in.Clear {
			b, _, err := c.do(ctx, http.MethodDelete, "/api/camera", q, "", nil)
			return jsonResult(b, err)
		}
		if in.HostCamera != "" {
			body, _ := json.Marshal(httpapi.CameraHostRequest{HostCamera: in.HostCamera})
			b, _, err := c.do(ctx, http.MethodPost, "/api/camera", q, "application/json", bytes.NewReader(body))
			return jsonResult(b, err)
		}
		if in.Path == "" {
			return errResult(fmt.Errorf("path: an image, hostCamera, or clear")), nil, nil
		}
		body, err := os.ReadFile(in.Path)
		if err != nil {
			return errResult(err), nil, nil
		}
		b, _, err := c.do(ctx, http.MethodPost, "/api/camera", q, "application/octet-stream", bytes.NewReader(body))
		return jsonResult(b, err)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "drop",
		Description: "iOS simulator: paste a local image into the text field at x,y (errors: noPaste, pasteFailed, simcapOutdated)." + driving,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in dropIn) (*mcp.CallToolResult, any, error) {
		if in.Path == "" {
			return errResult(fmt.Errorf("path: an image")), nil, nil
		}
		body, err := os.ReadFile(in.Path)
		if err != nil {
			return errResult(err), nil, nil
		}
		q := url.Values{"target": {in.Target}, "x": {strconv.Itoa(in.X)}, "y": {strconv.Itoa(in.Y)}}
		return jsonResult(c.drive(ctx, in.Target, func() (json.RawMessage, error) {
			b, _, err := c.do(ctx, http.MethodPost, "/api/drop", q, "application/octet-stream", bytes.NewReader(body))
			return b, err
		}))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "push",
		Description: "iOS simulator: send an APNs payload to an app as a push; max 4096 bytes (error: notInstalled)." + driving,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in pushIn) (*mcp.CallToolResult, any, error) {
		if in.Package == "" {
			return errResult(fmt.Errorf("package: a bundle ID")), nil, nil
		}
		if in.Payload == nil {
			return errResult(fmt.Errorf("payload: an APNs object with aps")), nil, nil
		}
		// SetEscapeHTML(false) keeps &, < and > one byte each against the
		// 4096 limit, where json.Marshal spends six.
		var enc bytes.Buffer
		e := json.NewEncoder(&enc)
		e.SetEscapeHTML(false)
		if err := e.Encode(in.Payload); err != nil {
			return errResult(err), nil, nil
		}
		body := bytes.TrimRight(enc.Bytes(), "\n")
		q := url.Values{"target": {in.Target}, "package": {in.Package}}
		return jsonResult(c.drive(ctx, in.Target, func() (json.RawMessage, error) {
			b, _, err := c.do(ctx, http.MethodPost, "/api/push", q, "application/json", bytes.NewReader(body))
			return b, err
		}))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sequence",
		Description: "Run input steps in one call; an error reports the failing step. Returns the ending compact screen (ok with noScreen). Batch predictable flows and end with wait/scroll find." + driving,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in sequenceIn) (*mcp.CallToolResult, any, error) {
		if slices.ContainsFunc(in.Steps, func(s stepIn) bool { return s.Ready != nil }) {
			if err := c.needLaunchReady(ctx); err != nil {
				return errResult(err), nil, nil
			}
		}
		b, err := c.drive(ctx, in.Target, func() (json.RawMessage, error) {
			return c.postJSON(ctx, "/api/sequence", url.Values{"target": {in.Target}}, struct {
				Steps []stepIn `json:"steps"`
			}{in.Steps})
		})
		if err == nil {
			err = checkSequenceReady(in.Steps, b)
		}
		if err != nil {
			res := errResult(err)
			if !in.NoScreen {
				c.appendScreen(ctx, in.Target, res)
			}
			return res, nil, nil
		}
		note := compactSequenceNote(b)
		if !in.NoScreen {
			if screen, ok := c.readCompactScreen(ctx, in.Target); ok {
				if note != "" {
					return &mcp.CallToolResult{Content: []mcp.Content{
						&mcp.TextContent{Text: note},
						&mcp.TextContent{Text: screen},
					}}, nil, nil
				}
				return textResult(screen), nil, nil
			}
		}
		if note != "" {
			return textResult(note), nil, nil
		}
		return textResult("ok"), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "boot",
		Description: "Boot an AVD or iOS simulator (immediate if up or wait=0; poll boot_status on timeout, then boot again before driving). Honors emulatorSlim/simulatorSlim. Holds claim while booting.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in bootIn) (*mcp.CallToolResult, any, error) {
		q := url.Values{"target": {in.Target}}
		if in.Wait != "" {
			q.Set("wait", in.Wait)
		}
		body, err := c.drive(ctx, in.Target, func() (json.RawMessage, error) {
			return c.postJSON(ctx, "/api/devices/boot", q, nil)
		})
		return c.withViewURL(in.Target, body, err)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "boot_status",
		Description: "Check boot progress of an AVD (state, processAlive, adb, boot_completed, log path) or iOS simulator (state, simState). No claim.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in Targeted) (*mcp.CallToolResult, any, error) {
		return jsonResult(c.getJSON(ctx, "/api/devices/boot", url.Values{"target": {in.Target}}))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "apply_preset",
		Description: "Apply a saved device settings preset (unsupported settings skipped; reverts on failure). Claims target.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in applyPresetIn) (*mcp.CallToolResult, any, error) {
		q := url.Values{"target": {in.Target}, "name": {in.Name}}
		return jsonResult(c.drive(ctx, in.Target, func() (json.RawMessage, error) {
			return c.postJSON(ctx, "/api/presets/apply", q, nil)
		}))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "claim",
		Description: "Claim or renew a target (driving tools auto-claim). Pass wait to queue behind another agent.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in claimIn) (*mcp.CallToolResult, any, error) {
		var wait time.Duration
		if in.Wait != "" {
			d, err := parseWait(in.Wait)
			if err != nil {
				return errResult(err), nil, nil
			}
			wait = d
		}
		body, err := c.takeClaim(ctx, in.Target, wait, true)
		return c.withViewURL(in.Target, body, err)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "release",
		Description: "Release this session's claim on a target (also released on exit or after 10m idle).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in Targeted) (*mcp.CallToolResult, any, error) {
		if err := c.release(ctx, in.Target); err != nil {
			return errResult(err), nil, nil
		}
		return textResult("released " + in.Target), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "submit_feedback",
		Description: "Report a bug in loupe itself (not the app under test), once per problem after working around or giving up. Omit tokens, passwords, personal data, and screen contents (may become a public GitHub issue). If answer has notSent, tell the user it stayed local. No claim.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in feedbackIn) (*mcp.CallToolResult, any, error) {
		return jsonResult(c.postJSON(ctx, "/api/feedback", nil, httpapi.FeedbackRequest{
			Title: in.Title, Problem: in.Problem, Repro: in.Repro, ProposedFix: in.ProposedFix, Tool: in.Tool, Target: in.Target,
		}))
	})

	addExtensionTools(s, c)
	addRecordTools(s, c)
	addSnapshotTools(s, c)
	addDeviceTools(s, c)
	addBorrowTools(s, c)
	addPreviewTools(s, c)
	addPullTool(s, c)
	addListFilesTool(s, c)
}

type feedbackIn struct {
	Title       string `json:"title" jsonschema:"one-line issue title"`
	Problem     string `json:"problem" jsonschema:"what you sent, got, and expected"`
	Repro       string `json:"repro,omitempty" jsonschema:"ordered calls/commands"`
	ProposedFix string `json:"proposed_fix" jsonschema:"proposed change to loupe"`
	Tool        string `json:"tool,omitempty" jsonschema:"tool, CLI command, or route"`
	Target      string `json:"target,omitempty" jsonschema:"target id (e.g. avd:<name>, sim:<udid>)"`
}

// addInput registers one POST /api/input tool, its action fixed by build.
func addInput[In any](s *mcp.Server, c *Client, name, desc string, build func(In) (string, httpapi.InputRequest)) {
	mcp.AddTool(s, &mcp.Tool{Name: name, Description: desc},
		func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
			t, req := build(in)
			q := url.Values{"target": {t}}
			if req.Ready != nil {
				if err := c.needLaunchReady(ctx); err != nil {
					return errResult(err), nil, nil
				}
			}
			b, err := c.drive(ctx, t, func() (json.RawMessage, error) {
				// A tap naming a node has no point yet; the server points
				// once it has found one.
				if pointsFirst(req.Action) && req.Match == nil {
					// The cursor starts its trip while the action is on its
					// way, so it reaches the point about when the touch
					// lands. Only the viewers' cursor depends on it, so a
					// failed move is not the action's failure.
					_, _ = c.postJSON(ctx, "/api/input", q, inputBody(httpapi.InputRequest{Action: "move", X: req.X, Y: req.Y}))
				}
				return c.postJSON(ctx, "/api/input", q, inputBody(req))
			})
			if err == nil && req.Ready != nil {
				err = checkReady(b, req.Ready.Expect != nil)
			}
			if err != nil {
				return errResult(err), nil, nil
			}
			res := textResult(compactInputResult(req.Action, b))
			// A scroll lands on a screen the agent has not seen; showing it
			// saves the ui call that would follow.
			if req.Action == "scroll" {
				c.appendScreen(ctx, t, res)
			}
			return res, nil, nil
		})
}

// inputBody encodes req with every coordinate its action requires, 0
// included. InputRequest's omitempty drops a 0, and the server refuses a
// tap at x 0 as one with no x at all. A tap naming a node sends no point.
func inputBody(req httpapi.InputRequest) map[string]any {
	b, _ := json.Marshal(req)
	var body map[string]any
	_ = json.Unmarshal(b, &body)
	if req.Match != nil {
		return body
	}
	coords := map[string]int{"x": req.X, "y": req.Y, "x2": req.X2, "y2": req.Y2}
	for _, field := range httpapi.InputRequiredFields[req.Action] {
		if v, ok := coords[field]; ok {
			body[field] = v
		}
	}
	return body
}

// pointsFirst reports whether an input tool moves the agent's cursor to its
// start point before it acts: every action that touches a point.
func pointsFirst(action string) bool {
	return action == "tap" || action == "swipe" || action == "longPress"
}

// multipartAPKs reads each path into one multipart body, the form
// /api/install takes for a base and its splits.
func multipartAPKs(paths []string) ([]byte, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return nil, "", err
		}
		w, err := mw.CreateFormFile("apk", filepath.Base(p))
		if err == nil {
			_, err = io.Copy(w, f)
		}
		f.Close()
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", p, err)
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

// readCompactScreen fetches the target's interactive tree in compact form.
func (c *Client) readCompactScreen(ctx context.Context, target string) (string, bool) {
	b, err := c.getJSON(ctx, "/api/ui", url.Values{"target": {target}, "interactive": {"1"}})
	if err != nil {
		return "", false
	}
	return compactScreen(b), true
}

// appendScreen adds the target's interactive tree to res, so a sequence's or
// scroll's answer shows where it landed and the agent saves a ui call. A
// failed read leaves res as it was: the input's own answer still stands.
func (c *Client) appendScreen(ctx context.Context, target string, res *mcp.CallToolResult) {
	if screen, ok := c.readCompactScreen(ctx, target); ok {
		res.Content = append(res.Content, &mcp.TextContent{Text: screen})
	}
}

// jsonResult hands the server's JSON back as the tool's text. An HTTP error
// is a tool error, not a protocol one, so the model reads the server's code
// (humanHeld, claimedBy, handsOff) and its retry time and can act on them.
// parseWait reads a wait as the server does: a Go duration ("90s", "10m")
// or a bare number of seconds.
func parseWait(v string) (time.Duration, error) {
	d, err := time.ParseDuration(v)
	if err != nil {
		secs, serr := strconv.ParseFloat(v, 64)
		if serr != nil {
			return 0, fmt.Errorf("wait must be a duration (90s, 10m) or seconds, not %q", v)
		}
		d = time.Duration(secs * float64(time.Second))
	}
	if d < 0 {
		return 0, fmt.Errorf("wait must not be negative, not %q", v)
	}
	return d, nil
}

func jsonResult(b json.RawMessage, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(string(b)), nil, nil
}

// MetaNote marks a text item that is a note about the answer, not part of
// it, such as logcat's note that a dump was cut.
const MetaNote = "loupe/note"

// logTruncatedNote says why a dump holds fewer lines than were asked for,
// from /api/logcat's X-Loupe-Log-Truncated.
func logTruncatedNote(cut string) string {
	switch cut {
	case "":
		return ""
	case target.LogCutSize:
		return "loupe cut this log: it ran past what a dump holds, so these are its newest lines, fewer than asked for."
	case target.LogCutTime:
		return "loupe cut this log: reading further back ran out of time, so these are its newest lines, fewer than asked for."
	}
	return "loupe cut this log (" + cut + "): fewer lines than asked for."
}

func textResult(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

func errResult(err error) *mcp.CallToolResult {
	r := textResult(err.Error())
	r.IsError = true
	return r
}
