package revyl

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/bmcreations/loupe/internal/target/android"
)

func TestAndroidModelSkinFrameAndDerivedFallback(t *testing.T) {
	// Temp Android SDK with a pixel_7 skin.
	sdk := t.TempDir()
	skinDir := filepath.Join(sdk, "skins", "pixel_7")
	if err := os.MkdirAll(skinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	layout := `parts {
  device {
    display {
      width 1080
      height 2400
      x 60
      y 60
    }
  }
  portrait {
    background {
      image back.webp
    }
  }
}
layouts {
  portrait {
    width 1200
    height 2520
    part1 {
      name portrait
      x 0
      y 0
    }
    part2 {
      name device
      x 60
      y 60
    }
  }
}
`
	if err := os.WriteFile(filepath.Join(skinDir, "layout"), []byte(layout), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skinDir, "back.webp"), []byte("RIFFfake"), 0o644); err != nil {
		t.Fatal(err)
	}

	f, err := android.ModelSkinFrame(sdk, "Pixel 7", 1080, 2400)
	if err != nil {
		t.Fatalf("ModelSkinFrame(Pixel 7): %v", err)
	}
	if f.Source != "skin" || f.Background != "back.webp" {
		t.Fatalf("got %+v, want skin with back.webp", f)
	}

	raw, mime, err := android.ModelSkinAsset(sdk, "Pixel 7", "back.webp")
	if err != nil || mime != "image/webp" || string(raw) != "RIFFfake" {
		t.Fatalf("ModelSkinAsset: raw=%q mime=%q err=%v", raw, mime, err)
	}

	// Missing skin falls back to derived rounded bezel when stream dimensions are known.
	f, err = android.ModelSkinFrame(sdk, "Unknown Cloud Phone", 1080, 2400)
	if err != nil {
		t.Fatalf("derived fallback: %v", err)
	}
	if f.Source != "derived" || f.CornerRadius <= 0 || f.Display.Width != 1080 {
		t.Fatalf("got %+v, want derived frame", f)
	}
}

func TestTargetDeviceFrameUnsupportedPlatform(t *testing.T) {
	tgt := &Target{Session: Session{Platform: "unknown"}}
	if _, err := tgt.DeviceFrame(context.Background()); err == nil {
		t.Fatal("expected error for unknown platform")
	}
}
