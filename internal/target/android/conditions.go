package android

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// Changing airplane mode can also change Wi-Fi. Apply the explicit radio
// choices afterwards and capture all originals before the first write.
var conditionFields = []settingField{
	{id: "mobileData", typ: SettingBool, validate: validateBool},
	{id: "airplaneMode", typ: SettingBool, validate: validateBool},
	{id: "wifi", typ: SettingBool, validate: validateBool},
	{id: "batteryLevel", typ: target.SettingRange, min: 0, max: 100, step: 1, validate: validateBatteryLevel},
	{id: "batteryCharging", typ: SettingBool, validate: validateBool},
}

func validateBatteryLevel(f settingField, v any) error {
	if err := validateRange(f, v); err != nil {
		return err
	}
	if n := v.(float64); math.Trunc(n) != n {
		return fmt.Errorf("want a whole percentage")
	}
	return nil
}

var conditionCommands = []string{
	"cmd connectivity airplane-mode",
	"settings get global wifi_on",
	"settings list global | grep -E '^(mobile_data[0-9]*|multi_sim_data_call)='",
	"dumpsys battery",
	"getprop gsm.sim.state",
}

func conditionRows(sdk string, sections []string) []target.Setting {
	values := map[string]any{}
	api, _ := strconv.Atoi(strings.TrimSpace(sdk))
	if sections != nil {
		switch strings.TrimSpace(sections[0]) {
		case "enabled":
			values["airplaneMode"] = true
		case "disabled":
			values["airplaneMode"] = false
		}
		// Android also records enabled in airplane mode (2) and disabled by it (3).
		switch strings.TrimSpace(sections[1]) {
		case "1", "2":
			values["wifi"] = true
		case "0", "3":
			values["wifi"] = false
		}
		switch mobileDataValue(sections[2]) {
		case "1":
			values["mobileData"] = true
		case "0":
			values["mobileData"] = false
		}
		for line := range strings.SplitSeq(sections[3], "\n") {
			k, v, _ := strings.Cut(strings.TrimSpace(line), ": ")
			switch k {
			case "level":
				if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 100 {
					values["batteryLevel"] = float64(n)
				}
			case "AC powered":
				if v == "true" || v == "false" {
					values["batteryCharging"] = v == "true"
				}
			}
		}
	}
	rows := make([]target.Setting, 0, len(conditionFields))
	for _, f := range conditionFields {
		r := target.Setting{ID: f.id, Type: f.typ, Applies: "immediately"}
		if f.typ == target.SettingRange {
			r.Min, r.Max, r.Step = ptr(f.min), ptr(f.max), ptr(f.step)
		}
		switch {
		case sections == nil:
			r.Reason = "Emulator only. Changing radios on a phone can disconnect wireless adb."
		case f.id == "airplaneMode" && api > 0 && api < 30:
			r.Reason = "Airplane mode requires Android API 30 or later"
		case f.id == "mobileData" && strings.TrimSpace(sections[4]) == "ABSENT":
			r.Reason = "No SIM installed"
		case f.id == "mobileData" && values[f.id] == nil:
			r.Unread, r.Reason = true, "No active data subscription yet"
		case values[f.id] == nil || f.id == "airplaneMode" && api <= 0:
			r.Unread, r.Reason = true, "Could not read "+f.id
		default:
			r.Supported, r.Value = true, values[f.id]
			r.WiFiDisabledByAirplaneMode = f.id == "wifi" && strings.TrimSpace(sections[1]) == "3"
		}
		rows = append(rows, r)
	}
	return rows
}

// Read just the condition sections for rollback and write confirmation.
func readConditions(ctx context.Context, sh shellFunc) (map[string]target.Setting, error) {
	nonce, err := newNonce()
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	cmds := append([]string{"getprop ro.build.version.sdk"}, conditionCommands...)
	for i, c := range cmds {
		b.WriteString(sectionEcho(nonce, i) + "; " + c + "\n")
	}
	b.WriteString(sectionEcho(nonce, len(cmds)) + "\n")
	out, err := sh(ctx, b.String())
	if err != nil {
		return nil, err
	}
	sec, ok := splitSections(out, nonce, len(cmds))
	if !ok {
		return nil, fmt.Errorf("incomplete emulator conditions")
	}
	rows := map[string]target.Setting{}
	for _, r := range conditionRows(sec[0], sec[1:]) {
		rows[r.ID] = r
	}
	return rows, nil
}

