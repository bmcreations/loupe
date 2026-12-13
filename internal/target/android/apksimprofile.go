package android

import (
	"log"
	"os"
	"path/filepath"
)

// ApksimProfile is one screen profile an apksim simulator can be created with.
// The table is built in because the picker has to work before the engine pack
// is on disk: the pack downloads on the first boot.
type ApksimProfile struct {
	ID    string
	Label string
	// Group is the profile file's own `group`.
	Group  string
	Width  int
	Height int
	DPI    int
	// Form is the device row's `form`: phone, foldable, tablet, tv or wear.
	Form string
}

// The OS every pack profile declares (API level 37).
const (
	ApksimAPILevel  = 37
	ApksimOSVersion = "17"
)

// apksimProfiles is the approved list, in picker order. The pack's `auto`
// profile (1408x792) is not on it.
var apksimProfiles = []ApksimProfile{
	{ID: "phone", Label: "Phone", Group: "phone", Width: 1080, Height: 2400, DPI: 420, Form: "phone"},
	{ID: "phone-small", Label: "Small Phone", Group: "phone", Width: 720, Height: 1280, DPI: 320, Form: "phone"},
	{ID: "foldable", Label: "Foldable", Group: "foldable", Width: 2208, Height: 1840, DPI: 420, Form: "foldable"},
	{ID: "tablet", Label: "Tablet", Group: "tablet", Width: 2560, Height: 1600, DPI: 320, Form: "tablet"},
	{ID: "tv", Label: "TV", Group: "tv", Width: 1920, Height: 1080, DPI: 320, Form: "tv"},
	{ID: "wear", Label: "Wear", Group: "wear", Width: 454, Height: 454, DPI: 320, Form: "wear"},
}

// ApksimProfiles returns the six offered profiles, in picker order.
func ApksimProfiles() []ApksimProfile {
	return append([]ApksimProfile(nil), apksimProfiles...)
}

// ApksimProfileByID returns the built-in profile with id.
func ApksimProfileByID(id string) (ApksimProfile, bool) {
	for _, p := range apksimProfiles {
		if p.ID == id {
			return p, true
		}
	}
	return ApksimProfile{}, false
}

// ApksimPackDir is the engine pack for a CLI version under packsDir,
// <packs>/<version>/apksim, or "" when it is not installed. It is also the key
// the video checks cache their result under.
func ApksimPackDir(packsDir, cliVersion string) string {
	if packsDir == "" || cliVersion == "" || cliVersion != filepath.Base(cliVersion) || cliVersion == "." || cliVersion == ".." {
		return ""
	}
	dir := filepath.Join(packsDir, cliVersion, "apksim")
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return ""
	}
	return dir
}

// apksimProfileFile is where an installed pack keeps profile id's file.
func apksimProfileFile(packDir, id string) string {
	return filepath.Join(packDir, "lib", "apksim", "config", "profiles", id+".json")
}

// ApksimOfferedProfiles is the built-in list less any id the installed pack
// has no profile file for, each dropped one logged. With packDir "" (no pack
// yet) it is the whole list.
func ApksimOfferedProfiles(packDir string) []ApksimProfile {
	if packDir == "" {
		return ApksimProfiles()
	}
	var out []ApksimProfile
	for _, p := range apksimProfiles {
		if _, err := os.Stat(apksimProfileFile(packDir, p.ID)); err != nil {
			log.Printf("apksim: pack %s has no profile %q; not offering it", packDir, p.ID)
			continue
		}
		out = append(out, p)
	}
	return out
}
