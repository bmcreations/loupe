package argent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/lazyregexp"
)

var presetID = lazyregexp.New(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// Catalog IDs carry both selectors so a client can start a row by ID alone.
func resolveAndroid(req *cloud.StartRequest) error {
	if req.DeviceID != "" {
		model, api, ok := strings.Cut(req.DeviceID, ":")
		if !ok || !allDigits(api) || !presetID.MatchString(model) ||
			(req.Model != "" && req.Model != model) ||
			(req.OSVersion != "" && strings.TrimPrefix(req.OSVersion, "API ") != api) {
			return fmt.Errorf("%w: invalid Android deviceId", cloud.ErrBadRequest)
		}
		req.Model, req.OSVersion = model, api
	}
	if req.Model != "" && !presetID.MatchString(req.Model) {
		return fmt.Errorf("%w: invalid Android preset", cloud.ErrBadRequest)
	}
	if req.OSVersion == "" && req.API != 0 {
		req.OSVersion = strconv.Itoa(req.API)
	}
	if req.OSVersion != "" {
		api := strings.TrimPrefix(req.OSVersion, "API ")
		n, err := strconv.Atoi(api)
		if !allDigits(api) || err != nil || n <= 0 || (req.API != 0 && req.API != n) {
			return fmt.Errorf("%w: invalid Android API level", cloud.ErrBadRequest)
		}
		req.OSVersion = strconv.Itoa(n)
	}
	return nil
}

const androidADBWait = 45 * time.Second

// androidArgs are the arguments for an Android lease. The CLI's own wait is
// kept shorter than acquireTimeout minus androidADBWait so a slow acquire
// finishes cleanly inside the CLI instead of being killed before it returns a
// lease ID, while leaving room for the subsequent ADB presence wait.
func androidArgs(req cloud.StartRequest) []string {
	secs := int((acquireTimeout - androidADBWait - 10*time.Second) / time.Second)
	args := []string{"acquire", "--platform", "android", "--json", "--timeout", strconv.Itoa(secs)}
	if req.Model != "" {
		args = append(args, "--device", req.Model)
	}
	if req.OSVersion != "" {
		args = append(args, "--api-level", req.OSVersion)
	}
	return args
}

func validSerial(serial string) bool {
	if !strings.Contains(serial, ":") {
		return ValidLeaseID(serial)
	}
	host, port, err := net.SplitHostPort(serial)
	if err != nil || !allDigits(port) {
		return false
	}
	n, err := strconv.ParseUint(port, 10, 16)
	return err == nil && n > 0 && (host == "localhost" || net.ParseIP(host).IsLoopback())
}

func parseAndroidAcquire(raw []byte) (Lease, string, error) {
	// Keep the lease ID even when another field is malformed.
	lease := Lease{LeaseID: acquireLeaseID(raw)}
	if lease.LeaseID == "" {
		return lease, "", errors.New("argent acquire: missing or invalid Android lease ID")
	}
	var doc struct {
		Platform string `json:"platform"`
		Instance string `json:"instance_id"`
		Serial   string `json:"adb_serial"`
		Config   struct {
			Device string `json:"device"`
			Label  string `json:"label"`
			Form   string `json:"form_factor"`
			API    int    `json:"api_level"`
		} `json:"config"`
	}
	if json.Unmarshal(raw, &doc) != nil || (doc.Platform != "" && doc.Platform != "android") || !validSerial(doc.Serial) {
		return lease, "", errors.New("argent acquire: invalid Android lease or ADB serial")
	}
	lease.InstanceID = doc.Instance
	lease.Device, lease.Model, lease.Form = doc.Config.Device, cmp.Or(doc.Config.Label, doc.Config.Device), doc.Config.Form
	if doc.Config.API > 0 {
		lease.OSVersion = strconv.Itoa(doc.Config.API)
	}
	return lease, doc.Serial, nil
}

// The CLI connects the tunnel itself. Only the ADB tracker registers a target.
func (p *Provider) finishAndroid(ctx context.Context, key string, lease Lease, serial string) {
	ctx, cancel := context.WithTimeout(ctx, androidADBWait)
	defer cancel()
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		state := p.presence(serial)
		if state == "device" {
			break
		}
		select {
		case <-ctx.Done():
			if state == "" {
				state = "absent"
			}
			p.releaseFailedStart(key, lease, fmt.Sprintf("waiting for Argent ADB device (state=%s): %v", state, ctx.Err()))
			return
		case <-t.C:
		}
	}
	p.mu.Lock()
	it := p.findLocked(key)
	if it == nil || p.closing || it.State != cloud.StateStarting {
		p.mu.Unlock()
		return
	}
	it.State, it.ActiveAt = cloud.StateActive, p.now().UTC()
	_ = p.saveLocked()
	p.mu.Unlock()
	p.record(map[string]any{"op": "active", "key": key, "target": serial, "leaseId": lease.LeaseID})
}

func disconnectADB(ctx context.Context, bin, serial string) {
	cmd := exec.CommandContext(ctx, bin, "disconnect", serial)
	cmd.Env = cloud.ChildEnv([]string{"ADB_", "ANDROID_"})
	_ = cmd.Run()
}
