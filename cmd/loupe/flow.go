package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/bmcreations/loupe/internal/flow"
)

func runFlow(args []string, out, diag io.Writer) int {
	const usage = "usage: loupe flow check <file...>\n       " + flowRunUsage
	if len(args) > 0 && args[0] == "run" {
		return runFlowFiles(args[1:], out, diag)
	}
	if len(args) > 0 && args[0] == "check" {
		args = args[1:]
	} else if len(args) != 1 || (args[0] != "-h" && args[0] != "--help") {
		fmt.Fprintln(diag, usage)
		return 2
	}
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(out, usage+"\nCheck YAML flows locally without a server or device.")
		return 0
	}
	if len(args) == 0 {
		fmt.Fprintln(diag, usage)
		return 2
	}
	code := 0
	for _, path := range args {
		if strings.HasPrefix(path, "-") {
			fmt.Fprintln(diag, usage)
			return 2
		}
		f, err := flow.Load(path)
		if err != nil {
			fmt.Fprintf(diag, "%s:%v\n", path, err)
			code = 2
			continue
		}
		for _, warning := range f.Warnings {
			fmt.Fprintf(diag, "%s:%s\n", path, warning)
		}
		fmt.Fprintf(out, "%s: ok\n", path)
	}
	return code
}
