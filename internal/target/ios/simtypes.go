package ios

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"

	"github.com/bmcreations/loupe/internal/target"
)

// SimRuntime is one installed Apple runtime and the device types it supports.
type SimRuntime struct {
	ID      string // com.apple.CoreSimulator.SimRuntime.iOS-27-0
	Name    string // iOS 27.0
	Version string
	Types   []SimDeviceType
	// Root is the runtime's file system on the Mac, where its frameworks are.
	Root string
}

// SimDeviceType is one entry of a runtime's supportedDeviceTypes.
type SimDeviceType struct {
	ID     string
	Name   string
	Family string // iPhone, iPad, Apple TV or Apple Watch
	Bundle string
}

// RuntimePlatform splits CoreSimulator's qualified name. A Duo runtime
// carries a hardware suffix after the version.
func RuntimePlatform(id string) (platform, version string) {
	name, valid := strings.CutPrefix(id, "com.apple.CoreSimulator.SimRuntime.")
	family, suffix, ok := strings.Cut(name, "-")
	if valid && ok && suffix != "" {
		switch family {
		case "iOS", "tvOS", "watchOS":
			return family, runtimeVersion(suffix)
		}
	}
	return "", ""
}

var familyPlatform = map[string]string{
	"iPhone": "iOS", "iPad": "iOS", "Apple TV": "tvOS", "Apple Watch": "watchOS",
}

