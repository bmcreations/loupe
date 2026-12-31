package main

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/flow"
	"github.com/bmcreations/loupe/internal/mcpserver"
)

const flowRunUsage = "loupe flow run <file...> --target id [--var k=v] [--junit out.xml] [--out dir] [--no-video]"

type flowOptions struct {
	cliGlobals
	target, junit string
	noVideo       bool
	vars          map[string]string
	files         []string
}

func parseFlowArgs(args []string) (flowOptions, bool) {
	o := flowOptions{cliGlobals: defaultCLIGlobals(), vars: map[string]string{}}
	o.out = "."
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			o.files = append(o.files, arg)
			continue
		}
		name, value, inline := splitFlag(arg)
		if name == "no-video" && !inline {
			o.noVideo = true
			continue
		}
		if !inline {
			i++
			if i >= len(args) || strings.HasPrefix(args[i], "-") {
				return o, false
			}
			value = args[i]
		}
		if value == "" {
			return o, false
		}
		switch name {
		case "target":
			o.target = value
		case "junit":
			o.junit = value
		case "var":
			key, v, ok := strings.Cut(value, "=")
			if !ok || key == "" || v == "" {
				return o, false
			}
			o.vars[key] = v
		default:
			p := o.ptr(name)
			if p == nil {
				return o, false
			}
			*p = value
		}
	}
	return o, len(o.files) > 0 && o.target != ""
}

type flowSuite struct {
	XMLName  xml.Name   `xml:"testsuite"`
	Name     string     `xml:"name,attr"`
	Tests    int        `xml:"tests,attr"`
	Failures int        `xml:"failures,attr"`
	Errors   int        `xml:"errors,attr"`
	Time     string     `xml:"time,attr"`
	Cases    []flowCase `xml:"testcase"`
}
type flowCase struct {
	Name    string       `xml:"name,attr"`
	Class   string       `xml:"classname,attr"`
	Time    string       `xml:"time,attr"`
	Failure *flowProblem `xml:"failure,omitempty"`
	Error   *flowProblem `xml:"error,omitempty"`
}
type flowProblem struct {
	Code    string `xml:"type,attr"`
	Message string `xml:"message,attr"`
}

func flowSeconds(start time.Time) string { return fmt.Sprintf("%.3f", time.Since(start).Seconds()) }

func runFlowFiles(args []string, out, diag io.Writer) int {
	return runFlowFilesWithLimit(args, out, diag, 10*time.Minute)
}

func runFlowFilesWithLimit(args []string, out, diag io.Writer, limit time.Duration) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(out, flowRunUsage)
		return 0
	}
	opts, ok := parseFlowArgs(args)
	if !ok {
		fmt.Fprintln(diag, "usage:", flowRunUsage)
		return 2
	}
	var flows []*flow.Flow
	for _, path := range opts.files {
		f, err := flow.LoadWithVars(path, opts.vars)
		if err != nil {
			fmt.Fprintf(diag, "%s:%v\n", path, err)
			return 2
		}
		path = f.Redact(path)
		for _, warning := range f.Warnings {
			fmt.Fprintf(diag, "%s:%s\n", path, warning)
		}
		flows = append(flows, f)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	start := time.Now()
	suite := flowSuite{Name: "loupe flow", Tests: len(flows)}
	client, release, code := opts.claim(ctx)
	phase := "claim"
	exit := 0
	videos := map[string]bool{}
	for i, f := range flows {
		path := f.Redact(opts.files[i])
		tc := flowCase{Name: path, Class: "loupe.flow"}
		began := time.Now()
		var fail *mcpserver.FlowFailure
		if code != "" {
			fail = &mcpserver.FlowFailure{Code: code, Exit: 3}
		} else {
			base := filepath.Base(path)
			stem := strings.TrimSuffix(base, filepath.Ext(base))
			dst := filepath.Join(opts.out, stem+".mp4")
			for n := 2; videos[dst]; n++ {
				dst = filepath.Join(opts.out, fmt.Sprintf("%s-%d.mp4", stem, n))
			}
			videos[dst] = true
			fail = opts.runFile(ctx, client, f, dst, diag, limit)
		}
		tc.Time = flowSeconds(began)
		if fail == nil {
			fmt.Fprintf(out, "%s: ok\n", path)
		} else {
			where := phase
			if fail.Step > 0 {
				where = fmt.Sprintf("step %d, line %d", fail.Step, fail.Line)
				if fail.Batch {
					where = "batch starting at " + where
				}
			}
			safeCode := f.Redact(fail.Code)
			problem := &flowProblem{Code: safeCode, Message: where + ": " + safeCode}
			fmt.Fprintf(diag, "%s: %s\n", path, problem.Message)
			if fail.Exit == 1 {
				suite.Failures++
				tc.Failure = problem
			} else {
				suite.Errors++
				if fail.Step != 0 {
					code, phase = fail.Code, "stopped after previous error"
				}
				tc.Error = problem
			}
			exit = max(exit, fail.Exit)
		}
		suite.Cases = append(suite.Cases, tc)
	}
	if release != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := release(cleanup); err != nil {
			fmt.Fprintln(diag, "could not release the flow claim")
			exit = 3
		}
		cancel()
	}
	if opts.junit != "" {
		suite.Time = flowSeconds(start)
		data, err := xml.MarshalIndent(suite, "", "  ")
		if err != nil || os.MkdirAll(filepath.Dir(opts.junit), 0700) != nil || os.WriteFile(opts.junit, append(data, '\n'), 0600) != nil {
			fmt.Fprintln(diag, "could not write JUnit report")
			return 3
		}
	}
	return exit
}

func (o flowOptions) claim(ctx context.Context) (*mcpserver.Client, func(context.Context) error, string) {
	addr, token, err := clientEndpoint(ctx, o.server, o.token, nil)
	if err != nil {
		return nil, nil, "endpointUnavailable"
	}
	client, err := mcpserver.NewClient(addr, token, o.agent)
	if err != nil {
		return nil, nil, "invalidServer"
	}
	client.SetSession(o.session)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	release, code := client.ClaimFlow(ctx, o.target)
	return client, release, code
}

func (o flowOptions) runFile(ctx context.Context, client *mcpserver.Client, f *flow.Flow, dst string, diag io.Writer, limit time.Duration) *mcpserver.FlowFailure {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var finish func(string) error
	if !o.noVideo {
		finish = client.StartFlowVideo(ctx, o.target)
		if finish == nil {
			fmt.Fprintln(diag, "warning: cannot start recording, no video")
		}
	}
	fail := client.RunFlow(ctx, o.target, f.Steps)
	// A file deadline ends this file. Canceling the parent stops the suite.
	if fail != nil && ctx.Err() == context.DeadlineExceeded {
		fail.Code, fail.Exit = "timeout", 1
	}
	if finish != nil {
		if fail == nil {
			dst = ""
		}
		if err := finish(dst); err != nil {
			if fail == nil {
				fmt.Fprintln(diag, "warning: could not stop or delete recording")
			} else {
				fmt.Fprintln(diag, "warning: could not save recording, no video")
			}
		}
	}
	return fail
}
