package session

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

func TestSizeForBitRate(t *testing.T) {
	const phone = 1206.0 / 2622 // an iPhone 17's framebuffer
	cases := []struct {
		name          string
		bps, max, cur int
		want          int
	}{
		{"full rate keeps the configured size", 8_000_000, 1080, 1080, 1080},
		{"the cut in the scroll trace steps down", 1_600_000, 1080, 1080, 900},
		{"a deeper cut steps further", 1_100_000, 1080, 1080, 720},
		{"the 26 October cut stops at the floor", 775_493, 1080, 1080, 540},
		{"the floor bottoms out at 540", 250_000, 1080, 1080, 540},
		{"a rate that would just fit a larger rung does not step up", 2_000_000, 1080, 720, 720},
		{"a rate with margin steps up", 3_000_000, 1080, 720, 900},
		{"back to full rate returns to the configured size", 8_000_000, 1080, 540, 1080},
		{"a smaller configured size is the top rung", 8_000_000, 720, 720, 720},
		{"no configured size leaves the stream alone", 500_000, 0, 2622, 0},
		{"a current size between rungs steps down to one", 1_200_000, 1080, 1000, 720},
		{"an SPS rounded off a rung stays on it", 2_000_000, 1080, 718, 720},
	}
	// Each row holds with no opened rate and with the default 4 Mbps: at the
	// default size the ladder already picks the top rung at that rate.
	for _, full := range []int{0, 4_000_000} {
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				if got := sizeForBitRate(c.bps, full, c.max, 60, phone, c.cur); got != c.want {
					t.Errorf("sizeForBitRate(%d, opened at %d, max %d, cur %d) = %d, want %d", c.bps, full, c.max, c.cur, got, c.want)
				}
			})
		}
	}
}

// A simulator launched with -maxsize 1440 -bitrate 4000000 encodes at
// 664x1440, where 1440 needs 4.016 Mbps to hold and 6.02 Mbps to step up to.
func TestSizeForBitRateAtTheConfiguredSize(t *testing.T) {
	const aspect = 664.0 / 1440
	cases := []struct {
		name                string
		bps, full, max, cur int
		want                int
	}{
		{"the opened rate holds the opened size", 4_000_000, 4_000_000, 1440, 1440, 1440},
		{"a cut steps down", 2_000_000, 4_000_000, 1440, 1440, 900},
		{"a partial recovery stays down", 3_000_000, 4_000_000, 1440, 900, 900},
		{"the opened rate regains the opened size", 4_000_000, 4_000_000, 1440, 900, 1440},
		{"the opened rate regains it from the floor", 4_000_000, 4_000_000, 1440, 540, 1440},
		{"just under the opened rate does not step up", 3_900_000, 4_000_000, 1440, 1080, 1080},
		{"just under the opened rate steps down", 3_900_000, 4_000_000, 1440, 1440, 1080},
		{"without an opened rate the ladder decides", 4_000_000, 0, 1440, 1440, 1080},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := sizeForBitRate(c.bps, c.full, c.max, 60, aspect, c.cur); got != c.want {
				t.Errorf("sizeForBitRate(%d, opened at %d, max %d, cur %d) = %d, want %d", c.bps, c.full, c.max, c.cur, got, c.want)
			}
		})
	}
}

// At the defaults the ladder decides alone. 810x1080 at 4 Mbps and 60fps holds
// 1080 (3.67 Mbps) but needs 5.51 Mbps to step back up to it, and a square
// 1080 needs 4.9 Mbps just to hold.
func TestSizeForBitRateAtTheDefaultSize(t *testing.T) {
	cases := []struct {
		name   string
		aspect float64
		cur    int
		want   int
	}{
		{"4:3 holds 1080", 0.75, 1080, 1080},
		{"4:3 does not regain 1080 at the opened rate", 0.75, 900, 900},
		{"square steps down at the opened rate", 1, 1080, 900},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := sizeForBitRate(4_000_000, 4_000_000, 1080, 60, c.aspect, c.cur); got != c.want {
				t.Errorf("sizeForBitRate(4M, opened at 4M, max 1080, aspect %.2f, cur %d) = %d, want %d", c.aspect, c.cur, got, c.want)
			}
		})
	}
	// The opened rate changes nothing for a configured size the ladder
	// already has a rung for, at any shape, rate or current size.
	for _, max := range []int{1080, 900, 720} {
		for aspect := 0.3; aspect <= 1; aspect += 0.05 {
			for bps := 500_000; bps <= 8_000_000; bps += 250_000 {
				for _, cur := range []int{1080, 900, 720, 540} {
					if cur > max {
						continue
					}
					with := sizeForBitRate(bps, 4_000_000, max, 60, aspect, cur)
					without := sizeForBitRate(bps, 0, max, 60, aspect, cur)
					if with != without {
						t.Fatalf("max %d, aspect %.2f, %d bps, cur %d: opened at 4M = %d, ladder alone = %d", max, aspect, bps, cur, with, without)
					}
				}
			}
		}
	}
}

