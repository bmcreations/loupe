package revyl

import (
	"context"
	"fmt"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
	"github.com/bmcreations/loupe/internal/target/ios"
)

var _ target.Framer = (*Target)(nil)

// DeviceFrame resolves a bezel for a Revyl cloud device from the host's local
// SDK skins (Android) or Xcode DeviceKit chrome (iOS) by model name. When an
// Android host has no matching SDK skin, ModelSkinFrame falls back to a derived
// rounded bezel sized to the live stream.
func (t *Target) DeviceFrame(ctx context.Context) (*target.DeviceFrame, error) {
	switch t.Session.Platform {
	case "android":
		w, h, _ := t.ScreenSize(ctx)
		return android.ModelSkinFrame("", t.Model, w, h)
	case "ios":
		return ios.FrameForModelName(ctx, t.Model)
	default:
		return nil, fmt.Errorf("revyl: no device frame for platform %q", t.Session.Platform)
	}
}

// FrameAsset serves one of the bezel images declared by DeviceFrame.
func (t *Target) FrameAsset(ctx context.Context, name string) ([]byte, string, error) {
	switch t.Session.Platform {
	case "android":
		return android.ModelSkinAsset("", t.Model, name)
	case "ios":
		return ios.FrameAssetForModelName(ctx, t.Model, name)
	default:
		return nil, "", fmt.Errorf("revyl: no frame asset for platform %q", t.Session.Platform)
	}
}
