package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/extmgr"
	"github.com/bmcreations/loupe/internal/httpapi"
)

// `loupe ext add` and `loupe ext remove` change what loupe runs on this Mac,
// so like `loupe pair` they take the master token, and the server takes them
// only over loopback. See docs/extensions.md, "Managed extensions".

const extUsage = `usage: loupe ext add <name> [-ref <ref>]
       loupe ext add [<name>] -url <repo> [-ref <ref>]
       loupe ext remove <name>
each also takes -server and -token`

// extCommand is a parsed `loupe ext add` or `loupe ext remove`.
type extCommand struct {
	verb, server, token string
	// req is add's body; remove uses only its Name.
	req httpapi.ManagedExtensionRequest
}

// errExtUsage is a parse error parseExtArgs has already reported.
var errExtUsage = errors.New("usage")

// parseExtArgs parses verb's arguments. A name may come before, after or
// between the flags. It reports a bad command line on stderr itself.
func parseExtArgs(verb string, args []string, stderr io.Writer) (extCommand, error) {
	c := extCommand{verb: verb}
	fs := flag.NewFlagSet("loupe ext "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, extUsage)
		fs.PrintDefaults()
	}
	fs.StringVar(&c.server, "server", defaultCLIGlobals().server, "the loupe server (default: LOUPE_URL, then https://localhost:18456)")
	fs.StringVar(&c.token, "token", "", "master token (default: LOUPE_TOKEN, then the server's token file)")
	if verb == "add" {
		fs.StringVar(&c.req.URL, "url", "", "a repository loupe's index doesn't list")
		fs.StringVar(&c.req.Ref, "ref", "", "a branch, tag or commit to track in place of the index's pin")
	}
	var names []string
	for {
		if err := fs.Parse(args); err != nil {
			return c, errExtUsage
		}
		if fs.NArg() == 0 {
			break
		}
		names = append(names, fs.Arg(0))
		args = fs.Args()[1:]
	}
	bad := func(msg string) (extCommand, error) {
		fmt.Fprintf(stderr, "loupe ext %s: %s\n", verb, msg)
		fs.Usage()
		return c, errExtUsage
	}
	switch {
	case len(names) > 1:
		return bad(fmt.Sprintf("one name, not %d", len(names)))
	case len(names) == 0 && (verb != "add" || c.req.URL == ""):
		return bad("which extension?")
	}
	if len(names) == 1 {
		c.req.Name = names[0]
	}
	return c, nil
}

func runExtAdd(args []string) int    { return runExt("add", args, os.Stdout, os.Stderr) }
func runExtRemove(args []string) int { return runExt("remove", args, os.Stdout, os.Stderr) }

// runExt sends verb to the server. It prints the server's answer to stdout,
// and what a person should read alongside it to stderr.
func runExt(verb string, args []string, stdout, stderr io.Writer) int {
	cmd, err := parseExtArgs(verb, args, stderr)
	if err != nil {
		return 2
	}
	prefix := "loupe ext " + verb + ":"
	c, err := newAdminClient(cmd.server, cmd.token)
	if err != nil {
		fmt.Fprintln(stderr, prefix, err)
		return 1
	}
	// A first add clones and builds before it answers.
	c.http.Timeout = 10 * time.Minute
	const path = "/api/extensions/managed"
	var (
		status int
		raw    []byte
	)
	if verb == "add" {
		cmd.req.Env = allowlistedEnv()
		status, raw, err = c.exchange(context.Background(), http.MethodPost, path, cmd.req)
	} else {
		status, raw, err = c.exchange(context.Background(), http.MethodDelete, path+"?name="+url.QueryEscape(cmd.req.Name), nil)
	}
	if err != nil {
		fmt.Fprintln(stderr, prefix, err)
		return 1
	}
	if unsupported(status, path, raw) {
		fmt.Fprintln(stderr, prefix, "this server does not manage extensions; update it")
		return 1
	}
	if status/100 != 2 {
		msg := strings.TrimSpace(string(raw))
		var e httpapi.ErrorResponse
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			msg = e.Error
		}
		fmt.Fprintf(stderr, "%s %d: %s\n", prefix, status, msg)
		return 1
	}
	stdout.Write(raw)
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		fmt.Fprintln(stdout)
	}
	if verb != "add" {
		return 0
	}
	var st extmgr.Status
	if err := json.Unmarshal(raw, &st); err != nil {
		fmt.Fprintln(stderr, prefix, "reading the answer:", err)
		return 1
	}
	if st.Log != "" {
		fmt.Fprintf(stderr, "log: %s\n", st.Log)
	}
	if !st.Official {
		fmt.Fprintf(stderr, "not an official extension: %s at %s. It runs on this Mac with loupe's token.\n", st.URL, st.Commit)
	}
	return 0
}

// allowlistedEnv is the variables extmgr takes from the caller that are set
// in this shell: launchd starts loupe without the shell's JAVA_HOME or PATH,
// and a build needs them.
func allowlistedEnv() map[string]string {
	env := map[string]string{}
	for _, k := range extmgr.EnvAllowlist {
		if v := os.Getenv(k); v != "" {
			env[k] = v
		}
	}
	if len(env) == 0 {
		return nil
	}
	return env
}
