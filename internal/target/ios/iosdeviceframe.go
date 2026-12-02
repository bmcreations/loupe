package ios

import (
	"context"
	"fmt"

	"github.com/bmcreations/loupe/internal/target"
)

// A physical iPhone wears the bezel of the simulator device type that
// simulates its model: devicectl's productType ("iPhone17,1") is matched to
// the iPhone device type whose modelIdentifier it is, and that DeviceKit
// chrome is drawn the same way and cached in the same place as a simulator's
// (simframe.go). The simulator's screen is the phone's framebuffer at the same
// scale, 1206x2622 on an iPhone 16 Pro for both.
//
// There is no frame for an iPad, a model Xcode has no device type for, or a
// Mac without Xcode's device types; the client then draws none, as it did
// before. ContentRotation is left unset: nothing here reads which way a
// physical phone is held.

var _ target.Framer = (*Device)(nil)

// DeviceFrame implements Framer from the DeviceKit chrome of the phone's
// simulator device type.
func (d *Device) DeviceFrame(ctx context.Context) (*target.DeviceFrame, error) {
	c, err := d.frameArt(ctx)
	if err != nil {
		return nil, err
	}
	f := *c.frame
	return &f, nil
}

// FrameAsset serves one of the two images DeviceFrame named. A phone has one
// panel, so only the plain names are declared.
func (d *Device) FrameAsset(ctx context.Context, name string) ([]byte, string, error) {
	if name != simFrameBack && name != simFrameMask {
		return nil, "", fmt.Errorf("frame asset %q is not declared by this device", name)
	}
	c, err := d.frameArt(ctx)
	if err != nil {
		return nil, "", err
	}
	if name == simFrameBack {
		return c.back, "image/png", nil
	}
	return c.mask, "image/png", nil
}

func (d *Device) frameArt(ctx context.Context) (*simFrameCache, error) {
	dt, err := d.frameDeviceType(ctx)
	if err != nil {
		return nil, err
	}
	c := frameArt(ctx, dt, 0)
	if c.err != nil {
		return nil, c.err
	}
	return c, nil
}

// frameDeviceType is the simulator device type for this phone's model, looked
// up once per model.
func (d *Device) frameDeviceType(ctx context.Context) (string, error) {
	info := d.Info()
	if info.Form != "phone" {
		return "", fmt.Errorf("no device frame for an iPad")
	}
	d.mu.Lock()
	model, dt := d.frameModel, d.frameType
	d.mu.Unlock()
	if model == info.ProductType && dt != "" {
		return dt, nil
	}
	dt, err := deviceTypeForModel(ctx, info.ProductType)
	if err != nil {
		return "", err
	}
	d.mu.Lock()
	d.frameModel, d.frameType = info.ProductType, dt
	d.mu.Unlock()
	return dt, nil
}
