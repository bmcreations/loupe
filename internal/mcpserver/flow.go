package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/flow"
	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/target"
)

// FlowFailure is safe for CLI and JUnit output. A server's message, echoed
// step, matched node and even an unrecognised code may include a secret.
type FlowFailure struct {
	Step, Line int
	Batch      bool // The server did not identify a failed step.
	Code       string
	Exit       int
	retry      bool
}

func flowCode(code string, status int) string {
	switch code {
	case "noMatch", "expectMissing", "expectMismatch", "ambiguous", "touchRejected", "promptBlocked",
		"promptGone", "hubHeld", "humanHeld", "claimedBy", "claimLapsed", "claimLockBusy", "handsOff",
		"busy", "interrupted", "unreadInterrupt", "runnerStarting", "runnerUnavailable",
		"phoneUnreachable", "phoneDeliveryUnknown", "notInstalled", "noLaunchActivity",
		"appNotRunning", "noSuchActivity", "noHandler", "noCameraShim", "notSupported", "unsupported",
		"serverDown", "peerAuthFailed", "unsupportedProtocol", "certChanged", "notForeground",
		"noTree", "unsettled", "notDrawn", "exited", "readyUnsupported", "canceled", "simcapOutdated",
		"noPaste", "pasteFailed":
		return code
	}
	if status > 0 {
		return fmt.Sprintf("HTTP%d", status)
	}
	return "unreachable"
}

