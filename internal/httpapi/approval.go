package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/internal/peer"
)

type approvalInbox struct {
	sync.Mutex
	listening time.Time
	pending   *approval
	limit     *pairLimiter
}

type approval struct {
	ApprovalInfo
	decision chan bool
}

// ApprovalInfo is visible only to the local app while a request is pending.
type ApprovalInfo struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Digits  string `json:"digits"`
	Address string `json:"address"`
}

// ApprovalRequest either starts a comparison or answers a pending request.
type ApprovalRequest struct {
	ID      string `json:"id,omitempty"`
	URL     string `json:"url,omitempty"`
	Label   string `json:"label,omitempty"`
	Approve *bool  `json:"approve,omitempty"`
}

// ApprovalEvent is one line of the local response stream.
type ApprovalEvent struct {
	Digits      string `json:"digits,omitempty"`
	Code        string `json:"code,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Error       string `json:"error,omitempty"`
}

// Bind the comparison to this TLS connection. The requester uses a fresh connection per attempt. Neither
// endpoint accepts a comparison value supplied by the other Mac.
func approvalDigits(cs *tls.ConnectionState) (string, error) {
	key, err := cs.ExportKeyingMaterial("EXPORTER-Loupe-Mac-approval-v1", nil, 8)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", binary.BigEndian.Uint64(key)%1000000), nil
}

func nearbyIP(ip net.IP) bool { return ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLoopback() }

func (s *Server) receiveApproval(w http.ResponseWriter, r *http.Request, label string) {
	ip := remoteHost(r)
	if r.TLS == nil || r.TLS.Version < tls.VersionTLS13 || !nearbyIP(net.ParseIP(strings.Split(ip, "%")[0])) || credOf(r).bound != "" || r.Header.Get("Origin") != "" || r.Header.Get(HeaderPeerHop) != "" {
		http.Error(w, "Local TLS required", 403)
		return
	}
	label = strings.TrimSpace(label)
	if label == "" || len(label) > 128 || strings.IndexFunc(label, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		http.Error(w, "Invalid Mac name", 400)
		return
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	id := hex.EncodeToString(nonce[:])
	digits, err := approvalDigits(r.TLS)
	if err != nil {
		http.Error(w, "TLS unavailable", 400)
		return
	}
	a := &approval{ApprovalInfo{id, label, digits, ip}, make(chan bool, 1)}
	box := &s.approvals
	box.Lock()
	if time.Since(box.listening) > 10*time.Second || box.pending != nil {
		box.Unlock()
		http.Error(w, "Approval unavailable", 409)
		return
	}
	if box.limit == nil {
		box.limit = newPairLimiter()
	}
	if !box.limit.take(ip, time.Now()) {
		box.Unlock()
		http.Error(w, "Too many requests", 429)
		return
	}
	box.pending = a
	box.Unlock()
	defer func() { box.Lock(); box.pending = nil; box.Unlock() }()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Loupe-Approval", id)
	w.Header().Set("Content-Type", "application/json")
	if http.NewResponseController(w).Flush() != nil {
		return
	}
	select {
	case ok := <-a.decision:
		if !ok {
			io.WriteString(w, `{"error":"declined"}`)
			return
		}
	case <-r.Context().Done():
		return
	case <-time.After(time.Minute):
		io.WriteString(w, `{"error":"expired"}`)
		return
	}
	if r.Context().Err() != nil {
		return
	}
	row, code, err := s.pairing.Mint(pairing.MintRequest{Label: label, Parent: pairing.ParentMaster})
	if err != nil {
		io.WriteString(w, `{"error":"unavailable"}`)
		return
	}
	json.NewEncoder(w).Encode(PairingResponse{ID: row.ID, Code: code, ExpiresAt: row.ExpiresAt})
}

// Only the local app may listen, decide, or initiate a request.
func (s *Server) handleApproval(w http.ResponseWriter, r *http.Request) {
	if s.pairingOff(w) {
		return
	}
	c := credOf(r)
	if !isLoopbackRemote(r.RemoteAddr) || c.method != credMaster || !s.tokenMatches(bearer(r)) || c.bound != "" || r.Header.Get("Origin") != "" || r.Header.Get(HeaderPeerHop) != "" {
		http.Error(w, "Local app required", 403)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	box := &s.approvals
	if r.Method == http.MethodGet {
		box.Lock()
		box.listening = time.Now()
		a := box.pending
		box.Unlock()
		if a == nil {
			w.WriteHeader(204)
			return
		}
		writeJSON(w, 200, a.ApprovalInfo)
		return
	}
	var req ApprovalRequest
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req) != nil {
		http.Error(w, "Invalid request", 400)
		return
	}
	if req.URL != "" {
		sendApproval(w, r, req.URL, req.Label)
		return
	}
	box.Lock()
	defer box.Unlock()
	if box.pending == nil || box.pending.ID != req.ID || req.Approve == nil {
		http.Error(w, "Request expired", 410)
		return
	}
	select {
	case box.pending.decision <- *req.Approve:
		w.WriteHeader(204)
	default:
		http.Error(w, "Already answered", 409)
	}
}

func sendApproval(w http.ResponseWriter, r *http.Request, raw, label string) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "18456" || !strings.HasSuffix(strings.ToLower(u.Hostname()), ".local") || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		http.Error(w, "Choose a nearby Mac", 400)
		return
	}
	exchangeApproval(w, r, u, label)
}

func exchangeApproval(w http.ResponseWriter, r *http.Request, u *url.URL, label string) {
	ctx, cancel := context.WithTimeout(r.Context(), 70*time.Second)
	defer cancel()
	body, _ := json.Marshal(PairRequest{Kind: "approval", Label: label})
	u.Path = "/api/pair"
	req, err := http.NewRequestWithContext(ctx, "POST", u.String(), bytes.NewReader(body))
	if err != nil {
		http.Error(w, "Invalid address", 400)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	// This first request contains only the computer name. No credentials
	// leave the hub until the two displays match and the owner approves.
	tr := &http.Transport{
		DisableKeepAlives:     true,
		TLSClientConfig:       peer.TLSConfig(u.Hostname(), "", func(string) {}),
		ResponseHeaderTimeout: 8 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			if !nearbyIP(conn.RemoteAddr().(*net.TCPAddr).IP) {
				conn.Close()
				return nil, errors.New("not nearby")
			}
			return conn, nil
		}}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		http.Error(w, "Cannot reach nearby Mac", 502)
		return
	}
	defer resp.Body.Close()
	id := resp.Header.Get("X-Loupe-Approval")
	if resp.StatusCode != 200 || len(id) != 32 || resp.TLS == nil {
		http.Error(w, "Approval unavailable", 409)
		return
	}
	digits, err := approvalDigits(resp.TLS)
	if err != nil {
		http.Error(w, "TLS unavailable", 502)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	enc := json.NewEncoder(w)
	if enc.Encode(ApprovalEvent{Digits: digits}) != nil || http.NewResponseController(w).Flush() != nil {
		return
	}
	var reply struct{ Code, Error string }
	if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&reply) != nil || reply.Code == "" {
		reason := "expired"
		if reply.Error == "declined" {
			reason = "declined"
		}
		enc.Encode(ApprovalEvent{Error: reason})
		return
	}
	enc.Encode(ApprovalEvent{Code: reply.Code, Fingerprint: peer.Fingerprint(resp.TLS.PeerCertificates[0])})
}
