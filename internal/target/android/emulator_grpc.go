package android

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/metadata"
)

const controllerService = "/android.emulation.control.EmulatorController/"

// emuEndpointLookup is a var so tests can supply a fake gRPC endpoint.
var emuEndpointLookup = audioEndpoint

// emulatorShot owns the controller connection for both screenshots and input.
// Detach and Stop close it when this AVD loses its running device.
type emulatorShot struct {
	touchSlot chan struct{} // gestures share a single contact ID
	mu        sync.Mutex
	conn      *grpc.ClientConn
	serial    string
	addr      audioAddress
}

// A second request must not move or lift the first request's finger.
func (s *emulatorShot) touchGate() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.touchSlot == nil {
		s.touchSlot = make(chan struct{}, 1)
	}
	return s.touchSlot
}

// A failed screenshot must not close the connection between down and up,
// or invalidate a replacement connection after a reboot.
func (s *emulatorShot) discard(c emulatorController) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == c.conn && len(s.touchSlot) == 0 {
		s.closeLocked()
	}
}

func (s *emulatorShot) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeLocked()
}

func (s *emulatorShot) closeLocked() {
	if s.conn != nil {
		_ = s.conn.Close()
		s.conn = nil
	}
	s.serial = ""
	s.addr = audioAddress{}
}

// rawBytesMsg carries pre-encoded protobuf wire bytes through grpc.Invoke
// without a generated descriptor or an extra copy of the pixel payload.
type rawBytesMsg struct {
	data []byte
}

type rawProtoCodec struct{}

func (rawProtoCodec) Marshal(v any) ([]byte, error) {
	m, ok := v.(*rawBytesMsg)
	if !ok {
		return nil, fmt.Errorf("rawProtoCodec: unexpected marshal type %T", v)
	}
	return m.data, nil
}

func (rawProtoCodec) Unmarshal(data []byte, v any) error {
	m, ok := v.(*rawBytesMsg)
	if !ok {
		return fmt.Errorf("rawProtoCodec: unexpected unmarshal type %T", v)
	}
	m.data = data
	return nil
}

func (rawProtoCodec) Name() string { return "proto" }

var _ encoding.Codec = rawProtoCodec{}

func (s *emulatorShot) clientFor(serial string, a audioAddress) (*grpc.ClientConn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil && s.serial == serial && s.addr == a {
		return s.conn, nil
	}
	s.closeLocked()
	conn, err := grpc.NewClient(
		"passthrough:///127.0.0.1:"+a.port,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.ForceCodec(rawProtoCodec{})),
	)
	if err != nil {
		return nil, err
	}
	s.conn, s.serial, s.addr = conn, serial, a
	return conn, nil
}

// Pin a gesture to one endpoint and token, even if the AVD reboots mid-touch.
type emulatorController struct {
	conn  *grpc.ClientConn
	token string
}

func (e *Emulator) controller(serial string) (emulatorController, error) {
	a, ok := emuEndpointLookup(serial, e.AVD())
	if !ok {
		return emulatorController{}, errors.New("emulator grpc endpoint not found")
	}
	conn, err := e.shot.clientFor(serial, a)
	return emulatorController{conn, a.token}, err
}

func (c emulatorController) invoke(ctx context.Context, method string, data []byte, opts ...grpc.CallOption) ([]byte, error) {
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+c.token)
	var resp rawBytesMsg
	err := c.conn.Invoke(ctx, controllerService+method, &rawBytesMsg{data: data}, &resp, opts...)
	return resp.data, err
}
