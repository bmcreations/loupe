package android

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

//go:generate protoc -I ../../.. --go_out=../../.. --go_opt=module=github.com/bmcreations/loupe internal/target/android/emulator_audio.proto

// Leave silent boots alone unless audio was explicitly requested on this host.
// Bind the SDK controller locally with its own bearer token, never the pairing token.
func audioBootArgs(args []string, port int) []string {
	out := make([]string, 0, len(args)+3)
	for _, arg := range args {
		if arg != "-no-audio" {
			out = append(out, arg)
		}
	}
	return append(out, "-grpc", strconv.Itoa(port+3000), "-grpc-use-token")
}

type audioAddress struct{ port, token string }

func audioEndpoint(serial, avd string) (audioAddress, bool) {
	if !strings.HasPrefix(serial, "emulator-") {
		return audioAddress{}, false
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return audioAddress{}, false
	}
	files, _ := filepath.Glob(filepath.Join(cache, "TemporaryItems/avd/running/pid_*.ini"))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		if a, ok := parseAudioAddress(string(data), serial, avd); ok {
			return a, true
		}
	}
	return audioAddress{}, false
}
func parseAudioAddress(data, serial, avd string) (audioAddress, bool) {
	props := map[string]string{}
	for _, line := range strings.Split(data, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			props[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	port, err := strconv.ParseUint(props["grpc.port"], 10, 16)
	if err != nil || port == 0 || props["grpc.token"] == "" || "emulator-"+props["port.serial"] != serial ||
		(props["avd.name"] != "" && props["avd.name"] != avd) {
		return audioAddress{}, false
	}
	return audioAddress{strconv.FormatUint(port, 10), props["grpc.token"]}, true
}

type emulatorAudio struct{ input, output audioChannel }
type audioChannel struct {
	mu     sync.Mutex
	conn   *grpc.ClientConn
	serial string
	stream grpc.ClientStream
}

func (c *audioChannel) close() {
	if c.conn != nil {
		c.conn.Close()
	}
	c.conn, c.stream = nil, nil
}
func (c *audioChannel) open(serial string, a audioAddress, input bool) error {
	conn, err := grpc.NewClient("passthrough:///127.0.0.1:"+a.port, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	c.conn, c.serial = conn, serial
	ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+a.token)
	desc := &grpc.StreamDesc{ClientStreams: input, ServerStreams: !input}
	method := "streamAudio"
	if input {
		method = "injectAudio"
	}
	c.stream, err = conn.NewStream(ctx, desc, "/android.emulation.control.EmulatorController/"+method)
	if err != nil || input {
		return err
	}
	if err = c.stream.SendMsg(&EmulatorAudioFormat{SamplingRate: 16000, Format: 1}); err != nil {
		return err
	}
	return c.stream.CloseSend()
}

func (e *Emulator) audioSample(ctx context.Context, serial string, v target.Sample) (target.SampleReply, error) {
	input := strings.HasSuffix(v.Action, "microphone")
	ch := &e.audio.output
	if input {
		ch = &e.audio.input
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	var reply target.SampleReply
	if strings.HasPrefix(v.Action, "stop.") {
		ch.close()
		return reply, nil
	}
	if ch.serial != serial {
		ch.close()
	}
	if ch.conn == nil {
		a, ok := audioEndpoint(serial, e.AVD())
		if !ok {
			return reply, target.ErrInputUnavailable
		}
		if err := ch.open(serial, a, input); err != nil {
			ch.close()
			return reply, err
		}
	}
	// A stalled SDK stream must not keep its lease, RPC or microphone alive.
	conn := ch.conn
	timeout, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	interrupt := context.AfterFunc(timeout, func() { conn.Close() })
	defer interrupt()
	var err error
	if input {
		err = ch.stream.SendMsg(&EmulatorAudioPacket{Format: &EmulatorAudioFormat{SamplingRate: 16000, Format: 1, Mode: 1}, Audio: v.PCM})
	} else {
		for len(reply.PCM) < 1280 {
			packet := new(EmulatorAudioPacket)
			err = ch.stream.RecvMsg(packet)
			if err != nil {
				break
			}
			if len(packet.Audio)%2 != 0 || len(packet.Audio)+len(reply.PCM) > 8192 {
				err = errors.New("invalid audio packet")
				break
			}
			reply.PCM = append(reply.PCM, packet.Audio...)
		}
	}
	if err != nil {
		ch.close()
	}
	return reply, err
}
