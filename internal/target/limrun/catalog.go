package limrun

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/bmcreations/loupe/internal/cloud"
)

// The `lim` CLI (0.78.0) has no catalog command. What it accepts is a closed
// set of enum values on `lim android create` and `lim ios create`, printed in
// their --help. The catalog below is built from those enums, and Start
// validates a request against them before any process is spawned, so a bad
// model or OS version is a 400 rather than a failed create.
//
//	lim android create --os-version 14|15|16|17 --model phone|tablet|foldable
//	lim ios create     --os-version 17|18|26|27
//	                   --model iphone|iphone-se|iphone-17e|iphone-16-pro-max|
//	                           ipad-pro-13|iphone-duo|ipad|watch
//
// Re-read `lim android create --help` and `lim ios create --help` when the CLI
// is upgraded: the enums are the only part of this file that can drift.
var (
	androidModels     = []string{"phone", "tablet", "foldable"}
	androidOSVersions = []string{"14", "15", "16", "17"}

	iosModels     = []string{"iphone", "iphone-se", "iphone-17e", "iphone-16-pro-max", "ipad-pro-13", "iphone-duo", "ipad", "watch"}
	iosOSVersions = []string{"17", "18", "26", "27"}
)

// androidAPIByOS maps an Android major version to its API level. A request
// that names an API level is translated through it, since `lim android create`
// takes no --api flag.
var androidAPIByOS = map[string]int{"14": 34, "15": 35, "16": 36, "17": 37}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// iosForm is the form factor shown for an iOS --model value.
func iosForm(model string) string {
	switch {
	case strings.HasPrefix(model, "ipad"):
		return "tablet"
	case model == "iphone-duo":
		return "foldable"
	case model == "watch":
		return "watch"
	}
	return "phone"
}

// staticCatalog lists every model and OS version the CLI accepts. The CLI does
// not say which pairs exist, so each pair is offered and a pair the service
// rejects surfaces as the create error.
func staticCatalog() cloud.Catalog {
	var models []cloud.CatalogModel
	for _, os := range androidOSVersions {
		for _, m := range androidModels {
			models = append(models, cloud.CatalogModel{
				ID: "android-" + os + "-" + m, Model: m, Platform: "android",
				OSVersion: os, API: androidAPIByOS[os], Form: m, Available: true,
			})
		}
	}
	for _, os := range iosOSVersions {
		for _, m := range iosModels {
			models = append(models, cloud.CatalogModel{
				ID: "ios-" + os + "-" + m, Model: m, Platform: "ios",
				OSVersion: os, Form: iosForm(m), Available: true,
			})
		}
	}
	return buildCatalog(models)
}

// majorVersion reduces "18.2", "iOS 26" or "Android 15" to "18", "26", "15".
func majorVersion(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "android")
	s = strings.TrimPrefix(s, "ios")
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '.'); i >= 0 {
		s = s[:i]
	}
	return s
}

// createArgs is the validated `--model` and `--os-version` for a create, with
// empty meaning "let Limrun pick".
type createArgs struct {
	Model, OSVersion string
}

// resolveCreate validates a start request against the CLI's enums. The
// catalog id (DeviceID) fills a model or version the request left empty.
func resolveCreate(req cloud.StartRequest) (createArgs, error) {
	model := strings.ToLower(strings.TrimSpace(req.Model))
	osv := majorVersion(req.OSVersion)

	if id := strings.TrimSpace(req.DeviceID); id != "" {
		var found bool
		for _, m := range staticCatalog().Models {
			if m.ID == id && m.Platform == req.Platform {
				found = true
				if model == "" {
					model = m.Model
				}
				if osv == "" {
					osv = m.OSVersion
				}
			}
		}
		if !found {
			return createArgs{}, fmt.Errorf("%w: unknown Limrun %s device %q", cloud.ErrBadRequest, req.Platform, id)
		}
	}

	var models, versions []string
	switch req.Platform {
	case "android":
		models, versions = androidModels, androidOSVersions
		if req.API > 0 {
			var osFromAPI string
			for v, api := range androidAPIByOS {
				if api == req.API {
					osFromAPI = v
				}
			}
			if osFromAPI == "" {
				return createArgs{}, fmt.Errorf("%w: Android API %d is not offered by Limrun (API %s)", cloud.ErrBadRequest, req.API, apiLevelList())
			}
			if osv != "" && osv != osFromAPI {
				return createArgs{}, fmt.Errorf("%w: Android API %d is Android %s, not %s", cloud.ErrBadRequest, req.API, osFromAPI, osv)
			}
			osv = osFromAPI
		}
	case "ios":
		models, versions = iosModels, iosOSVersions
	}
	if model != "" && !contains(models, model) {
		return createArgs{}, fmt.Errorf("%w: Limrun %s model %q is not one of %s", cloud.ErrBadRequest, req.Platform, req.Model, strings.Join(models, ", "))
	}
	if osv != "" && !contains(versions, osv) {
		return createArgs{}, fmt.Errorf("%w: Limrun %s OS version %q is not one of %s", cloud.ErrBadRequest, req.Platform, req.OSVersion, strings.Join(versions, ", "))
	}
	return createArgs{Model: model, OSVersion: osv}, nil
}

func apiLevelList() string {
	var parts []string
	for _, os := range androidOSVersions {
		parts = append(parts, strconv.Itoa(androidAPIByOS[os]))
	}
	return strings.Join(parts, ", ")
}
