package ios

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const (
	noContainer = "ERROR: ContainerLookupErrorDomain error -1."
	noPhone     = "ERROR: This device is not currently reachable. (com.apple.dt.CoreDeviceError error 1011)"
)

func stubAppCopy(t *testing.T, copy func(context.Context) string) {
	old := devicectl
	t.Cleanup(func() { devicectl = old })
	devicectl = func(ctx context.Context, _ []string, _ ...string) ([]byte, error) {
		if msg := copy(ctx); msg != "" {
			return []byte(msg), errors.New("exit status 1")
		}
		return nil, nil
	}
}

func TestAppFileBackoff(t *testing.T) {
	for _, tc := range []struct{ msg, second string }{
		{noContainer, "com.a"}, {noPhone, "com.b"},
	} {
		t.Run(tc.second, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				msg := tc.msg
				stubAppCopy(t, func(context.Context) string { calls++; return msg })
				d := NewDevice(DeviceInfo{UDID: "one"})
				first := d.GetAppFile(t.Context(), "com.a", "x", "dst")
				msg = "" // the phone returned or the app was installed outside loupe
				time.Sleep(5*time.Second - time.Nanosecond)
				again := d.GetAppFile(t.Context(), tc.second, "y", "dst")
				if first == nil || again == nil || first.Error() != again.Error() || calls != 1 {
					t.Fatalf("first %v, again %v, calls %d", first, again, calls)
				}
				time.Sleep(time.Nanosecond)
				if err := d.GetAppFile(t.Context(), tc.second, "y", "dst"); err != nil || calls != 2 {
					t.Fatalf("after expiry: %v, calls %d", err, calls)
				}
			})
		})
	}
}

func TestAppFileRetry(t *testing.T) {
	for _, msg := range []string{"ERROR: Failed to retrieve the file node", "ERROR: The device disconnected", "ERROR: An unknown error occurred", ""} {
		t.Run(msg, func(t *testing.T) {
			calls := 0
			stubAppCopy(t, func(context.Context) string { calls++; return msg })
			d := NewDevice(DeviceInfo{})
			for range 2 {
				d.GetAppFile(t.Context(), "com.a", "x", "dst")
			}
			if calls != 2 {
				t.Fatalf("calls %d", calls)
			}
		})
	}
}

func TestAppFileInterrupted(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			calls := 0
			stubAppCopy(t, func(ctx context.Context) string {
				calls++
				if calls == 1 {
					if !timeout {
						cancel()
					}
					<-ctx.Done()
					return noPhone
				}
				return ""
			})
			d := NewDevice(DeviceInfo{})
			d.GetAppFile(ctx, "com.a", "x", "dst")
			if err := d.GetAppFile(t.Context(), "com.a", "x", "dst"); err != nil || calls != 2 {
				t.Fatalf("timeout %t: %v, calls %d", timeout, err, calls)
			}
		})
	}
}

func TestAppFileClears(t *testing.T) {
	src := filepath.Join(t.TempDir(), "src")
	if err := os.WriteFile(src, nil, 0600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		d := NewDevice(DeviceInfo{})
		msg := noContainer
		calls := 0
		stubAppCopy(t, func(context.Context) string { calls++; return msg })
		get := func(bundle string) error { return d.GetAppFile(t.Context(), bundle, "x", "dst") }
		get("com.a")
		msg = ""
		if err := get("com.b"); err != nil {
			t.Fatal(err)
		}
		if err := get("com.a"); err != nil || calls != 3 {
			t.Fatalf("other bundle: %v, calls %d", err, calls)
		}
		msg = noPhone
		get("com.a")
		msg = ""
		if err := d.PutAppFile(t.Context(), "com.a", "x", src); err != nil {
			t.Fatal(err)
		}
		if err := get("com.a"); err != nil || calls != 6 {
			t.Fatalf("PUT: %v, calls %d", err, calls)
		}
		msg = noContainer
		get("com.a")
		d.noteInstall("com.a", "team")
		msg = ""
		if err := get("com.a"); err != nil || calls != 8 {
			t.Fatalf("install: %v, calls %d", err, calls)
		}
	})
}

func TestAppFileInstallOvertakesCopy(t *testing.T) {
	started, finish := make(chan struct{}, 2), make(chan struct{})
	var copies atomic.Int32
	stubAppCopy(t, func(context.Context) string {
		if copies.Add(1) <= 2 {
			started <- struct{}{}
			<-finish
			return noContainer
		}
		return ""
	})
	d := NewDevice(DeviceInfo{})
	get := func() error { return d.GetAppFile(t.Context(), "com.a", "x", "dst") }
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { get() })
	}
	<-started
	<-started
	d.noteInstall("com.a", "team")
	close(finish)
	wg.Wait()
	if err := get(); err != nil {
		t.Fatal(err)
	}
}

func TestAppFileBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stubAppCopy(t, func(context.Context) string { return noContainer })
		var phones []*Device
		for i := range 100 {
			d := NewDevice(DeviceInfo{UDID: strconv.Itoa(i)})
			phones = append(phones, d)
			for j := range 2 * maxAppFileFailures {
				err := d.GetAppFile(t.Context(), "com.app"+strconv.Itoa(j), "x", "dst")
				if _, cached := errors.AsType[CachedAppFileError](err); cached || err == nil {
					t.Fatalf("first read = %v", err)
				}
			}
			d.mu.Lock()
			n := len(d.appFileFailures)
			d.mu.Unlock()
			if n != maxAppFileFailures {
				t.Fatalf("entries = %d", n)
			}
		}
		time.Sleep(appFileFailureTTL)
		synctest.Wait()
		for _, d := range phones {
			d.mu.Lock()
			retained := d.appFileFailures != nil
			d.mu.Unlock()
			if retained {
				t.Fatal("idle phone kept failures")
			}
		}
	})
}
