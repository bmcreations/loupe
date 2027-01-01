package android

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

func conditionShell() *fakeShell {
	return &fakeShell{answers: map[string]string{
		"cmd uimode night":                               "Night mode: no",
		"settings get system font_scale":                 "1",
		"settings get global window_animation_scale":     "1",
		"settings get global transition_animation_scale": "1",
		"settings get global animator_duration_scale":    "1",
		"getprop gsm.sim.state":                          "LOADED",
		"getprop ro.build.version.sdk":                   "36",
		"cmd connectivity airplane-mode":                 "disabled",
		"settings get global wifi_on":                    "1",
		conditionCommands[2]:                             "mobile_data=1\nmulti_sim_data_call=1\nmobile_data1=0",
		"dumpsys battery":                                "Current Battery Service state:\r\n  AC powered: true\r\n  level: 72\r\n  scale: 100\r\n",
	}}
}

func TestEmulatorConditions(t *testing.T) {
	want := map[string]any{"airplaneMode": false, "wifi": true, "mobileData": false, "batteryLevel": 72.0, "batteryCharging": true}
	for _, physical := range []bool{true, false} {
		f := conditionShell()
		a := newFakeSettings(f)
		if !physical {
			a.avd = true
			a.emu = (&fakeFold{}).emu
		}
		rows, err := a.Settings(t.Context())
		if err != nil || len(f.calls) != 1 {
			t.Fatalf("GET %v, calls %v", err, f.calls)
		}
		got := byID(rows)
		for id, v := range want {
			r := got[id]
			if physical {
				if r.Supported || r.Reason == "" {
					t.Errorf("physical %s: %+v", id, r)
				}
				if _, _, err := a.ApplySettings(t.Context(), map[string]any{id: v}); !errors.Is(err, target.ErrInvalidSetting) || len(f.calls) != 1 {
					t.Fatalf("physical %s: %v, calls %v", id, err, f.calls)
				}
				continue
			}
			if !r.Supported || r.Value != v || !slices.Contains(new(Emulator).ClaimScopedSettings(), id) {
				t.Errorf("emulator %s: %+v", id, r)
			}
			if id == "batteryLevel" {
				if r.Type != target.SettingRange || *r.Min != 0 || *r.Max != 100 || *r.Step != 1 {
					t.Errorf("bad range %+v", r)
				}
			} else if r.Type != SettingBool {
				t.Errorf("want bool %+v", r)
			}
		}
	}
}

func TestEmulatorConditionsUnsupportedAndUnread(t *testing.T) {
	f := conditionShell()
	f.answers["getprop ro.build.version.sdk"] = "29"
	f.answers["dumpsys battery"] = "permission denied"
	a := &androidSettings{avd: true, sh: f.run, emu: (&fakeFold{}).emu}
	rows, err := a.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := byID(rows)
	if r := got["airplaneMode"]; r.Supported || r.Unread || r.Reason == "" {
		t.Errorf("API 29: %+v", r)
	}
	for _, id := range []string{"batteryCharging", "batteryLevel"} {
		if r := got[id]; r.Supported || !r.Unread {
			t.Errorf("unread %s: %+v", id, r)
		}
	}
	if _, _, err := a.ApplySettings(t.Context(), map[string]any{"airplaneMode": true}); !errors.Is(err, target.ErrInvalidSetting) {
		t.Fatalf("API 29: %v", err)
	}
}

func TestEmulatorConditionsInvalid(t *testing.T) {
	for id, vs := range map[string][]any{
		"batteryLevel": {-1.0, 101.0, 1.5, "23", nil}, "airplaneMode": {"enable"}, "mobileData": {1.0}, "wifi": {"false; reboot"}, "batteryCharging": {nil}, "networkSpeed": {"full"}, "networkDelay": {"none"},
	} {
		for _, v := range vs {
			f := conditionShell()
			console := &fakeFold{}
			a := &androidSettings{avd: true, sh: f.run, emu: console.emu}
			if _, _, err := a.ApplySettings(t.Context(), map[string]any{id: v, "darkMode": true}); !errors.Is(err, target.ErrInvalidSetting) || len(console.emus) > 0 || len(f.calls) > 0 {
				t.Errorf("%s=%v: %v, calls %v %v", id, v, err, f.calls, console.emus)
			}
		}
	}
}

func TestEmulatorConditionsConsoleFailureRollsBack(t *testing.T) {
	f := conditionShell()
	var calls []string
	a := &androidSettings{avd: true, sh: f.run, emu: func(_ context.Context, args ...string) (string, error) {
		cmd := strings.Join(args, " ")
		calls = append(calls, cmd)
		if cmd == "power ac off" {
			return "power\r\nKO: refused\r\n", nil
		}
		if cmd == "power capacity 0" {
			f.answers["dumpsys battery"] = "AC powered: true\nlevel: 0"
		}
		if cmd == "power capacity 72" {
			f.answers["dumpsys battery"] = "AC powered: true\nlevel: 72"
		}
		return "OK\r\n", nil
	}}
	failed, nr, err := a.ApplySettings(t.Context(), map[string]any{"batteryLevel": 0.0, "batteryCharging": false})
	if err == nil || !strings.Contains(err.Error(), "KO") || !slices.Equal(failed, []string{"batteryCharging"}) || len(nr) != 0 || !slices.Equal(calls, []string{"power capacity 0", "power ac off", "power ac on", "power capacity 72"}) {
		t.Fatalf("failed %v, not restored %v, calls %v, error %v", failed, nr, calls, err)
	}
}

