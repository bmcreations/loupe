package android

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bmcreations/loupe/internal/target"
)

// The display and accessibility fields and the language of each app are
// readable after a restart. Location has no read-back, and the two fold
// controls share a single sensor.
func claimScopedIDs(emulator bool) []string {
	ids := []string{"appLanguage"}
	for _, f := range settingFields {
		ids = append(ids, f.id)
	}
	if emulator {
		for _, f := range conditionFields {
			ids = append(ids, f.id)
		}
	}
	return ids
}

func (*Emulator) ClaimScopedSettings() []string { return claimScopedIDs(true) }
func (t *Device) ClaimScopedSettings() []string {
	return claimScopedIDs(t.info.AVD != "" && t.info.Emulator)
}

func (t *Device) RestoreRawSetting(ctx context.Context, row target.Setting, raw []string, last any) error {
	t.settingsMu.Lock()
	defer t.settingsMu.Unlock()
	return restoreRawSetting(ctx, newAndroidSettings(t).sh, row, raw, last)
}

var scaleValue = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

func restoreRawSetting(ctx context.Context, sh shellFunc, row target.Setting, raw []string, last any) error {
	invalid := fmt.Errorf("%w: invalid saved %s", target.ErrInvalidSetting, row.ID)
	if len(raw) == 0 || len(row.RestoreRaw) != len(raw) {
		return invalid
	}
	saved := raw[0]
	switch row.ID {
	case "darkMode":
		if !slices.Contains([]string{"yes", "no", "auto", "custom_schedule", "custom_bedtime"}, saved) {
			return invalid
		}
		if row.RestoreRaw[0] != map[bool]string{true: "yes", false: "no"}[last == true] {
			return nil
		}
		_, err := sh(ctx, "cmd", "uimode", "night", ShellQuote(saved))
		return err
	case "layoutBounds":
		if saved != "" && saved != "true" && saved != "false" && saved != "0" && saved != "1" {
			return invalid
		}
		if row.RestoreRaw[0] != strconv.FormatBool(last == true) {
			return nil
		}
		if _, err := sh(ctx, "setprop", "debug.layout", ShellQuote(saved)); err != nil {
			return err
		}
		_, _ = sh(ctx, "service", "call", "activity", "1599295570")
		return nil
	case "fontScale", "reduceMotion":
		namespace, keys := "system", []string{"font_scale"}
		if row.ID == "reduceMotion" {
			namespace, keys = "global", animationScaleKeys
			// A custom scale also reads as reduceMotion=false. Leave it
			// alone unless all three keys still match our write.
			want := 1.0
			if last == true {
				want = 0
			}
			for _, v := range row.RestoreRaw {
				n, err := strconv.ParseFloat(v, 64)
				if err != nil || n != want {
					return nil
				}
			}
		}
		if len(raw) != len(keys) {
			return invalid
		}
		for _, v := range raw {
			if v != "" && v != "null" && !scaleValue.MatchString(v) {
				return invalid
			}
		}
		for i, key := range keys {
			var err error
			if raw[i] == "" || raw[i] == "null" {
				_, err = sh(ctx, "settings", "delete", namespace, key)
			} else {
				_, err = sh(ctx, "settings", "put", namespace, key, ShellQuote(raw[i]))
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	return invalid
}

func (t *Device) RestoreAppLanguage(ctx context.Context, pkg string, raw []string, last any) (bool, error) {
	t.settingsMu.Lock()
	defer t.settingsMu.Unlock()
	return restoreAppLanguage(ctx, newAndroidSettings(t).sh, pkg, raw, last)
}

var savedLocales = regexp.MustCompile(`^([a-zA-Z0-9-]+(,[a-zA-Z0-9-]+)*)?$`)

func restoreAppLanguage(ctx context.Context, sh shellFunc, pkg string, raw []string, last any) (bool, error) {
	if !packageNameRe.MatchString(pkg) || len(raw) != 1 || !savedLocales.MatchString(raw[0]) {
		return false, fmt.Errorf("%w: invalid saved app language", target.ErrInvalidSetting)
	}
	out, err := sh(ctx, "cmd", "locale", "get-app-locales", ShellQuote(pkg))
	m := appLocalesRe.FindStringSubmatch(strings.TrimSpace(out))
	if err != nil || m == nil || m[1] != pkg {
		// A successful package listing distinguishes an uninstall from
		// an offline device. A filter can match multiple package names.
		list, listErr := sh(ctx, "pm", "list", "packages", ShellQuote(pkg))
		if listErr == nil && !slices.Contains(strings.Fields(list), "package:"+pkg) && (strings.TrimSpace(list) == "" || strings.HasPrefix(list, "package:")) {
			return false, fmt.Errorf("%w: %s is no longer installed", target.ErrInvalidSetting, pkg)
		}
		return false, fmt.Errorf("cannot read locales for %s", pkg)
	}
	if m[2] != last {
		return false, nil
	}
	return true, setAppLanguage(ctx, sh, pkg, raw[0])
}
