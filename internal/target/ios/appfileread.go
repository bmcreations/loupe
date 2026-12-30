package ios

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/usbmux"
)

// Opening a container takes longer than a devicectl copy. Only repeated
// successful GETs pay for one, and never on the caller's path.
type appFileReads struct {
	mu      sync.Mutex
	opening sync.WaitGroup
	stopped bool
	apps    map[string]*appFileRead
}

const appFilePollWindow = 10 * time.Second

type appFileRead struct {
	last, retry time.Time
	cancel      context.CancelFunc // opening
	conn        *usbmux.Container
	idle        *time.Timer // nil while a reader owns conn
}

func (d *Device) copyFromApp(ctx context.Context, bundle, rel, dst string) error {
	if b, ok := d.reads.read(ctx, bundle, rel); ok && saveAppFile(dst, b) == nil {
		return nil
	}
	if err := d.copyFromAppDevicectl(ctx, bundle, rel, dst); err != nil {
		return err
	}
	if ctx.Err() == nil {
		d.reads.success(d.Info().UDID, bundle)
	}
	return nil
}

// devicectl expects a fresh destination, even after a local write failed.
func saveAppFile(dst string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(dst), ".app-file-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), dst)
}

func (k *appFileReads) success(udid, bundle string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.stopped || udid == "" {
		return
	}
	if k.apps == nil {
		k.apps = make(map[string]*appFileRead)
	}
	now := time.Now()
	active := 0
	for id, r := range k.apps {
		if r.conn != nil || r.cancel != nil {
			active++
		} else if now.After(r.retry) && now.Sub(r.last) > appFilePollWindow {
			delete(k.apps, id)
		}
	}
	a := k.apps[bundle]
	if a == nil {
		// Bound the history too, even if each GET names a different app.
		if len(k.apps) < 64 {
			k.apps[bundle] = &appFileRead{last: now}
		}
		return
	}
	a.last = now
	if active >= 4 || a.conn != nil || a.cancel != nil || now.Before(a.retry) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	a.cancel = cancel
	k.opening.Go(func() {
		defer cancel()
		c, err := usbmux.OpenContainer(ctx, udid, bundle)
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.apps[bundle] != a {
			if c != nil {
				c.Close()
			}
			return
		}
		a.cancel = nil
		if err != nil {
			a.retry = time.Now().Add(time.Minute)
			return
		}
		a.conn = c
		k.keep(bundle, a)
	})
}

// keep arms the idle timer with mu held. A reader has to stop it before
// using the socket, so an expired timer always owns the connection.
func (k *appFileReads) keep(bundle string, a *appFileRead) {
	a.idle = time.AfterFunc(30*time.Second, func() {
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.apps[bundle] == a {
			k.drop(bundle)
		}
	})
}

func (k *appFileReads) read(ctx context.Context, bundle, rel string) ([]byte, bool) {
	k.mu.Lock()
	a := k.apps[bundle]
	if a == nil || a.idle == nil || !a.idle.Stop() {
		// A concurrent reader can still use devicectl without queueing.
		k.mu.Unlock()
		return nil, false
	}
	a.idle = nil
	k.mu.Unlock()

	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	b, err := a.conn.ReadFile(readCtx, rel, 4<<20)
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.apps[bundle] != a {
		return nil, false
	}
	if err != nil {
		// A service that accepts the connection but never answers should
		// cost at most one timeout a minute, just like a failed open.
		a.conn = nil
		a.retry = time.Now().Add(time.Minute)
		return nil, false
	}
	k.keep(bundle, a)
	return b, true
}

// drop also revokes an in-flight open or read. Its result can no longer
// match the map entry when it returns. Called with mu held.
func (k *appFileReads) drop(bundle string) {
	if a := k.apps[bundle]; a != nil {
		delete(k.apps, bundle)
		if a.cancel != nil {
			a.cancel()
		}
		if a.idle != nil {
			a.idle.Stop()
		}
		if a.conn != nil {
			a.conn.Close()
		}
	}
}

func (d *Device) forgetContainer(bundle string) {
	d.reads.mu.Lock()
	defer d.reads.mu.Unlock()
	d.reads.drop(bundle)
}

// CloseAppFiles releases the phone's containers when it disappears.
func (d *Device) CloseAppFiles() {
	k := &d.reads
	k.mu.Lock()
	for id := range k.apps {
		k.drop(id)
	}
	k.mu.Unlock()
}

// StopAppFiles also prevents a late devicectl result from opening another
// connection during shutdown.
func (d *Device) StopAppFiles() {
	k := &d.reads
	k.mu.Lock()
	k.stopped = true
	k.mu.Unlock()
	d.CloseAppFiles()
	k.opening.Wait()
}
