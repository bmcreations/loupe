package ios

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"image/png"
	"slices"
	"strings"

	"github.com/bmcreations/loupe/internal/target"
)

func (s *Simulator) Hardware(ctx context.Context) target.Hardware {
	caps := target.Hardware{CheckoutConfirmation: true, AutomaticBiometry: true, Location: true, Camera: "simulator", Biometric: "Face ID or Touch ID"}
	if s.anyShimmed() {
		caps.Camera = "live"
	}
	caps.Apps = s.testApps(ctx)
	if app := s.testApp(ctx); app != "" {
		caps.App = app
		caps.Motion, caps.Audio, caps.Microphone = true, true, true
	}
	return caps
}

// The phone camera shim requires a development-signed test app. Never send a
// simulator-only action (including a biometric result) to a physical device.
func (d *Device) Hardware(ctx context.Context) target.Hardware {
	caps := target.Hardware{CheckoutConfirmation: true, Camera: "development", DebugBiometry: true}
	// Ask only for developer apps whose data container can receive the feed.
	// Loupe still checks the signing team at launch.
	if raw, err := d.listedApps(ctx, "--require-container-access"); err == nil {
		caps.Apps = cameraApps(raw)
		if app, owner := d.activePhoneTest(ctx); app != "" && app != target.CheckoutApp && slices.Contains(caps.Apps, app) {
			caps.TestOwner = owner
			caps.App = app
			caps.AutomaticBiometry = true
		}
	}
	return caps
}

func cameraApps(raw []byte) []string {
	var v struct {
		Result struct {
			Apps []struct {
				Bundle string `json:"bundleIdentifier"`
			} `json:"apps"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	var bundles []string
	for _, app := range v.Result.Apps {
		if bundleIDRE.MatchString(app.Bundle) && !strings.HasSuffix(app.Bundle, ".xctrunner") {
			bundles = append(bundles, app.Bundle)
		}
	}
	slices.Sort(bundles)
	return slices.Compact(bundles)
}

func (d *Device) Sample(ctx context.Context, v target.Sample) (target.SampleReply, error) {
	switch v.Action {
	case "launchTest", "endTest":
		return target.SampleReply{}, d.launchPhoneTest(ctx, v)
	case "biometricStatus", "confirmBiometric":
		return d.phoneTestSample(ctx, v)
	}
	// Probe the live receiver on the first JPEG, even after stop.camera
	// cleared the launch image. A successful ACK negotiates video immediately.
	if v.Action == "camera" {
		if stream := d.cameraReceiver(); stream != nil {
			data := v.JPEG
			if len(v.CameraAVC) > 0 && stream.avc {
				data = v.CameraAVC
			}
			var preview []byte
			if len(data) > 0 && stream.sendPreview(ctx, d.Info().UDID, data, &preview) {
				if len(v.CameraAVC) == 0 && d.stagedCamera() == "" {
					// Preserve the first still for a second app launched during sharing.
					pngData, err := cameraPNG(v.JPEG)
					if err != nil {
						return target.SampleReply{}, err
					}
					path, err := target.CameraFile(d.cameraName())
					if err != nil {
						return target.SampleReply{}, err
					}
					if err = target.WriteCameraFile(path, pngData); err != nil {
						return target.SampleReply{}, err
					}
				}
				return target.SampleReply{Applies: target.CameraLive, CameraUSB: true, CameraAVC: stream.avc, CameraPreview: preview}, nil
			}
		}
	}
	// A compressed access unit must never reach the file-backed still path.
	if len(v.CameraAVC) > 0 {
		return target.SampleReply{}, target.ErrInputUnavailable
	}
	return cameraSample(ctx, d, v)
}

func cameraPNG(jpg []byte) ([]byte, error) {
	img, err := jpeg.Decode(bytes.NewReader(jpg))
	if err != nil {
		return nil, err
	}
	var buffer bytes.Buffer
	encoder := png.Encoder{CompressionLevel: png.BestSpeed}
	if err = encoder.Encode(&buffer, img); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func cameraSample(ctx context.Context, device target.CameraFeeder, v target.Sample) (target.SampleReply, error) {
	var reply target.SampleReply
	var err error
	switch v.Action {
	case "stop.camera":
		reply.Applies, err = device.ClearCamera(ctx)
	case "camera":
		data, e := cameraPNG(v.JPEG)
		if e != nil {
			return reply, e
		}
		reply.Applies, err = device.SetCamera(ctx, data)
	default:
		return reply, target.ErrInputUnavailable
	}
	return reply, err
}

func (s *Simulator) Sample(ctx context.Context, v target.Sample) (target.SampleReply, error) {
	var reply target.SampleReply
	if !v.Valid() {
		return reply, target.ErrInputUnavailable
	}
	if v.Action == "stop.camera" {
		return cameraSample(ctx, s, v)
	}
	if err := s.requireBooted(); err != nil {
		return reply, err
	}
	if v.App == target.CheckoutApp && (v.Action == "launchTest" || v.Action == "biometricStatus" || v.Action == "confirmBiometric") {
		return s.checkoutSample(ctx, v)
	}
	udid := s.UDID()
	run := func(args ...string) error { return simctlRun(ctx, udid, args...) }
	switch v.Action {
	case "camera":
		return cameraSample(ctx, s, v)
	case "launchTest", "endTest":
		return reply, s.launchTest(ctx, v.App, v.Action == "endTest")
	case "location":
		return reply, run("location", udid, "set", fmt.Sprintf("%.7f,%.7f", v.Values[0], v.Values[1]))
	case "stop.location":
		return reply, run("location", udid, "clear")
	case "match", "nomatch", "enroll", "unenroll":
		args := biometricNotifications(v.Action)
		return reply, run(append([]string{"spawn", udid, "notifyutil"}, args...)...)
	case "biometricStatus", "confirmBiometric", "audio", "motion", "microphone", "stop.audio", "stop.motion", "stop.microphone":
		return s.testSample(ctx, v)
	}
	return reply, target.ErrInputUnavailable
}

func biometricNotifications(action string) []string {
	if action == "match" || action == "nomatch" {
		// The simulator listens on the channel for its own sensor.
		return []string{"-p", "com.apple.BiometricKit_Sim.pearl." + action, "-p", "com.apple.BiometricKit_Sim.fingerTouch." + action}
	}
	const key = "com.apple.BiometricKit.enrollmentChanged"
	value := "0"
	if strings.EqualFold(action, "enroll") {
		value = "1"
	}
	return []string{"-s", key, value, "-p", key}
}
