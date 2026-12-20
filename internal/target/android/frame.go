package android

import (
	"bufio"
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/bmcreations/loupe/internal/target"
)

// derivedBezelFraction is how much bezel to draw on the derived path, as a
// fraction of the screen's shorter side. A device does not report its bezel
// any more than it reports its corner radius, so this is chosen to read as a
// phone rather than measured from anything.
const derivedBezelFraction = 0.035

// derivedCornerFraction is the same choice for the screen's corner radius.
const derivedCornerFraction = 0.055

// DeviceFrame describes the device's bezel, preferring the skin the SDK
// already has, for an emulator's AVD or a physical phone's model, over
// anything derived.
//
// The skin is read from the user's own SDK rather than vendored. The art is
// pixel-accurate and it is the only way to make a Pixel look like a Pixel, but
// the Android SDK terms restrict redistribution, so it stays where it was
// installed and THIRD_PARTY_NOTICES.md stays as it is.
func (t *Device) DeviceFrame(ctx context.Context) (*target.DeviceFrame, error) {
	if !t.info.Ready() {
		return nil, fmt.Errorf("device %s is in state %q", t.info.Serial, t.info.State)
	}
	// A rotation the device will not report costs the turn, not the bezel: the
	// natural orientation is what every frame answered before rotation was
	// handled at all, and the client hides a frame that does not suit the
	// stream anyway.
	display, err := t.adb.DisplayRotation(ctx, t.info.Serial)
	readDisplay := err == nil
	if err != nil {
		display = 0
	}
	// A missing skin is the ordinary case for an AVD built from a hardware
	// profile with no art, and for any phone Google did not make, not a reason
	// to answer nothing.
	f, _ := t.skinFrame(ctx, display)
	if f != nil && !t.info.Emulator && !t.fitsSkin(ctx, f) {
		f = nil
	}
	if f == nil {
		if f, err = t.derivedFrame(ctx); err != nil {
			return nil, err
		}
		f.DisplayRotation = display
	}
	// The geometry above follows the display, which is the stream's shape.
	// A device held another way than its display (an app that locks its
	// orientation) is shown turned, as a simulator is.
	// A display it cannot read says nothing about the difference.
	if readDisplay {
		f.ContentRotation = target.ContentRotationFor(t.held(ctx, display), display)
	}
	return f, nil
}

// FrameAsset serves one of the skin images. The name must be one the parsed
// layout declared, which is the whole check: a caller cannot ask for a path
// the layout does not mention, so there is nothing to escape.
func (t *Device) FrameAsset(ctx context.Context, name string) ([]byte, string, error) {
	dir, layout, err := t.skinLayout(ctx)
	if err != nil {
		return nil, "", err
	}
	if !layout.declaresAsset(name) {
		return nil, "", fmt.Errorf("frame asset %q is not declared by this skin", name)
	}

	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return nil, "", fmt.Errorf("read frame asset: %w", err)
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".webp":
		return raw, "image/webp", nil
	case ".png":
		return raw, "image/png", nil
	}
	return nil, "", fmt.Errorf("frame asset %q is not an image", name)
}

func (t *Device) skinFrame(ctx context.Context, rotation int) (*target.DeviceFrame, error) {
	_, layout, err := t.skinLayout(ctx)
	if err != nil {
		return nil, err
	}
	frame := layout.frameFor(rotation)
	if frame == nil {
		return nil, fmt.Errorf("skin layout declares no usable display")
	}
	return frame, nil
}

