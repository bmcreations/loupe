package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/bmcreations/loupe/internal/mcpserver"
)

const likelySourceUsage = `usage: loupe likely-source < node.json

Guesses which lines under the current directory draw a node, from
{"id":"…","text":"…","desc":"…","parentId":"…"} as the inspector reports it.
Prints {"hits":[{"file":"…","line":1,"why":"…"}],"partial":false}: up to four
lines that name the node, which is not a mapping from the view to its code.
It needs no server or token.
`

const (
	likelyInputMax = 64 << 10
	likelyFieldMax = 2048
)

// runLikelySource is `loupe likely-source`, which an editor runs where the
// project is. The node comes on stdin, so screen text never shows in a process
// list, and nothing of it is repeated in an error.
func runLikelySource(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "-help" || args[0] == "--help") {
		fmt.Fprint(stdout, likelySourceUsage)
		return 0
	}
	if len(args) > 0 {
		fmt.Fprint(stderr, likelySourceUsage)
		return 2
	}
	q, err := readLikelyQuery(stdin)
	if err != nil {
		fmt.Fprintf(stderr, "loupe likely-source: %v\n", err)
		return 2
	}
	root, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "loupe likely-source: %v\n", err)
		return 1
	}
	if err := json.NewEncoder(stdout).Encode(mcpserver.LikelySource(root, q)); err != nil {
		return 1
	}
	return 0
}

func readLikelyQuery(r io.Reader) (mcpserver.LikelyQuery, error) {
	var q mcpserver.LikelyQuery
	b, err := io.ReadAll(io.LimitReader(r, likelyInputMax+1))
	if err != nil {
		return q, fmt.Errorf("cannot read stdin")
	}
	if len(b) > likelyInputMax {
		return q, fmt.Errorf("the node is over %d bytes", likelyInputMax)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&q); err != nil {
		return q, fmt.Errorf("stdin is not a node as JSON")
	}
	if _, err := dec.Token(); err != io.EOF {
		return q, fmt.Errorf("stdin holds more than one node")
	}
	for _, f := range []string{q.ID, q.Text, q.Desc, q.ParentID} {
		if len(f) > likelyFieldMax {
			return q, fmt.Errorf("a field is over %d bytes", likelyFieldMax)
		}
	}
	if q.ID == "" && q.Text == "" && q.Desc == "" {
		return q, fmt.Errorf("the node has no id, text or desc")
	}
	return q, nil
}
