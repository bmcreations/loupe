package android

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/bmcreations/loupe/internal/fastpng"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protowire"
)

// Android emulator_controller.proto ImageFormat.ImgFormat values.
const (
	emuImgPNG      = 0
	emuImgRGBA8888 = 1
	emuImgRGB888   = 2
)

const emuGetScreenshotMethod = "/android.emulation.control.EmulatorController/getScreenshot"

// maxEmuShotMsgSize covers an uncompressed MaxPixels RGBA frame plus protobuf framing.
const maxEmuShotMsgSize = fastpng.MaxPixels*4 + 1024*1024

type emulatorShot struct {
	mu     sync.Mutex
	conn   *grpc.ClientConn
	serial string
	addr   audioAddress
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

// encodeImageFormatReq encodes emulator_controller.proto ImageFormat{format, display}.
func encodeImageFormatReq(format, display uint32) []byte {
	var b []byte
	if format != 0 {
		b = protowire.AppendTag(b, 1, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(format))
	}
	if display != 0 {
		b = protowire.AppendTag(b, 5, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(display))
	}
	return b
}

type emuImageReply struct {
	format uint32
	width  int
	height int
	pixels []byte
}

// decodeImageReply extracts format, width, height, and image bytes from an
// emulator_controller.proto Image message.
func decodeImageReply(b []byte) (emuImageReply, error) {
	var out emuImageReply
	var depW, depH int
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return out, protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			sub, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return out, protowire.ParseError(m)
			}
			b = b[m:]
			if err := decodeImageFormat(sub, &out); err != nil {
				return out, err
			}
		case num == 2 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return out, protowire.ParseError(m)
			}
			b = b[m:]
			depW = int(v)
		case num == 3 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return out, protowire.ParseError(m)
			}
			b = b[m:]
			depH = int(v)
		case num == 4 && typ == protowire.BytesType:
			pix, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return out, protowire.ParseError(m)
			}
			b = b[m:]
			out.pixels = pix
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return out, protowire.ParseError(m)
			}
			b = b[m:]
		}
	}
	if out.width == 0 {
		out.width = depW
	}
	if out.height == 0 {
		out.height = depH
	}
	return out, nil
}

func decodeImageFormat(b []byte, out *emuImageReply) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			b = b[m:]
			out.format = uint32(v)
		case num == 3 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			b = b[m:]
			out.width = int(v)
		case num == 4 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			b = b[m:]
			out.height = int(v)
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			b = b[m:]
		}
	}
	return nil
}

// emuEndpointLookup is a var so tests can supply a fake gRPC endpoint.
var emuEndpointLookup = audioEndpoint

// screenshotGRPC reads the emulator's host GPU framebuffer directly via
// EmulatorController.getScreenshot(RGB888) and encodes it with fastpng.
// Returns an error whenever gRPC is unavailable, the display is inactive,
// or the payload doesn't match, so the caller falls back to ADB screencap.
func (e *Emulator) screenshotGRPC(ctx context.Context, serial string) ([]byte, error) {
	a, ok := emuEndpointLookup(serial, e.AVD())
	if !ok {
		return nil, errors.New("emulator grpc endpoint not found")
	}
	conn, err := e.shot.clientFor(serial, a)
	if err != nil {
		return nil, err
	}

	req := &rawBytesMsg{data: encodeImageFormatReq(emuImgRGB888, 0)}
	var resp rawBytesMsg
	rpcCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+a.token)
	err = conn.Invoke(
		rpcCtx,
		emuGetScreenshotMethod,
		req,
		&resp,
		grpc.ForceCodec(rawProtoCodec{}),
		grpc.MaxCallRecvMsgSize(maxEmuShotMsgSize),
	)
	if err != nil {
		e.shot.close()
		return nil, err
	}

	img, err := decodeImageReply(resp.data)
	if err != nil {
		return nil, err
	}
	if img.width <= 0 || img.height <= 0 {
		return nil, errors.New("emulator grpc returned empty screenshot")
	}
	switch img.format {
	case emuImgRGB888:
		if len(img.pixels) != img.width*img.height*3 {
			return nil, fmt.Errorf("emulator grpc rgb888 length %d != %dx%dx3", len(img.pixels), img.width, img.height)
		}
		return fastpng.EncodeRGB(img.pixels, img.width, img.height, img.width*3, false)
	case emuImgRGBA8888:
		if len(img.pixels) != img.width*img.height*4 {
			return nil, fmt.Errorf("emulator grpc rgba8888 length %d != %dx%dx4", len(img.pixels), img.width, img.height)
		}
		return fastpng.EncodeRGBA(img.pixels, img.width, img.height, img.width*4)
	default:
		return nil, fmt.Errorf("emulator grpc unexpected format %d", img.format)
	}
}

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
	)
	if err != nil {
		return nil, err
	}
	s.conn, s.serial, s.addr = conn, serial, a
	return conn, nil
}