// skinLayout resolves a device back to the skin directory the SDK installed
// for it, and parses the layout inside.
//
// For an emulator the chain is emulator console -> AVD config -> skin path.
// config.ini records skin.path absolutely, which is why that path does not
// have to find ANDROID_HOME -- it is routinely unset on a machine where the
// SDK still works fine. A physical device has no AVD, so its skin is found by
// model name under the SDK's skins directory instead (modelSkinDir).
func (t *Device) skinLayout(ctx context.Context) (string, *skinNode, error) {
	var dir string
	if t.info.Emulator {
		avd, err := nameEmulator(ctx, t.adb, t.info.Serial)
		if err != nil {
			return "", nil, err
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", nil, err
		}
		cfg := filepath.Join(home, ".android", "avd", avd+".avd", "config.ini")
		if dir, err = skinPathFromConfig(cfg); err != nil {
			return "", nil, err
		}
	} else {
		var err error
		if dir, err = modelSkinDir(SDKRoot(""), t.info.Model); err != nil {
			return "", nil, err
		}
	}

	raw, err := os.ReadFile(filepath.Join(dir, "layout"))
	if err != nil {
		return "", nil, fmt.Errorf("read skin layout: %w", err)
	}
	node, err := parseSkinLayout(string(raw))
	if err != nil {
		return "", nil, err
	}
	return dir, node, nil
}

// modelSkinName turns a model as adb lists it ("Pixel_8_Pro", ro.product.model
// with spaces as "_") into the name the SDK gives that phone's skin
// directory ("pixel_8_pro"). It reports false for a model that cannot be a
// skin directory: the model comes from the device, and anything but lower
// case letters, digits and "_" after folding could leave skins/.
func modelSkinName(model string) (string, bool) {
	name := strings.ToLower(strings.Join(strings.FieldsFunc(model, func(r rune) bool {
		return r == ' ' || r == '_'
	}), "_"))
	if name == "" {
		return "", false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
			return "", false
		}
	}
	return name, true
}

// modelSkinDir finds the skin the SDK installed for a physical device's model:
// <sdk>/skins/<name>, if it holds a layout. The SDK ships skins for Google's
// own phones and tablets only, so for most devices there is none and the
// caller falls back to a derived frame.
//
// The SDK root is found the default way (SDKRoot) rather than from
// -android-sdk, which a device target is not given.
func modelSkinDir(sdk, model string) (string, error) {
	if sdk == "" {
		return "", fmt.Errorf("no Android SDK found for device skins")
	}
	name, ok := modelSkinName(model)
	if !ok {
		return "", fmt.Errorf("model %q names no skin", model)
	}
	dir := filepath.Join(sdk, "skins", name)
	if fi, err := os.Stat(filepath.Join(dir, "layout")); err != nil || fi.IsDir() {
		return "", fmt.Errorf("the SDK has no skin for model %q", model)
	}
	return dir, nil
}

// skinPathFromConfig reads skin.path out of an AVD's config.ini.
func skinPathFromConfig(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("read avd config: %w", err)
	}
	defer f.Close()

	scan := bufio.NewScanner(f)
	for scan.Scan() {
		key, value, ok := strings.Cut(scan.Text(), "=")
		if !ok || strings.TrimSpace(key) != "skin.path" {
			continue
		}
		value = strings.TrimSpace(value)
		// "_no_skin" is what the emulator writes for an AVD with none, and a
		// relative path is relative to an SDK root this does not resolve.
		if value == "" || value == "_no_skin" || !filepath.IsAbs(value) {
			return "", fmt.Errorf("avd declares no absolute skin path")
		}
		return value, nil
	}
	if err := scan.Err(); err != nil {
		return "", fmt.Errorf("read avd config: %w", err)
	}
	return "", fmt.Errorf("avd config has no skin.path")
}

// fitsSkin reports whether a physical device's display has the shape of the
// skin found by its model name. A Pixel rendering below its panel's
// resolution keeps the panel's shape and the client scales the stream into
// the skin's display rect; a `wm size` override of another shape would be
// stretched, so that device gets a derived frame instead. Emulators are not
// checked: their skin is the one their AVD was built with.
func fitsRatio(w, h, fw, fh int) bool {
	if w <= 0 || h <= 0 || fw <= 0 || fh <= 0 {
		return false
	}
	ratio := func(a, b int) float64 { return float64(max(a, b)) / float64(min(a, b)) }
	return math.Abs(ratio(w, h)-ratio(fw, fh)) <= 0.01*ratio(w, h)
}

