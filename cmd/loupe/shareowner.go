package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
)

// The owner connection ties a share to the command that made it. startShare
// asks the server to hold the creating request open (ShareRequest.Hold), and
// the server revokes the share when that connection ends: Ctrl-C, the
// command dying however it dies, the server stopping or restarting. So no
// share outlives the `loupe share` or `loupe mcp -share` that runs it, even
// when the DELETE in teardown never lands.

var (
	// shareHoldFirst bounds the wait for the share itself, the first line.
	shareHoldFirst = 15 * time.Second
	// shareHoldSilence is the longest gap between the server's lines (it
	// writes every 2s) before the server counts as lost.
	shareHoldSilence = 10 * time.Second
	// shareConfirmWait bounds the status read that confirms a revoke the
	// DELETE did not.
	shareConfirmWait = 2 * time.Second
)

// errHoldUnsupported is a server too old to hold a share: one it would let
// outlive this command is not handed out.
var errHoldUnsupported = errors.New("this loupe server cannot tie a share to the command that made it; update the server")

// shareHold is a held POST /api/shares: open while the share runs.
type shareHold struct {
	cancel context.CancelFunc
	body   io.ReadCloser
	done   chan struct{}
	// closing is set when this side ends the connection on purpose.
	closing atomic.Bool
	// silent is set when the server wrote nothing for shareHoldSilence.
	silent atomic.Bool

	mu sync.Mutex
	// why is the cause the server gave when the share ended under it:
	// "revoke" or "deadline".
	why string
	// err is how the connection was lost, when it was.
	err error
}

// openShareHold creates the share on a held connection. ctx aborts the
// start only; the connection lasts until close or the server ends it.
func openShareHold(ctx context.Context, admin *adminClient, req httpapi.ShareRequest) (httpapi.ShareResponse, *shareHold, error) {
	req.Hold = true
	b, err := json.Marshal(req)
	if err != nil {
		return httpapi.ShareResponse{}, nil, err
	}
	admin.mu.Lock()
	base := *admin.base
	admin.mu.Unlock()
	hctx, cancel := context.WithCancel(context.Background())
	stopAbort := context.AfterFunc(ctx, cancel)
	defer stopAbort()
	first := time.AfterFunc(shareHoldFirst, cancel)
	defer first.Stop()

	hreq, err := http.NewRequestWithContext(hctx, http.MethodPost, base.String()+"/api/shares", bytes.NewReader(b))
	if err != nil {
		cancel()
		return httpapi.ShareResponse{}, nil, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Authorization", "Bearer "+admin.token)
	// No client timeout: the response lasts as long as the share.
	resp, err := (&http.Client{Transport: admin.http.Transport}).Do(hreq)
	if err != nil {
		cancel()
		return httpapi.ShareResponse{}, nil, err
	}
	if resp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		cancel()
		if unsupported(resp.StatusCode, "/api/shares", raw) {
			return httpapi.ShareResponse{}, nil, errors.New("this server does not support pairing; update it")
		}
		var e httpapi.ErrorResponse
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			return httpapi.ShareResponse{}, nil, fmt.Errorf("POST /api/shares: %d: %s", resp.StatusCode, e.Error)
		}
		return httpapi.ShareResponse{}, nil, fmt.Errorf("POST /api/shares: %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/x-ndjson") {
		// A server that ignores hold answered a plain share, live until
		// its deadline whatever happens here: revoke it at once.
		var created httpapi.ShareResponse
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&created)
		resp.Body.Close()
		cancel()
		if created.ID != "" {
			rctx, rcancel := context.WithTimeout(context.Background(), shareRevokeWait)
			defer rcancel()
			var out httpapi.RevokeResponse
			if err := admin.doCtx(rctx, http.MethodDelete, "/api/shares/"+url.PathEscape(created.ID), nil, &out); err != nil {
				return httpapi.ShareResponse{}, nil, fmt.Errorf("%w; revoking the share it made: %v; run `loupe sessions revoke %s`", errHoldUnsupported, err, created.ID)
			}
		}
		return httpapi.ShareResponse{}, nil, errHoldUnsupported
	}
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadBytes('\n')
	var created httpapi.ShareResponse
	if err == nil {
		err = json.Unmarshal(line, &created)
	}
	if err == nil && created.ID == "" {
		err = errors.New("no share id")
	}
	if err != nil {
		// Closing the connection revokes whatever the server made.
		resp.Body.Close()
		cancel()
		return httpapi.ShareResponse{}, nil, fmt.Errorf("reading the new share: %w", err)
	}
	h := &shareHold{cancel: cancel, body: resp.Body, done: make(chan struct{})}
	go h.read(br)
	return created, h, nil
}

// read follows the server's lines until the share ends, the connection
// drops, or the server goes quiet.
func (h *shareHold) read(br *bufio.Reader) {
	defer close(h.done)
	quiet := time.AfterFunc(shareHoldSilence, func() {
		h.silent.Store(true)
		h.cancel()
	})
	defer quiet.Stop()
	for {
		line, err := br.ReadBytes('\n')
		if err != nil {
			h.lost(err)
			return
		}
		quiet.Reset(shareHoldSilence)
		var ev httpapi.ShareHoldEvent
		if json.Unmarshal(line, &ev) != nil || ev.Event != "ended" {
			continue
		}
		h.mu.Lock()
		h.why = ev.Why
		if h.why == "" {
			h.why = "revoke"
		}
		h.mu.Unlock()
		return
	}
}

func (h *shareHold) lost(err error) {
	if h.closing.Load() {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.silent.Load() {
		h.err = fmt.Errorf("no word from the loupe server for %s", shareHoldSilence)
		return
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		h.err = errors.New("the loupe server closed the share's owner connection")
		return
	}
	h.err = fmt.Errorf("the share's owner connection to the loupe server failed: %v", err)
}

// Done is closed once the connection has ended, from either side.
func (h *shareHold) Done() <-chan struct{} { return h.done }

// result is why the connection ended: the server's cause when it ended the
// share, or how it was lost. Both are empty after close.
func (h *shareHold) result() (why string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.why, h.err
}

// close ends the connection, which revokes the share on the server.
func (h *shareHold) close() {
	h.closing.Store(true)
	h.cancel()
	_ = h.body.Close()
	<-h.done
}

// holdEnd turns the end of the owner connection into teardown's reason and
// error.
func holdEnd(h *shareHold) (reason string, err error) {
	why, lost := h.result()
	switch {
	case lost != nil:
		return "server", fmt.Errorf("%v; the share has ended; run `loupe share` again to share again", lost)
	case why == "deadline":
		return "expired", nil
	default:
		return "revoked", nil
	}
}

// confirmRevoked reports whether a share the DELETE could not revoke has
// ended anyway: nothing listens where the server was (a held share is
// revoked when the server starts), or the server lists it as not live.
func (rs *runningShare) confirmRevoked(deleteErr error) bool {
	if errors.Is(deleteErr, syscall.ECONNREFUSED) {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), shareConfirmWait)
	defer cancel()
	var shares []httpapi.ShareInfo
	err := rs.admin.doCtx(ctx, http.MethodGet, "/api/shares", nil, &shares)
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	if err != nil {
		return false
	}
	for _, s := range shares {
		if s.ID == rs.Details.ID {
			return !s.Live
		}
	}
	return true
}
