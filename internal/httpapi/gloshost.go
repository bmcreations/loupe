package httpapi

import (
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target/android/apksim"
)

// GlosHost lists aglose apksim (https://apksim.dev) rows: one per .apk in
// Dir, while the setting is on and the apksim binary exists. It is separate
// from APKSimHost, which drives Google's droidsim through the android CLI.
type GlosHost struct {
	// Dir is where the APKs are. A missing Dir lists nothing.
	Dir string
	// Bin is the apksim binary, "" to look one up.
	Bin string

	mu      sync.Mutex
	on      bool
	targets map[string]*apksim.GlosTarget
}

// NewGlosHost returns a host with the setting off.
func NewGlosHost(dir string) *GlosHost {
	return &GlosHost{Dir: dir, targets: map[string]*apksim.GlosTarget{}}
}

// glosBinary finds the apksim binary: PATH first, then Homebrew's prefixes.
func glosBinary() string {
	if p, err := exec.LookPath("apksim"); err == nil {
		return p
	}
	for _, p := range []string{"/opt/homebrew/bin/apksim", "/usr/local/bin/apksim"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// SetGlosHost enables the aglose apksim rows. Call SetGlos after to apply
// the setting.
func (s *Server) SetGlosHost(h *GlosHost) {
	s.glos = h
	s.mgr.SetGlosRescan(func(string) bool { return s.syncGlos() })
}

// SetGlos applies the setting. Off unlists every row, ends their instances
// and returns; on lists the APKs. Anything but a change does nothing.
func (s *Server) SetGlos(on bool) {
	h := s.glos
	if h == nil {
		return
	}
	h.mu.Lock()
	was := h.on
	h.on = on
	h.mu.Unlock()
	switch {
	case on && !was:
		s.syncGlos()
	case !on && was:
		s.unlistGlos(h)
	}
}

// StopGlos ends every running instance, for loupe's own exit.
func (s *Server) StopGlos() {
	if h := s.glos; h != nil {
		h.mu.Lock()
		ts := make([]*apksim.GlosTarget, 0, len(h.targets))
		for _, t := range h.targets {
			ts = append(ts, t)
		}
		h.mu.Unlock()
		for _, t := range ts {
			_ = t.Stop(context.Background())
		}
	}
}

func (s *Server) unlistGlos(h *GlosHost) {
	h.mu.Lock()
	ts := h.targets
	h.targets = map[string]*apksim.GlosTarget{}
	h.mu.Unlock()
	for id, t := range ts {
		s.mgr.UnregisterAs(id, "removed")
		_ = t.Stop(context.Background())
	}
}

// syncGlos registers a row per APK not yet listed and reports whether it
// added one. It does nothing while the setting is off or apksim is missing.
func (s *Server) syncGlos() bool {
	h := s.glos
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.on {
		return false
	}
	bin := h.Bin
	if bin == "" {
		bin = glosBinary()
	}
	if bin == "" {
		return false
	}
	ents, err := os.ReadDir(h.Dir)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("apksim: list %s: %v", h.Dir, err)
		}
		return false
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].Name() < ents[j].Name() })
	now := time.Now()
	added := false
	for _, e := range ents {
		name, ok := strings.CutSuffix(e.Name(), ".apk")
		if !ok || e.IsDir() || apksim.ValidName(name) != nil {
			continue
		}
		id := apksim.GlosPrefix + name
		if _, have := h.targets[id]; have {
			continue
		}
		t := apksim.NewGlosTarget(name, filepath.Join(h.Dir, e.Name()), bin, s.aapt2)
		h.targets[id] = t
		if s.mgr.RegisterScanned(t, now) {
			added = true
		}
	}
	return added
}