func (t *Device) fitsSkin(ctx context.Context, f *target.DeviceFrame) bool {
	w, h, err := t.adb.DisplaySize(ctx, t.info.Serial)
	if err != nil {
		return false
	}
	return fitsRatio(w, h, f.Display.Width, f.Display.Height)
}

// DerivedFrame builds a generic rounded bezel around a screen of size w x h.
func DerivedFrame(w, h int) *target.DeviceFrame {
	short := min(w, h)
	bezel := int(float64(short) * derivedBezelFraction)
	return &target.DeviceFrame{
		Source:       "derived",
		Width:        w + 2*bezel,
		Height:       h + 2*bezel,
		Display:      target.FrameRect{X: bezel, Y: bezel, Width: w, Height: h},
		CornerRadius: int(float64(short) * derivedCornerFraction),
	}
}

// ModelSkinFrame returns the Android SDK skin for model (e.g. "Pixel 7"), or a
// derived rounded bezel around w x h when no matching skin is installed.
// Passing sdk == "" resolves the SDK via SDKRoot("").
func ModelSkinFrame(sdk, model string, w, h int) (*target.DeviceFrame, error) {
	if sdk == "" {
		sdk = SDKRoot("")
	}
	if dir, err := modelSkinDir(sdk, model); err == nil {
		if raw, err := os.ReadFile(filepath.Join(dir, "layout")); err == nil {
			if node, err := parseSkinLayout(string(raw)); err == nil {
				if f := node.frameFor(0); f != nil {
					if w <= 0 || h <= 0 || fitsRatio(w, h, f.Display.Width, f.Display.Height) {
						return f, nil
					}
				}
			}
		}
	}
	if w > 0 && h > 0 {
		return DerivedFrame(w, h), nil
	}
	return nil, fmt.Errorf("no device frame for Android model %q", model)
}

// ModelSkinAsset serves an image declared by the Android SDK skin for model.
func ModelSkinAsset(sdk, model, name string) ([]byte, string, error) {
	if sdk == "" {
		sdk = SDKRoot("")
	}
	dir, err := modelSkinDir(sdk, model)
	if err != nil {
		return nil, "", err
	}
	rawLayout, err := os.ReadFile(filepath.Join(dir, "layout"))
	if err != nil {
		return nil, "", fmt.Errorf("read skin layout: %w", err)
	}
	layout, err := parseSkinLayout(string(rawLayout))
	if err != nil {
		return nil, "", err
	}
	if !layout.declaresAsset(name) {
		return nil, "", fmt.Errorf("frame asset %q is not declared by this skin", name)
	}
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return nil, "", fmt.Errorf("read frame asset: %w", err)
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".webp":
		return raw, "image/webp", nil
	case ".png":
		return raw, "image/png", nil
	}
	return nil, "", fmt.Errorf("frame asset %q is not an image", name)
}

// derivedFrame builds a generic bezel around what the device says about
// itself. The proportions are chosen; the screen size and the cutout are not.
func (t *Device) derivedFrame(ctx context.Context) (*target.DeviceFrame, error) {
	w, h, err := t.adb.DisplaySize(ctx, t.info.Serial)
	if err != nil {
		return nil, err
	}
	density, err := t.adb.DisplayDensity(ctx, t.info.Serial)
	if err != nil {
		// A missing density only costs the dp-scaled cutouts, so carry on with
		// the framework default rather than refusing to draw a frame at all.
		density = defaultDensity
	}

	short := w
	if h < short {
		short = h
	}
	bezel := int(float64(short) * derivedBezelFraction)

	frame := &target.DeviceFrame{
		Source:       "derived",
		Width:        w + 2*bezel,
		Height:       h + 2*bezel,
		Display:      target.FrameRect{X: bezel, Y: bezel, Width: w, Height: h},
		CornerRadius: int(float64(short) * derivedCornerFraction),
	}
	if spec, err := t.adb.CutoutSpec(ctx, t.info.Serial); err == nil {
		frame.Cutout = parseCutoutSpec(spec, w, density)
	}
	return frame, nil
}