// resizeStream is a liveStream that can also change its size in place, as a
// simcap with the resize capability can.
type resizeStream struct {
	*liveStream
	sizes []int
}

func (s *resizeStream) LiveResize() bool { return true }

func (s *resizeStream) SetMaxSize(px int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sizes = append(s.sizes, px)
	return nil
}

// A live cut to a rate too low for the configured size moves the encoder to a
// smaller rung, and recovering moves it back to the configured size, which
// goes out as 0 so simcap returns to its own -maxsize.
func TestALiveCutResizesAndRecoveryRestores(t *testing.T) {
	st := &resizeStream{liveStream: &liveStream{swapStream: newSwapStream(), live: true}}
	tgt := &liveTarget{swapTarget: swapTarget{kind: target.KindSimulator}, stream: st}
	s, err := Open(context.Background(), "resize", tgt, target.Options{MaxFPS: 60, MaxSize: 1080, BitRate: 8_000_000})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.mu.Lock()
	s.init.CodedWidth, s.init.CodedHeight = 496, 1080
	s.mu.Unlock()

	if edge, err := s.resizeForBitRate(1_600_000); err != nil || edge != 900 {
		t.Fatalf("resize at 1.6 Mbps = %d, %v; want 900", edge, err)
	}
	s.mu.Lock()
	s.init.CodedWidth, s.init.CodedHeight = 414, 900
	s.mu.Unlock()
	if edge, err := s.resizeForBitRate(8_000_000); err != nil || edge != 1080 {
		t.Fatalf("resize at 8 Mbps = %d, %v; want 1080", edge, err)
	}
	st.mu.Lock()
	got := append([]int(nil), st.sizes...)
	st.mu.Unlock()
	if len(got) != 2 || got[0] != 900 || got[1] != 0 {
		t.Fatalf("encoder sizes = %v, want [900 0]", got)
	}
}

// A stream that cannot resize is left alone.
func TestAStreamWithoutResizeIsNotResized(t *testing.T) {
	st := &liveStream{swapStream: newSwapStream(), live: true}
	s, _ := openLive(t, target.KindSimulator, st)
	s.mu.Lock()
	s.init.CodedWidth, s.init.CodedHeight = 496, 1080
	s.mu.Unlock()
	if edge, err := s.resizeForBitRate(500_000); err != nil || edge != 0 {
		t.Fatalf("resize = %d, %v; want 0 for a stream without LiveResizer", edge, err)
	}
}

// A recording ends on a size change, so the size holds while one runs.
func TestARecordingHoldsTheSize(t *testing.T) {
	st := &resizeStream{liveStream: &liveStream{swapStream: newSwapStream(), live: true}}
	tgt := &liveTarget{swapTarget: swapTarget{kind: target.KindSimulator}, stream: st}
	s, err := Open(context.Background(), "resize", tgt, target.Options{MaxFPS: 60, MaxSize: 1080, BitRate: 8_000_000})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.mu.Lock()
	s.init.CodedWidth, s.init.CodedHeight = 496, 1080
	s.mu.Unlock()
	s.AddTap(8)
	if edge, err := s.resizeForBitRate(500_000); err != nil || edge != 0 {
		t.Fatalf("resize while recording = %d, %v; want 0", edge, err)
	}
}

// A simulator opened at its native size steps down from it on a cut, and
// returns to it, sent as 0, once the rate is back to the one it opened with.
func TestANativeSizeStepsDownAndBack(t *testing.T) {
	st := &resizeStream{liveStream: &liveStream{swapStream: newSwapStream(), live: true}}
	tgt := &liveTarget{swapTarget: swapTarget{kind: target.KindSimulator}, stream: st}
	s, err := Open(context.Background(), "resize", tgt, target.Options{MaxFPS: 60, BitRate: 8_000_000})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.mu.Lock()
	s.init.CodedWidth, s.init.CodedHeight = 1206, 2622
	s.mu.Unlock()

	if edge, err := s.resizeForBitRate(1_600_000); err != nil || edge != 900 {
		t.Fatalf("resize at 1.6 Mbps = %d, %v; want 900", edge, err)
	}
	s.mu.Lock()
	s.init.CodedWidth, s.init.CodedHeight = 414, 900
	s.mu.Unlock()
	if edge, err := s.resizeForBitRate(5_500_000); err != nil || edge != 1080 {
		t.Fatalf("resize at 5.5 Mbps = %d, %v; want 1080", edge, err)
	}
	s.mu.Lock()
	s.init.CodedWidth, s.init.CodedHeight = 496, 1080
	s.mu.Unlock()
	if edge, err := s.resizeForBitRate(8_000_000); err != nil || edge != 2622 {
		t.Fatalf("resize at 8 Mbps = %d, %v; want the native 2622", edge, err)
	}
	st.mu.Lock()
	got := append([]int(nil), st.sizes...)
	st.mu.Unlock()
	if len(got) != 3 || got[0] != 900 || got[1] != 1080 || got[2] != 0 {
		t.Fatalf("encoder sizes = %v, want [900 1080 0]", got)
	}
}

