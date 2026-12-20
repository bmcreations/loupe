package peer

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/quic-go/quic-go"
)

func TestDialStreamPropagatesExplicitStartOnce(t *testing.T) {
	cert := selfSigned(t)
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	ln, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{session.QUICALPN},
	}, &quic.Config{InitialPacketSize: 1200})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var mu sync.Mutex
	var opens []session.QUICOpen

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		for {
			qc, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			go func(qc *quic.Conn) {
				ctl, err := qc.AcceptStream(qc.Context())
				if err != nil {
					return
				}
				var kind [1]byte
				if _, err := io.ReadFull(ctl, kind[:]); err != nil {
					return
				}
				rawOpen, err := readControl(ctl)
				if err != nil {
					return
				}
				var open session.QUICOpen
				if err := json.Unmarshal(rawOpen, &open); err != nil {
					return
				}
				mu.Lock()
				opens = append(opens, open)
				mu.Unlock()
				if open.Target == probeTarget {
					_ = qc.CloseWithError(quic.ApplicationErrorCode(session.QUICCloseAcquireFailed), "unknown target")
					return
				}
				if _, err := readControl(ctl); err != nil { // Hello
					return
				}
				init, _ := json.Marshal(session.InitPayload{
					Codec: "avc1.42E01E", CodedWidth: 360, CodedHeight: 780, Name: "Pixel", Viewer: 1, Control: true,
				})
				_, _ = ctl.Write(controlMsg(append([]byte{session.MsgInit}, init...)...))
				<-qc.Context().Done()
			}(qc)
		}
	}()

	srv := Server{
		Name:  "mb",
		URL:   "https://" + ln.Addr().String(),
		Token: "tok",
		Pin:   Fingerprint(leaf),
	}

	// 1. Ordinary dial leaves Start=false.
	st1, err := DialStream(ctx, srv, "avd:Pixel", target.Options{})
	if err != nil {
		t.Fatalf("ordinary dial: %v", err)
	}
	_ = st1.Close()

	// 2. Explicit start propagates Start=true on that dial.
	st2, err := DialStream(target.WithExplicitStart(ctx), srv, "avd:Pixel", target.Options{})
	if err != nil {
		t.Fatalf("explicit start dial: %v", err)
	}
	_ = st2.Close()

	// 3. Subsequent ordinary dial returns to Start=false.
	st3, err := DialStream(ctx, srv, "avd:Pixel", target.Options{})
	if err != nil {
		t.Fatalf("follow-up ordinary dial: %v", err)
	}
	_ = st3.Close()

	// 4. ProbeProtocol never sends Start=true even if caller context carries it.
	if err := ProbeProtocol(target.WithExplicitStart(ctx), srv); err != nil {
		t.Fatalf("ProbeProtocol: %v", err)
	}

	mu.Lock()
	got := append([]session.QUICOpen(nil), opens...)
	mu.Unlock()
	if len(got) != 4 {
		t.Fatalf("saw %d QUICOpen messages, want 4: %+v", len(got), got)
	}
	wantStarts := []bool{false, true, false, false}
	for i, want := range wantStarts {
		if got[i].Start != want {
			t.Errorf("open[%d] (target=%s) Start = %v, want %v", i, got[i].Target, got[i].Start, want)
		}
	}
}

func TestDialStreamReportsOwnerShutDownRefusalAsStreamEndedError(t *testing.T) {
	cert := selfSigned(t)
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	ln, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{session.QUICALPN},
	}, &quic.Config{InitialPacketSize: 1200})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	go func() {
		qc, err := ln.Accept(ctx)
		if err != nil {
			return
		}
		ctl, err := qc.AcceptStream(qc.Context())
		if err != nil {
			return
		}
		var kind [1]byte
		_, _ = io.ReadFull(ctl, kind[:])
		_, _ = readControl(ctl)
		_ = qc.CloseWithError(quic.ApplicationErrorCode(session.QUICCloseEnded), "shutDown")
	}()

	srv := Server{
		Name:  "mb",
		URL:   "https://" + ln.Addr().String(),
		Token: "tok",
		Pin:   Fingerprint(leaf),
	}
	_, err = DialStream(ctx, srv, "avd:Pixel", target.Options{})
	var ended *StreamEndedError
	if !errors.As(err, &ended) || ended.Reason != "shutDown" {
		t.Fatalf("DialStream err = %v, want *StreamEndedError{Reason: shutDown}", err)
	}
}
