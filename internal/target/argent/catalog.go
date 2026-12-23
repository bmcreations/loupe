package argent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"

	"github.com/bmcreations/loupe/internal/cloud"
)

// Catalog uses the daemon's platform grants. Older logins without platform
// data retain the iOS catalog unless the caller explicitly asks for Android.
func (p *Provider) Catalog(ctx context.Context, scope string) (cloud.Catalog, error) {
	if scope != "" && scope != "android" && scope != "ios" {
		return cloud.Catalog{}, fmt.Errorf("%w: invalid Argent platform", cloud.ErrBadRequest)
	}
	bin := p.findCLI()
	if bin == "" {
		return cloud.Catalog{}, cloud.ErrNotInstalled
	}
	var info cliAuthInfo
	if key := p.apiKey(); key != "" {
		st, err := p.ensureDaemonLogin(ctx, key)
		if err != nil {
			return cloud.Catalog{}, err
		}
		info = st.cliAuthInfo
	} else {
		var ok bool
		info, ok = p.checkCLIAuth(ctx, bin)
		if !ok {
			return cloud.Catalog{}, cloud.ErrNotSignedIn
		}
	}
	offered := func(platform string) bool {
		if scope != "" && scope != platform {
			return false
		}
		if info.Platforms == nil {
			return platform == "ios" || scope == "android"
		}
		return slices.Contains(info.Platforms, platform)
	}
	cat := cloud.Catalog{Platforms: make(map[string][]cloud.CatalogModel), Models: []cloud.CatalogModel{}}
	if offered("android") {
		models, err := p.androidModels(ctx)
		if err != nil {
			return cloud.Catalog{}, err
		}
		cat.Platforms["android"] = models
		cat.Models = append(cat.Models, models...)
	}
	if offered("ios") {
		m := cloud.CatalogModel{ID: "any", Model: anyModel, Platform: "ios", Form: "phone", Available: true}
		cat.Platforms["ios"] = []cloud.CatalogModel{m}
		cat.Models = append(cat.Models, m)
	}
	return cat, nil
}

func (p *Provider) androidModels(ctx context.Context) ([]cloud.CatalogModel, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, stderr, err := p.execCLI(ctx, nil, "configs", "--json")
	if err != nil {
		if looksLikeAuthError(stderr, err) {
			return nil, cloud.ErrNotSignedIn
		}
		return nil, fmt.Errorf("%w: %v", cloud.ErrUpstream, cliError("configs", stderr, err, p.apiKey()))
	}
	var doc struct {
		Presets []struct {
			ID   string `json:"id"`
			Form string `json:"form_factor"`
			APIs []int  `json:"api_levels"`
		} `json:"presets"`
	}
	if json.Unmarshal(out, &doc) != nil || doc.Presets == nil {
		return nil, fmt.Errorf("%w: invalid Argent configs", cloud.ErrUpstream)
	}
	var models []cloud.CatalogModel
	for _, preset := range doc.Presets {
		if !presetID.MatchString(preset.ID) {
			continue
		}
		for _, api := range preset.APIs {
			if api <= 0 {
				continue
			}
			version := strconv.Itoa(api)
			models = append(models, cloud.CatalogModel{
				ID: preset.ID + ":" + version, Model: preset.ID, Platform: "android",
				Form: preset.Form, API: api, OSVersion: version, Available: true,
			})
		}
	}
	return models, nil
}