// A simulator launched with -maxsize 1440 at 4 Mbps is 664x1440, and 1440
// needs 4.016 Mbps at the ladder's 0.07 bits a pixel. The size it opened at
// holds at the rate it opened at, and comes back when the rate does, after a
// cut stepped it down: the ladder alone would leave it at 1080 for good.
func TestAConfiguredSizeHoldsAndReturnsAtTheOpenedRate(t *testing.T) {
	st := &resizeStream{liveStream: &liveStream{swapStream: newSwapStream(), live: true}}
	tgt := &liveTarget{swapTarget: swapTarget{kind: target.KindSimulator}, stream: st}
	s, err := Open(context.Background(), "resize", tgt, target.Options{MaxFPS: 60, MaxSize: 1440, BitRate: 4_000_000})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	coded := func(w, h int) {
		s.mu.Lock()
		s.init.CodedWidth, s.init.CodedHeight = w, h
		s.mu.Unlock()
	}
	coded(664, 1440)

	steps := []struct {
		bps, want int
		w, h      int // the SPS the encoder sends after the step
	}{
		{4_000_000, 1440, 664, 1440},
		{2_000_000, 900, 414, 900},
		{3_000_000, 900, 414, 900},
		{4_000_000, 1440, 664, 1440},
	}
	for _, step := range steps {
		if edge, err := s.resizeForBitRate(step.bps); err != nil || edge != step.want {
			t.Fatalf("resize at %d bps = %d, %v; want %d", step.bps, edge, err, step.want)
		}
		coded(step.w, step.h)
	}
	st.mu.Lock()
	got := append([]int(nil), st.sizes...)
	st.mu.Unlock()
	want := []int{0, 900, 900, 0}
	if len(got) != len(want) {
		t.Fatalf("encoder sizes = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("encoder sizes = %v, want %v", got, want)
		}
	}
}

// The run that stalled: -maxsize 1440 at 4 Mbps, cut to 348,486 bps and
// 248x544, then a clean link. The climb must reach 4 Mbps, and with it 1440,
// in six steps. It stopped at 3,969,468 and 1080 when the last 0.8% was
// rejected as too small to be worth a change.
func TestRecoveryFromACutRegainsTheConfiguredSize(t *testing.T) {
	const configured = 4_000_000
	st := &resizeStream{liveStream: &liveStream{swapStream: newSwapStream(), live: true}}
	tgt := &liveTarget{swapTarget: swapTarget{kind: target.KindSimulator}, stream: st}
	s, err := Open(context.Background(), "resize", tgt, target.Options{MaxFPS: 60, MaxSize: 1440, BitRate: configured})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	coded := func(edge int) {
		s.mu.Lock()
		s.init.CodedWidth, s.init.CodedHeight = edge*664/1440&^1, edge
		s.mu.Unlock()
	}
	coded(544)

	a := NewLiveBitrateAdapter(configured)
	a.current = 348_486
	var rates, edges []int
	now := time.Now()
	for i := 0; i < 600 && a.Current() < configured; i++ {
		now = now.Add(time.Second)
		bps, _ := a.Observe(now, cleanSample)
		if bps == 0 {
			continue
		}
		edge, err := s.resizeForBitRate(bps)
		if err != nil {
			t.Fatalf("resize at %d bps: %v", bps, err)
		}
		rates, edges = append(rates, bps), append(edges, edge)
		coded(edge)
	}
	wantRates := []int{522_729, 784_093, 1_176_139, 1_764_208, 2_646_312, configured}
	if fmt.Sprint(rates) != fmt.Sprint(wantRates) {
		t.Fatalf("recovery went %v (edges %v), want %v", rates, edges, wantRates)
	}
	if last := edges[len(edges)-1]; last != 1440 {
		t.Fatalf("recovery ended at edge %d (edges %v), want 1440", last, edges)
	}
	st.mu.Lock()
	sizes := append([]int(nil), st.sizes...)
	st.mu.Unlock()
	if len(sizes) == 0 || sizes[len(sizes)-1] != 0 {
		t.Fatalf("encoder sizes = %v, want the last to restore the configured size (0)", sizes)
	}
}