// ParseSimRuntimes reads `simctl list -j runtimes`. A runtime’s
// pairs come from its own supportedDeviceTypes and nowhere else (iOS 27.1
// supports exactly one, iPhone Duo).
func ParseSimRuntimes(raw []byte) ([]SimRuntime, error) {
	var doc struct {
		Runtimes []struct {
			Identifier  string `json:"identifier"`
			Name        string `json:"name"`
			Version     string `json:"version"`
			IsAvailable bool   `json:"isAvailable"`
			Platform    string `json:"platform"`
			RuntimeRoot string `json:"runtimeRoot"`
			Supported   []struct {
				Name          string `json:"name"`
				Identifier    string `json:"identifier"`
				ProductFamily string `json:"productFamily"`
				BundlePath    string `json:"bundlePath"`
			} `json:"supportedDeviceTypes"`
		} `json:"runtimes"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("simctl list runtimes: %w", err)
	}
	var out []SimRuntime
	for _, r := range doc.Runtimes {
		if family, _ := RuntimePlatform(r.Identifier); !r.IsAvailable || family == "" || family != r.Platform {
			continue
		}
		rt := SimRuntime{ID: r.Identifier, Name: r.Name, Version: r.Version, Root: r.RuntimeRoot}
		for _, t := range r.Supported {
			if familyPlatform[t.ProductFamily] != r.Platform {
				continue
			}
			rt.Types = append(rt.Types, SimDeviceType{ID: t.Identifier, Name: t.Name, Family: t.ProductFamily, Bundle: t.BundlePath})
		}
		if len(rt.Types) > 0 {
			out = append(out, rt)
		}
	}
	return out, nil
}

// SimTypeInfo is how the picker groups and sizes a device type.
type SimTypeInfo struct {
	Group string // phone, foldable, tablet, tv or wear
	Size  string // `6.3" · 1206×2622`, or "" when the bundle could not be read
}

func simGroup(family string) string {
	switch family {
	case "Apple TV":
		return target.GroupTV
	case "Apple Watch":
		return target.GroupWear
	case "iPad":
		return target.GroupTablet
	default:
		return target.GroupPhone
	}
}

// ParseSimTypeInfo reads a device type's capabilities.plist (as JSON).
//
// Group: foldable when two or more displays are integrated and have a
// digitizer (the Duo), otherwise the product family. Size: the diagonal is
// sqrt(w²+h²) over the display's pitch (hdpi, else main-screen-pitch). A
// device with several panels shows the largest, upright: the Duo's inner
// panel is 2007x2853 in its framebuffer and nativeRotation 270, so it reads
// 7.6" · 2853×2007, the shape its Home Screen has.
func ParseSimTypeInfo(caps []byte, family string) (SimTypeInfo, error) {
	var c struct {
		Caps struct {
			Screen struct {
				W     int     `json:"main-screen-width"`
				H     int     `json:"main-screen-height"`
				Pitch float64 `json:"main-screen-pitch"`
			} `json:"ScreenDimensionsCapability"`
			Displays []struct {
				Type     string  `json:"displayType"`
				Digitize bool    `json:"hasDigitizer"`
				Width    int     `json:"width"`
				Height   int     `json:"height"`
				HDPI     float64 `json:"hdpi"`
				Rotation int     `json:"nativeRotation"`
			} `json:"displays"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(caps, &c); err != nil {
		return SimTypeInfo{}, fmt.Errorf("device type capabilities: %w", err)
	}
	w, h, pitch := c.Caps.Screen.W, c.Caps.Screen.H, c.Caps.Screen.Pitch
	panels := 0
	best := 0
	for _, d := range c.Caps.Displays {
		if d.Type != "integrated" || !d.Digitize || d.Width <= 0 || d.Height <= 0 {
			continue
		}
		panels++
		if area := d.Width * d.Height; area > best {
			best = area
			w, h = d.Width, d.Height
			if family != "Apple Watch" && d.Rotation%180 != 0 {
				w, h = h, w
			}
			if d.HDPI > 0 {
				pitch = d.HDPI
			}
		}
	}
	info := SimTypeInfo{Group: simGroup(family)}
	if panels >= 2 && family == "iPhone" {
		info.Group = target.GroupFoldable
	}
	if w > 0 && h > 0 {
		info.Size = fmt.Sprintf("%d×%d", w, h)
		if pitch > 0 {
			diag := math.Hypot(float64(w), float64(h)) / pitch
			info.Size = fmt.Sprintf("%.1f\" · %s", diag, info.Size)
		}
	}
	return info, nil
}

var (
	simTypeMu    sync.Mutex
	simTypeCache = map[string]SimTypeInfo{}
)

// ReadSimTypeInfos returns the info for each bundle, reading each device
// type's capabilities.plist through plutil once per process. A bundle that
// cannot be read is cached as a phone/iPad with no size rather than retried
// on every request.
func ReadSimTypeInfos(ctx context.Context, types []SimDeviceType) map[string]SimTypeInfo {
	out := make(map[string]SimTypeInfo, len(types))
	var need []SimDeviceType
	simTypeMu.Lock()
	for _, t := range types {
		if v, ok := simTypeCache[t.Bundle]; ok {
			out[t.ID] = v
		} else {
			need = append(need, t)
		}
	}
	simTypeMu.Unlock()
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, t := range need {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			info := SimTypeInfo{Group: simGroup(t.Family)}
			if raw, err := plistJSON(ctx, filepath.Join(t.Bundle, "Contents", "Resources", "capabilities.plist")); err == nil {
				if v, err := ParseSimTypeInfo(raw, t.Family); err == nil {
					info = v
				}
			}
			// A read cut short by the caller's context says nothing about
			// the bundle; caching it would leave the type sizeless for the
			// life of the process.
			if ctx.Err() == nil {
				simTypeMu.Lock()
				simTypeCache[t.Bundle] = info
				simTypeMu.Unlock()
			}
			mu.Lock()
			out[t.ID] = info
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

// ListSimRuntimes runs `xcrun simctl list -j runtimes`.
func ListSimRuntimes(ctx context.Context) ([]SimRuntime, error) {
	out, err := simctlList(ctx, "-j", "runtimes")
	if err != nil {
		return nil, fmt.Errorf("simctl list runtimes: %w", err)
	}
	return ParseSimRuntimes(out)
}
