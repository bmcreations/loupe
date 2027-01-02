package fastpng

import (
	"bytes"
	"image/png"
	"testing"
)

func TestEncodeRGBMatchesDecodedPixels(t *testing.T) {
	const w, h = 73, 119
	const stride = w*3 + 17
	pix := make([]byte, h*stride)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			off := y*stride + x*3
			pix[off+0] = byte((x*7 + y*13) & 0xff)
			pix[off+1] = byte((x*11 + y*5) & 0xff)
			pix[off+2] = byte((x*3 + y*17) & 0xff)
		}
	}

	for _, flipY := range []bool{false, true} {
		raw, err := EncodeRGB(pix, w, h, stride, flipY)
		if err != nil {
			t.Fatalf("EncodeRGB(flipY=%v): %v", flipY, err)
		}
		img, err := png.Decode(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("png.Decode(flipY=%v): %v", flipY, err)
		}
		if img.Bounds().Dx() != w || img.Bounds().Dy() != h {
			t.Fatalf("dims = %v, want %dx%d", img.Bounds(), w, h)
		}
		for y := 0; y < h; y++ {
			sy := y
			if flipY {
				sy = h - 1 - y
			}
			for x := 0; x < w; x++ {
				r, g, b, a := img.At(x, y).RGBA()
				off := sy*stride + x*3
				if uint8(r>>8) != pix[off] || uint8(g>>8) != pix[off+1] || uint8(b>>8) != pix[off+2] || uint8(a>>8) != 255 {
					t.Fatalf("flipY=%v pixel (%d,%d) mismatch", flipY, x, y)
				}
			}
		}
	}
}

func TestEncodeRGBAOpaqueAndTransparent(t *testing.T) {
	const w, h = 41, 67
	const stride = w*4 + 12
	pix := make([]byte, h*stride)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			off := y*stride + x*4
			pix[off+0] = byte((x * 5) & 0xff)
			pix[off+1] = byte((y * 7) & 0xff)
			pix[off+2] = byte((x + y) & 0xff)
			pix[off+3] = 255
		}
	}

	// Opaque -> RGB (colorType 2 at IHDR offset 8+8+9 = 25)
	opaquePNG, err := EncodeRGBA(pix, w, h, stride)
	if err != nil {
		t.Fatalf("EncodeRGBA opaque: %v", err)
	}
	if opaquePNG[25] != 2 {
		t.Errorf("opaque colorType = %d, want 2 (RGB)", opaquePNG[25])
	}
	img, err := png.Decode(bytes.NewReader(opaquePNG))
	if err != nil {
		t.Fatalf("decode opaque: %v", err)
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, b, a := img.At(x, y).RGBA()
			off := y*stride + x*4
			if uint8(r>>8) != pix[off] || uint8(g>>8) != pix[off+1] || uint8(b>>8) != pix[off+2] || uint8(a>>8) != 255 {
				t.Fatalf("opaque pixel (%d,%d) mismatch", x, y)
			}
		}
	}

	// Transparent -> RGBA (colorType 6)
	pix[10*stride+5*4+3] = 128
	alphaPNG, err := EncodeRGBA(pix, w, h, stride)
	if err != nil {
		t.Fatalf("EncodeRGBA alpha: %v", err)
	}
	if alphaPNG[25] != 6 {
		t.Errorf("alpha colorType = %d, want 6 (RGBA)", alphaPNG[25])
	}
	img2, err := png.Decode(bytes.NewReader(alphaPNG))
	if err != nil {
		t.Fatalf("decode alpha: %v", err)
	}
	_, _, _, a := img2.At(5, 10).RGBA()
	if uint8(a>>8) != 128 {
		t.Errorf("alpha at (5,10) = %d, want 128", uint8(a>>8))
	}
}

func TestEncodeSmallEdgeCases(t *testing.T) {
	for _, tc := range [][2]int{{1, 1}, {5, 3}, {17, 7}} {
		pix := make([]byte, tc[0]*tc[1]*4)
		for i := 3; i < len(pix); i += 4 {
			pix[i] = 255
		}
		raw, err := EncodeRGBA(pix, tc[0], tc[1], tc[0]*4)
		if err != nil {
			t.Fatalf("%dx%d: %v", tc[0], tc[1], err)
		}
		img, err := png.Decode(bytes.NewReader(raw))
		if err != nil || img.Bounds().Dx() != tc[0] || img.Bounds().Dy() != tc[1] {
			t.Fatalf("decode %dx%d: err=%v bounds=%v", tc[0], tc[1], err, img.Bounds())
		}
	}
}

func BenchmarkEncodeRGBA1080x2424(b *testing.B) {
	const w, h = 1080, 2424
	pix := make([]byte, w*h*4)
	// Realistic UI-like rows (bands of flat colors + text-like edges).
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			off := (y*w + x) * 4
			if y%120 < 2 {
				pix[off], pix[off+1], pix[off+2] = 220, 220, 224
			} else if x > 48 && x < 400 && y%120 > 40 && y%120 < 68 {
				pix[off], pix[off+1], pix[off+2] = byte((x*3)&0x3f), byte((x*5)&0x3f), byte((x*7)&0x3f)
			} else {
				pix[off], pix[off+1], pix[off+2] = 255, 255, 255
			}
			pix[off+3] = 255
		}
	}
	b.ResetTimer()
	var n int
	for i := 0; i < b.N; i++ {
		out, err := EncodeRGBA(pix, w, h, w*4)
		if err != nil {
			b.Fatal(err)
		}
		n = len(out)
	}
	b.ReportMetric(float64(n)/1024, "KB/png")
}
