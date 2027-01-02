package android

import (
	"bytes"
	"context"
	"image/png"
	"net"
	"os"
	"strconv"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
)

func encodeFakeImageReply(format, w, h uint32, pixels []byte) []byte {
	var fmtMsg []byte
	fmtMsg = protowire.AppendTag(fmtMsg, 1, protowire.VarintType)
	fmtMsg = protowire.AppendVarint(fmtMsg, uint64(format))
	fmtMsg = protowire.AppendTag(fmtMsg, 3, protowire.VarintType)
	fmtMsg = protowire.AppendVarint(fmtMsg, uint64(w))
	fmtMsg = protowire.AppendTag(fmtMsg, 4, protowire.VarintType)
	fmtMsg = protowire.AppendVarint(fmtMsg, uint64(h))

	var out []byte
	out = protowire.AppendTag(out, 1, protowire.BytesType)
	out = protowire.AppendBytes(out, fmtMsg)
	out = protowire.AppendTag(out, 4, protowire.BytesType)
	out = protowire.AppendBytes(out, pixels)
	return out
}

func startFakeEmuGRPC(t *testing.T, wantToken string, handler func(method string, req []byte) ([]byte, error)) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(
		grpc.ForceServerCodec(rawProtoCodec{}),
		grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
			md, _ := metadata.FromIncomingContext(stream.Context())
			if got := md.Get("authorization"); len(got) != 1 || got[0] != "Bearer "+wantToken {
				return status.Error(codes.Unauthenticated, "bad token")
			}
			var req rawBytesMsg
			if err := stream.RecvMsg(&req); err != nil {
				return err
			}
			method, _ := grpc.MethodFromServerStream(stream)
			resp, err := handler(method, req.data)
			if err != nil {
				return err
			}
			return stream.SendMsg(&rawBytesMsg{data: resp})
		}),
	)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})
	return strconv.Itoa(lis.Addr().(*net.TCPAddr).Port)
}

func TestEmulatorScreenshotUsesGRPCAndSkipsADB(t *testing.T) {
	const w, h = 29, 41
	rgb := make([]byte, w*h*3)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			off := (y*w + x) * 3
			rgb[off+0] = byte((x*3 + y*7) & 0xff)
			rgb[off+1] = byte((x*11 + y*5) & 0xff)
			rgb[off+2] = byte((x*13 + y*2) & 0xff)
		}
	}
	port := startFakeEmuGRPC(t, "secret-tok", func(method string, req []byte) ([]byte, error) {
		if method != "/android.emulation.control.EmulatorController/getScreenshot" {
			t.Errorf("method = %s", method)
		}
		return encodeFakeImageReply(emuImgRGB888, w, h, rgb), nil
	})
	origLookup := emuEndpointLookup
	t.Cleanup(func() { emuEndpointLookup = origLookup })
	emuEndpointLookup = func(serial, avd string) (audioAddress, bool) {
		return audioAddress{port: port, token: "secret-tok"}, true
	}

	adb, argv := fakeADB(t, `case "$*" in
*"emu avd status"*) echo "running" ;;
*) echo "unexpected adb: $*" >&2; exit 1 ;;
esac`)
	e := NewEmulator(ADB{Path: adb}, EmulatorConfig{AVD: "TestAVD"}, "", "")
	e.Attach(DeviceInfo{Serial: "emulator-5554", State: "device"})
	t.Cleanup(func() { e.Detach() })

	out, err := e.Screenshot(context.Background())
	if err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	if img.Bounds().Dx() != w || img.Bounds().Dy() != h {
		t.Fatalf("dims = %v, want %dx%d", img.Bounds(), w, h)
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, b, _ := img.At(x, y).RGBA()
			off := (y*w + x) * 3
			if uint8(r>>8) != rgb[off] || uint8(g>>8) != rgb[off+1] || uint8(b>>8) != rgb[off+2] {
				t.Fatalf("pixel (%d,%d) mismatch", x, y)
			}
		}
	}
	if _, err := os.Stat(argv); !os.IsNotExist(err) {
		t.Errorf("adb was called: %q", readArgv(t, argv))
	}
}

func TestEmulatorScreenshotFallsBackToADBWhenGRPCUnavailable(t *testing.T) {
	origLookup := emuEndpointLookup
	t.Cleanup(func() { emuEndpointLookup = origLookup })
	emuEndpointLookup = func(serial, avd string) (audioAddress, bool) {
		return audioAddress{}, false
	}

	adb, _ := fakeADB(t, `case "$*" in
*"screencap -p"*) printf '\211PNG\r\n\032\nfallback' ;;
*"exec-out screencap"*) echo "no raw" ;;
esac`)
	e := NewEmulator(ADB{Path: adb}, EmulatorConfig{AVD: "TestAVD"}, "", "")
	e.Attach(DeviceInfo{Serial: "emulator-5554", State: "device"})
	t.Cleanup(func() { e.Detach() })

	out, err := e.Screenshot(context.Background())
	if err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	if !bytes.HasPrefix(out, target.PNGMagic) {
		t.Fatalf("got %q, want PNG", out)
	}
}
