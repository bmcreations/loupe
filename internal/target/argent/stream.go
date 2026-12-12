package argent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Argent Cloud streams a simulator's screen over MoQ (Media over QUIC, on
// WebTransport), not a WebSocket. `argent-cloud stream-info <udid> --json`
// prints the MoQ URL, a certificate fingerprint and a token; loupe has no MoQ
// client, so a target cannot open a live stream and Open says so. Screenshots,
// taps, swipes and simctl actions all go through the CLI and still work.
//
// The stream-info JSON field names are not documented. The parser below
// accepts the likely spellings and is the only place that knows them.

// ErrNoMoQClient is what Open answers: the stream exists, loupe cannot read it.
var ErrNoMoQClient = errors.New("argent: live video is not available: Argent Cloud streams over MoQ and loupe has no MoQ client")

// StreamInfo is what `stream-info --json` reports for one simulator.
type StreamInfo struct {
	URL         string
	Fingerprint string
	Token       string
}

var (
	streamURLKeys         = []string{"url", "moq_url", "moqUrl", "relay", "relay_url", "relayUrl"}
	streamFingerprintKeys = []string{"fingerprint", "cert_fingerprint", "certFingerprint", "certificate_fingerprint", "certificateFingerprint"}
	streamTokenKeys       = []string{"token", "jwt", "access_token", "accessToken"}
)

// ParseStreamInfo decodes `stream-info --json` tolerantly: string fields under
// any of the known spellings, at the top level or under a "stream" object.
func ParseStreamInfo(raw []byte) (StreamInfo, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return StreamInfo{}, fmt.Errorf("parse stream-info: %w", err)
	}
	if inner, ok := top["stream"]; ok {
		var m map[string]json.RawMessage
		if json.Unmarshal(inner, &m) == nil {
			top = m
		}
	}
	pick := func(keys []string) string {
		for _, k := range keys {
			var s string
			if json.Unmarshal(top[k], &s) == nil && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		return ""
	}
	info := StreamInfo{URL: pick(streamURLKeys), Fingerprint: pick(streamFingerprintKeys), Token: pick(streamTokenKeys)}
	if info.URL == "" {
		return StreamInfo{}, errors.New("parse stream-info: no stream URL")
	}
	return info, nil
}

// StreamInfo runs `stream-info <udid> --json` for the simulator.
func (t *Target) StreamInfo(ctx context.Context) (StreamInfo, error) {
	udid, err := t.requireUDID()
	if err != nil {
		return StreamInfo{}, err
	}
	out, stderr, err := t.runCLI(ctx, nil, "stream-info", udid, "--json")
	if err != nil {
		return StreamInfo{}, cliError("stream-info", stderr, err, t.currentAPIKey())
	}
	info, err := ParseStreamInfo(out)
	if err != nil {
		return StreamInfo{}, err
	}
	return info, nil
}

// streamHost is the host of the MoQ URL, for an error message: never the
// path, query or token.
func streamHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}