func flowError(err error) string {
	var api *APIError
	if errors.As(err, &api) {
		return flowCode(api.Body.Code, api.Status)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	return "unreachable"
}

// ClaimFlow checks ownership before claiming. A hub lists peer claims only
// on /api/targets. A local serial alias can resolve to a canonical AVD id in
// the POST reply. Never guess ownership if the initial read failed.
func (c *Client) ClaimFlow(ctx context.Context, id string) (release func(context.Context) error, code string) {
	c.http = c.noFollow // a redirect must never replay a sequence or send credentials elsewhere
	var prior []httpapi.ClaimInfo
	if strings.Contains(id, "/") {
		raw, err := c.getJSON(ctx, "/api/targets", nil)
		if err != nil {
			return nil, flowError(err)
		}
		var rows []httpapi.TargetInfo
		if json.Unmarshal(raw, &rows) != nil {
			return nil, "invalidTargets"
		}
		found := false
		for _, row := range rows {
			if row.ID == id {
				found = true
				if row.Claim != nil {
					prior = append(prior, *row.Claim)
					prior[0].Target = id
				}
				break
			}
		}
		if !found {
			return nil, "unknownTarget"
		}
	} else {
		raw, err := c.getJSON(ctx, "/api/claims", nil)
		if err != nil {
			return nil, flowError(err)
		}
		if json.Unmarshal(raw, &prior) != nil || prior == nil {
			return nil, "invalidClaims"
		}
	}
	for _, p := range prior {
		if p.Target == id && c.is(httpapi.FlagRecipient{Session: p.Session, Agent: p.Agent}) {
			return nil, ""
		}
	}
	raw, err := c.postJSON(ctx, "/api/claims", url.Values{"target": {id}}, nil)
	if err != nil {
		return nil, flowError(err)
	}
	var got httpapi.ClaimInfo
	if json.Unmarshal(raw, &got) != nil || got.Target == "" {
		return nil, "invalidClaim"
	}
	for _, p := range prior {
		if p.Target == got.Target && p.Since.Equal(got.Since) {
			return nil, ""
		}
	}
	return func(ctx context.Context) error { return c.release(ctx, got.Target) }, ""
}

// RunFlow numbers leaf steps from one. A second attempt keeps its original
// numbers, even when the body spans more than one sequence request.
func (c *Client) RunFlow(ctx context.Context, id string, steps []flow.Step) *FlowFailure {
	number := 1
	for len(steps) > 0 {
		n := 0
		for n < len(steps) && steps[n].Times == 0 {
			n++
		}
		if n > 0 {
			if fail := c.flowSteps(ctx, id, steps[:n], number); fail != nil {
				return fail
			}
			steps = steps[n:]
			number += n
			continue
		}
		block := steps[0]
		for attempt := 1; attempt <= block.Times; attempt++ {
			fail := c.flowSteps(ctx, id, block.Steps, number)
			if fail == nil {
				break
			}
			if !fail.retry || attempt == block.Times {
				return fail
			}
		}
		number += len(block.Steps)
		steps = steps[1:]
	}
	return nil
}

func (c *Client) flowSteps(ctx context.Context, id string, steps []flow.Step, number int) *FlowFailure {
	for len(steps) > 0 {
		var inputs []map[string]any
		size := len(`{"steps":[]}`)
		for _, s := range steps[:min(len(steps), httpapi.MaxSequenceSteps)] {
			if s.WaitMs > target.MaxMatchWaitMs && len(inputs) > 0 {
				break
			}
			// The sequence handler also limits the encoded request to 256 KiB.
			size += s.InputBytes + 1
			if size > 256<<10 {
				break
			}
			inputs = append(inputs, s.Input)
			if s.WaitMs > target.MaxMatchWaitMs {
				break
			}
		}
		// Only a read-only wait can span several server deadlines. Keep it
		// separate so no preceding action is sent a second time.
		remaining := steps[0].WaitMs
		for {
			fail := c.flowSequence(ctx, id, steps[:len(inputs)], inputs, number)
			if fail == nil {
				break
			}
			remaining -= target.MaxMatchWaitMs
			if !fail.retry || fail.Code != "noMatch" || remaining <= 0 {
				return fail
			}
			match := maps.Clone(steps[0].Input["match"].(map[string]any))
			match["waitMs"] = min(remaining, target.MaxMatchWaitMs)
			inputs[0] = map[string]any{"action": "wait", "match": match}
		}
		steps = steps[len(inputs):]
		number += len(inputs)
	}
	return nil
}

func (c *Client) flowSequence(ctx context.Context, id string, steps []flow.Step, inputs []map[string]any, number int) *FlowFailure {
	failure := func(i int, code string) *FlowFailure {
		return &FlowFailure{Step: number + i, Line: steps[i].Line, Code: code, Exit: 3}
	}
	batchFailure := func(code string) *FlowFailure {
		f := failure(0, code)
		f.Batch = true
		return f
	}
	for i, input := range inputs {
		if input["ready"] != nil {
			if err := c.needLaunchReady(ctx); err != nil {
				return failure(i, "readyUnsupported")
			}
			break
		}
	}
	data, err := json.Marshal(map[string]any{"steps": inputs})
	if err != nil {
		return batchFailure("invalidSequence")
	}
	status, _, raw, err := c.send(ctx, c.noFollow, http.MethodPost, "/api/sequence", url.Values{"target": {id}}, "application/json", bytes.NewReader(data), 0)
	if err != nil {
		return batchFailure(flowError(err))
	}
	var seq httpapi.SequenceResponse
	if json.Unmarshal(raw, &seq) != nil || len(seq.Steps) > len(steps) {
		return batchFailure("invalidSequence")
	}
	if len(seq.Steps) == 0 {
		f := batchFailure(flowCode(seq.Code, status))
		if status == http.StatusBadRequest {
			f.Exit = 1
		}
		return f
	}
	for i, reply := range seq.Steps {
		if reply.Status == 200 {
			var result struct {
				OK bool `json:"ok"`
			}
			if json.Unmarshal(reply.Body, &result) != nil || !result.OK {
				return failure(i, "unconfirmedInput")
			}
			if ready, ok := inputs[i]["ready"].(map[string]any); ok && checkReady(reply.Body, ready["expect"] != nil) != nil {
				return failure(i, "unconfirmedLaunch")
			}
			continue
		}
		var detail httpapi.ErrorResponse
		if seq.OK || seq.Failed == nil || *seq.Failed != i || i != len(seq.Steps)-1 || reply.Status != status || json.Unmarshal(reply.Body, &detail) != nil || detail.Code != seq.Code {
			return failure(i, "invalidSequence")
		}
		f := failure(i, flowCode(seq.Code, status))
		f.retry = (status == 404 && seq.Code == httpapi.ErrCodeNoMatch) ||
			(status == 504 && seq.Code == httpapi.ErrCodeExpectMissing) ||
			(status == 409 && seq.Code == httpapi.ErrCodeExpectMismatch)

		// Whether a block can be retried and whether another file can
		// run are independent. Most rejected inputs fail this file only.
		switch seq.Code {
		case "claimedBy", "claimLapsed", "claimLockBusy", "handsOff", "humanHeld", "hubHeld", "busy",
			"interrupted", "unreadInterrupt", "canceled", "serverDown", "peerAuthFailed", "phoneUnreachable", "phoneDeliveryUnknown":
		case "notForeground", "noTree", "unsettled", "notDrawn", "exited", "notSupported", "readyUnsupported":
			f.Exit = 1
		default:
			if f.retry || (status >= 400 && status < 500 && status != 401 && status != 403 && status != 408) || status == 501 {
				f.Exit = 1
			}
		}
		return f
	}
	if !seq.OK || status != 200 || seq.Failed != nil || len(seq.Steps) != len(steps) {
		return batchFailure("invalidSequence")
	}
	return nil
}

// StartFlowVideo returns a finalizer only for a recording this call started.
// An already-recording 409 also contains an id, which belongs to someone else.
func (c *Client) StartFlowVideo(ctx context.Context, id string) func(string) error {
	raw, err := c.startRecording(ctx, id)
	var start httpapi.RecordStartResponse
	if err != nil || json.Unmarshal(raw, &start) != nil || start.ID == "" || strings.ContainsAny(start.ID, "/\\.") {
		return nil
	}
	// The encoder starts on its next keyframe. Give fast failures a
	// frame to save, without blocking the run on a missing metadata route.
	wait, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for wait.Err() == nil {
		raw, err := c.getJSON(wait, recordPath(start.ID, ""), nil)
		var meta httpapi.RecordMeta
		if err != nil || json.Unmarshal(raw, &meta) != nil || meta.Frames > 0 || !meta.InProgress {
			break
		}
		select {
		case <-wait.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
	return func(dst string) error {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := c.postJSON(ctx, recordPath(start.ID, "/stop"), nil, nil); err != nil {
			return err
		}
		if dst == "" {
			_, _, err := c.do(ctx, http.MethodDelete, recordPath(start.ID, ""), nil, "", nil)
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			return err
		}
		// Keep the streamed .part file private even when --out already exists.
		tmp, err := os.MkdirTemp(filepath.Dir(dst), ".flow-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		file := filepath.Join(tmp, "failure.mp4")
		if _, err := c.download(ctx, recordPath(start.ID, ".mp4"), file); err != nil {
			return err
		}
		if err := os.Chmod(file, 0600); err != nil {
			return err
		}
		return os.Rename(file, dst)
	}
}