// Bind the writes and their rollback to this PUT's snapshot. A failed read
// during restore must leave the row pending and prevent a warm save.
func (a *androidSettings) prepareConditions(ctx context.Context, order []settingField) error {
	var before map[string]target.Setting
	suspendedWiFi := -1
	for i, f := range order {
		if !slices.ContainsFunc(conditionFields, func(c settingField) bool { return c.id == f.id }) {
			continue
		}
		if before == nil {
			var err error
			before, err = readConditions(ctx, a.sh)
			if err != nil {
				return fmt.Errorf("%w: %w", target.ErrDeviceUnreachable, err)
			}
		}
		row := before[f.id]
		if row.Unread && target.RestoringSettings(ctx) {
			return fmt.Errorf("%w: %s", target.ErrDeviceUnreachable, row.Reason)
		}
		if !row.Supported {
			return fmt.Errorf("%w: %s", target.ErrInvalidSetting, row.Reason)
		}
		if row.WiFiDisabledByAirplaneMode {
			suspendedWiFi = i
		}
		order[i].write = func(ctx context.Context, sh shellFunc, v any) error {
			return writeCondition(ctx, sh, a.emu, f.id, v)
		}
		order[i].readRestore = func(context.Context, shellFunc) (func(context.Context, shellFunc) error, error) {
			return func(ctx context.Context, sh shellFunc) error {
				if row.WiFiDisabledByAirplaneMode {
					// A failed Wi-Fi write can leave the suspension intact.
					// Never turn a suspended radio into a manual off.
					cur, err := readConditions(ctx, sh)
					if err != nil || cur["wifi"].WiFiDisabledByAirplaneMode {
						return err
					}
					return writeCondition(ctx, sh, a.emu, "wifi", true)
				}
				return writeCondition(ctx, sh, a.emu, f.id, row.Value)
			}, nil
		}
	}
	// svc wifi cannot recreate Android's suspended state. Defer this
	// write until all other fields have succeeded so a later failure
	// cannot turn a suspended radio into an explicit on or off.
	if suspendedWiFi >= 0 {
		wifi := order[suspendedWiFi]
		copy(order[suspendedWiFi:], order[suspendedWiFi+1:])
		order[len(order)-1] = wifi
	}
	return nil
}

func writeCondition(ctx context.Context, sh shellFunc, emu emuFunc, id string, v any) error {
	toggle := "disable"
	if v == true {
		toggle = "enable"
	}
	var err error
	switch id {
	case "airplaneMode":
		_, err = sh(ctx, "cmd", "connectivity", "airplane-mode", toggle)
	case "wifi":
		_, err = sh(ctx, "svc", "wifi", toggle)
	case "mobileData":
		_, err = sh(ctx, "svc", "data", toggle)
	case "batteryLevel", "batteryCharging":
		key, arg := "ac", "off"
		if id == "batteryLevel" {
			key, arg = "capacity", strconv.Itoa(int(v.(float64)))
		} else if v == true {
			arg = "on"
		}
		var out string
		out, err = emu(ctx, "power", key, arg)
		if err == nil && strings.TrimSpace(out) != "OK" {
			return fmt.Errorf("emu power %s: %s", key, strings.TrimSpace(out))
		}
	default:
		return fmt.Errorf("unknown condition %q", id)
	}
	if err != nil {
		return err
	}
	// svc can return before Android accepts a change, even if it never
	// takes effect. Do not let that look like a successful restore.
	deadline := time.Now().Add(2 * time.Second)
	for {
		rows, err := readConditions(ctx, sh)
		if err != nil {
			return err
		}
		if rows[id].Value == v {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s still reads %v after setting %v", id, rows[id].Value, v)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// svc data targets the default data subscription. Its per-subscription
// value supersedes the device default once Android has written one.
func mobileDataValue(section string) string {
	values := map[string]string{}
	for line := range strings.SplitSeq(section, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok {
			values[k] = v
		}
	}
	sub, err := strconv.Atoi(values["multi_sim_data_call"])
	if err != nil || sub < 0 {
		return ""
	}
	if v, ok := values["mobile_data"+strconv.Itoa(sub)]; ok {
		return v
	}
	return values["mobile_data"]
}