func TestEmulatorConditionsRejectForwardedPhone(t *testing.T) {
	d := NewDevice(ADB{}, DeviceInfo{Serial: "emulator-5554", Emulator: true, Class: EmulatorOther}, "", "")
	if _, ok := newAndroidSettings(d).fieldByID("wifi"); ok || slices.Contains(d.ClaimScopedSettings(), "wifi") {
		t.Fatal("forwarded phone exposed Wi-Fi")
	}
}

func TestEmulatorConditionsSubscription(t *testing.T) {
	for _, test := range []struct {
		state, settings string
		unread          bool
	}{
		{"ABSENT", "mobile_data=1", false},
		{"READY", "mobile_data=1", true},
		{"", "", true},
		{"LOADED", "permission denied", true},
	} {
		f := conditionShell()
		f.answers["getprop gsm.sim.state"] = test.state
		f.answers[conditionCommands[2]] = test.settings
		a := &androidSettings{avd: true, sh: f.run, emu: (&fakeFold{}).emu}
		rows, err := a.Settings(t.Context())
		r := byID(rows)["mobileData"]
		if err != nil || r.Supported || r.Unread != test.unread || r.Reason == "" {
			t.Fatalf("%q: %+v %v", test.state, r, err)
		}
		_, _, err = a.ApplySettings(t.Context(), map[string]any{"airplaneMode": true, "mobileData": false, "darkMode": true})
		if err == nil || len(f.calls) != 2 || !test.unread && !errors.Is(err, target.ErrInvalidSetting) {
			t.Fatalf("%s: %v calls %v", test.state, err, f.calls)
		}
		_, _, err = a.ApplySettings(target.WithSettingsRestore(t.Context()), map[string]any{"mobileData": false})
		want := target.ErrInvalidSetting
		if test.unread {
			want = target.ErrDeviceUnreachable
		}
		if !errors.Is(err, want) {
			t.Fatalf("%s: restore error %v, unread=%v", test.state, err, test.unread)
		}
	}
}

func TestEmulatorConditionsRadioRollback(t *testing.T) {
	f := conditionShell()
	var writes []string
	a := &androidSettings{avd: true, emu: (&fakeFold{}).emu, sh: func(ctx context.Context, args ...string) (string, error) {
		c := joinArgs(args)
		if len(args) == 1 {
			return f.run(ctx, args...)
		}
		writes = append(writes, c)
		switch c {
		case "cmd connectivity airplane-mode enable":
			f.answers["cmd connectivity airplane-mode"] = "enabled"
			f.answers["settings get global wifi_on"] = "3"
		case "cmd connectivity airplane-mode disable":
			f.answers["cmd connectivity airplane-mode"] = "disabled"
			f.answers["settings get global wifi_on"] = "1"
		case "svc wifi disable":
			f.answers["settings get global wifi_on"] = "0"
		case "svc wifi enable":
			f.answers["settings get global wifi_on"] = "1"
		case "svc data enable":
			f.answers[conditionCommands[2]] = "multi_sim_data_call=1\nmobile_data=1"
		case "svc data disable":
			f.answers[conditionCommands[2]] = "multi_sim_data_call=1\nmobile_data=0"
		}
		return "", nil
	}}
	a.emu = func(_ context.Context, args ...string) (string, error) {
		if joinArgs(args) == "power capacity 19" {
			return "KO: rejected", nil
		}
		return "OK", nil
	}
	_, nr, err := a.ApplySettings(t.Context(), map[string]any{"mobileData": true, "airplaneMode": true, "wifi": false, "batteryLevel": 19.0})
	if err == nil || len(nr) != 0 || len(writes) != 6 || writes[0] != "svc data enable" || writes[1] != "cmd connectivity airplane-mode enable" {
		t.Fatalf("err=%v not restored=%v writes=%v", err, nr, writes)
	}
	rows, _ := a.Settings(t.Context())
	for id, want := range map[string]bool{"airplaneMode": false, "wifi": true, "mobileData": false} {
		if r := byID(rows)[id]; r.Value != want {
			t.Errorf("%s = %+v", id, r)
		}
	}
}

func TestEmulatorConditionsSuspendedWiFi(t *testing.T) {
	for _, raw := range []string{"0", "3"} {
		f := conditionShell()
		f.answers["settings get global wifi_on"] = raw
		a := &androidSettings{avd: true, sh: f.run, emu: (&fakeFold{}).emu}
		rows, err := a.Settings(t.Context())
		if r := byID(rows)["wifi"]; err != nil || r.Value != false || r.WiFiDisabledByAirplaneMode != (raw == "3") {
			t.Fatalf("wifi_on=%s: %+v, %v", raw, r, err)
		}
	}
}

func TestEmulatorConditionsRollbackKeepsSuspension(t *testing.T) {
	f := conditionShell()
	f.answers["cmd connectivity airplane-mode"] = "enabled"
	f.answers["settings get global wifi_on"] = "3"
	a := &androidSettings{avd: true, sh: func(ctx context.Context, args ...string) (string, error) {
		switch joinArgs(args) {
		case "svc wifi disable":
			f.answers["settings get global wifi_on"] = "0"
		case "svc wifi enable":
			f.answers["settings get global wifi_on"] = "2"
		default:
			return f.run(ctx, args...)
		}
		return "", nil
	}, emu: func(_ context.Context, args ...string) (string, error) {
		if joinArgs(args) == "power capacity 19" {
			return "KO: refused", nil
		}
		return "OK", nil
	}}
	_, nr, err := a.ApplySettings(t.Context(), map[string]any{"wifi": true, "batteryLevel": 19.0})
	if err == nil || len(nr) > 0 || f.answers["settings get global wifi_on"] != "3" {
		t.Fatalf("KO left Wi-Fi %s, not restored %v, err %v", f.answers["settings get global wifi_on"], nr, err)
	}
}
