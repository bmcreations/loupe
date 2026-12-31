package mcpserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/bmcreations/loupe/internal/httpapi"
)

// installClientMs is where an install call's time went in this process, which
// the server's spans cannot see, in milliseconds.
type installClientMs struct {
	// Zip is reading the build, and zipping a .app, before any request.
	Zip int64 `json:"zip"`
	// Claim is reading and taking the claim; 0 without launch.
	Claim int64 `json:"claim"`
	// Request is from sending the upload to the last byte of the answer.
	Request int64 `json:"request"`
	Total   int64 `json:"total"`
}

// slowClientSpanMs is how long a span takes before the log names it.
const slowClientSpanMs = 2000

// withClientMs adds clientMs to the server's answer, leaving the rest of it
// byte for byte. An answer that is not a JSON object is returned as it is.
func withClientMs(b json.RawMessage, ms installClientMs) json.RawMessage {
	t := bytes.TrimSpace(b)
	if !json.Valid(t) || len(t) == 0 || t[0] != '{' {
		return b
	}
	extra, err := json.Marshal(ms)
	if err != nil {
		return b
	}
	head, sep := t[:len(t)-1], ","
	if len(bytes.TrimSpace(head[1:])) == 0 {
		sep = ""
	}
	return fmt.Appendf(nil, `%s%s"clientMs":%s}`, head, sep, extra)
}

// logInstall writes an install call's spans to the log, the server's beside
// this process's, and names the slow ones. Only extract timing fields from errors.
func (c *Client) logInstall(target string, ms installClientMs, b json.RawMessage, err error) {
	if c.Log == nil {
		return
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		b = json.RawMessage(apiErr.Raw)
	}
	var answer struct {
		Spans *httpapi.InstallSpans `json:"spans,omitempty"`
	}
	_ = json.Unmarshal(b, &answer)
	line, err := json.Marshal(struct {
		ClientMs installClientMs       `json:"clientMs"`
		Spans    *httpapi.InstallSpans `json:"spans,omitempty"`
	}{ms, answer.Spans})
	if err != nil {
		return
	}
	c.Log.Printf("install %s: %s", target, line)
	for _, s := range []struct {
		name string
		ms   int64
	}{{"zip", ms.Zip}, {"claim", ms.Claim}, {"request", ms.Request}} {
		if s.ms > slowClientSpanMs {
			c.Log.Printf("install %s: %s took %d ms", target, s.name, s.ms)
		}
	}
}
