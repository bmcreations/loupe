package android

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/camfeed"
	"github.com/bmcreations/loupe/internal/target"
)

func (e *Emulator) Hardware(ctx context.Context) target.Hardware {
	serial := e.Serial()
	if serial == "" {
		return target.Hardware{}
	}
	caps := target.Hardware{CheckoutConfirmation: true, Motion: true, Location: true, Biometric: "Fingerprint"}
	if stagedHostCamera(e.cfg.AVD) == camfeed.CameraName() && e.handsetApplies(ctx) == target.CameraLive {
		caps.Camera = "live"
	}
	if _, ok := audioEndpoint(serial, e.AVD()); ok {
		caps.Microphone, caps.Audio = true, true
	}
	return caps
}

func (e *Emulator) Sample(ctx context.Context, v target.Sample) (target.SampleReply, error) {
	var reply target.SampleReply
	if !v.Valid() {
		return reply, target.ErrInputUnavailable
	}
	if v.Action == "stop.camera" {
		e.StopCameraFeed()
		return reply, nil
	}
	serial := e.Serial()
	if serial == "" {
		return reply, target.ErrInputUnavailable
	}
	if v.App == target.CheckoutApp && (v.Action == "launchTest" || v.Action == "biometricStatus" || v.Action == "confirmBiometric") {
		return checkoutSample(ctx, &e.checkout, e.adb, serial, v)
	}
	emu := func(ctx context.Context, args ...string) error {
		out, err := e.adb.Emu(ctx, serial, args...)
		if err != nil {
			return err
		}
		if strings.HasPrefix(strings.TrimSpace(out), "KO") {
			return target.ErrInputUnavailable
		}
		return nil
	}
	switch v.Action {
	case "camera":
		if stagedHostCamera(e.cfg.AVD) != camfeed.CameraName() || e.handsetApplies(ctx) != target.CameraLive {
			return reply, target.ErrInputUnavailable
		}
		applies, handled, err := e.FeedCameraFrame(ctx, v.JPEG, false)
		if !handled {
			return reply, target.ErrInputUnavailable
		}
		return target.SampleReply{Applies: applies}, err
	case "location":
		_, _, err := e.ApplySettings(ctx, map[string]any{"location": Point{Lat: v.Values[0], Lng: v.Values[1]}})
		return reply, err
	case "stop.location":
		return reply, nil // no console operation to clear the last GPS fix
	case "motion", "stop.motion":
		value := "0:0:9.80665"
		if v.Action == "motion" {
			value = fmt.Sprintf("%.4f:%.4f:%.4f", v.Values[0], v.Values[1], v.Values[2])
		}
		return reply, emu(ctx, "sensor", "set", "acceleration", value)
	case "match", "nomatch":
		finger := "1"
		if v.Action == "nomatch" {
			finger = "2147483647"
		}
		if err := emu(ctx, "finger", "touch", finger); err != nil {
			return reply, err
		}
		select {
		case <-time.After(100 * time.Millisecond):
		case <-ctx.Done():
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		return reply, emu(cleanup, "finger", "remove")
	case "audio", "microphone", "stop.audio", "stop.microphone":
		return e.audioSample(ctx, serial, v)
	}
	return reply, target.ErrInputUnavailable
}

func (d *Device) Hardware(context.Context) target.Hardware {
	return target.Hardware{CheckoutConfirmation: true}
}
func (d *Device) Sample(ctx context.Context, v target.Sample) (target.SampleReply, error) {
	return checkoutSample(ctx, &d.checkout, d.adb, d.ID(), v)
}

func checkoutSample(ctx context.Context, c *target.CheckoutSession, adb ADB, serial string, v target.Sample) (target.SampleReply, error) {
	if serial == "" {
		return target.SampleReply{}, target.ErrInputUnavailable
	}
	const pkg = target.CheckoutApp
	return c.Exchange(ctx, v, func(run string) error {
		if _, err := adb.Shell(ctx, serial, "run-as", pkg, "id"); err != nil {
			return err
		}
		out, err := adb.Shell(ctx, serial, "am", "start", "-S", "-W", "-n", pkg+"/.review", "--es", "run", ShellQuote(run))
		if err == nil && !strings.Contains(out, "Status: ok") {
			return target.ErrInputUnavailable
		}
		return err
	}, func() ([]byte, error) {
		out, err := adb.Shell(ctx, serial, "run-as", pkg, "head -c 1025 cache/loupe-test-status.json")
		return []byte(out), err
	}, func(b []byte) error {
		_, err := adb.Shell(ctx, serial, "printf %s", ShellQuote(string(b)), "| run-as", pkg, "sh -c", ShellQuote("cat > cache/loupe-test-reply.json"))
		return err
	})
}
