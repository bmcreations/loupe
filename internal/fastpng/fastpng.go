// Package fastpng encodes raw pixel buffers into standard PNG files in
// parallel using level-1 raw DEFLATE bands joined with adler32_combine.
//
// Go's standard image/png uses a single goroutine and adaptive row filtering
// with default zlib compression (~40-90ms for a phone framebuffer). Splitting
// scanlines into up to 8 bands with Filter None and flate.BestSpeed produces
// valid, spec-compliant PNGs in ~5-10ms on Apple Silicon with zero CGO.
package fastpng

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"hash/adler32"
	"hash/crc32"
	"runtime"
	"sync"
)

const (
	MaxDim    = 8192
	MaxPixels = 16 * 1024 * 1024
)

var pngSig = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

type encodedBand struct {
	data   []byte
	rawLen int
	adler  uint32
	err    error
}

// EncodeRGB encodes a 24-bit RGB buffer (3 bytes/pixel) into an sRGB PNG.
// If flipY is true, rows are read from bottom to top (as Android emulator's
// gRPC getScreenshot may deliver OpenGL buffers).
func EncodeRGB(pix []byte, width, height, stride int, flipY bool) ([]byte, error) {
	if err := checkDims(width, height, stride, 3, len(pix)); err != nil {
		return nil, err
	}
	return encodeBands(width, height, 2 /* RGB */, 3, func(first, end int, dst []byte) {
		rowBytes := width * 3
		off := 0
		for y := first; y < end; y++ {
			dst[off] = 0 // PNG filter None
			off++
			sy := y
			if flipY {
				sy = height - 1 - y
			}
			src := sy * stride
			copy(dst[off:off+rowBytes], pix[src:src+rowBytes])
			off += rowBytes
		}
	})
}

// EncodeRGBA encodes a 32-bit RGBA buffer (4 bytes/pixel) into a PNG.
// When every pixel is opaque (alpha == 255), it writes a 24-bit RGB PNG
// (25% less data to deflate); otherwise it preserves alpha as 32-bit RGBA.
func EncodeRGBA(pix []byte, width, height, stride int) ([]byte, error) {
	if err := checkDims(width, height, stride, 4, len(pix)); err != nil {
		return nil, err
	}
	if isOpaqueRGBA(pix, width, height, stride) {
		return encodeBands(width, height, 2 /* RGB */, 3, func(first, end int, dst []byte) {
			off := 0
			for y := first; y < end; y++ {
				dst[off] = 0
				off++
				s := pix[y*stride : y*stride+width*4]
				for i := 0; i < len(s); i += 4 {
					dst[off] = s[i]
					dst[off+1] = s[i+1]
					dst[off+2] = s[i+2]
					off += 3
				}
			}
		})
	}
	return encodeBands(width, height, 6 /* RGBA */, 4, func(first, end int, dst []byte) {
		rowBytes := width * 4
		off := 0
		for y := first; y < end; y++ {
			dst[off] = 0
			off++
			src := y * stride
			copy(dst[off:off+rowBytes], pix[src:src+rowBytes])
			off += rowBytes
		}
	})
}

func isOpaqueRGBA(pix []byte, width, height, stride int) bool {
	for y := 0; y < height; y++ {
		row := pix[y*stride : y*stride+width*4]
		for i := 3; i < len(row); i += 4 {
			if row[i] != 255 {
				return false
			}
		}
	}
	return true
}

func checkDims(width, height, stride, bpp, bufLen int) error {
	if width <= 0 || height <= 0 || width > MaxDim || height > MaxDim || width*height > MaxPixels {
		return errors.New("fastpng: unsupported image dimensions")
	}
	if stride < width*bpp {
		return errors.New("fastpng: stride smaller than row")
	}
	if bufLen < (height-1)*stride+width*bpp {
		return errors.New("fastpng: pixel buffer truncated")
	}
	return nil
}

func encodeBands(width, height int, colorType byte, bpp int, fill func(first, end int, dst []byte)) ([]byte, error) {
	bands := min(height, min(max(runtime.GOMAXPROCS(0), 1), 8))
	out := make([]encodedBand, bands)

	runBand := func(i int) {
		first := height * i / bands
		end := height * (i + 1) / bands
		rawLen := (end - first) * (width*bpp + 1)
		raw := make([]byte, rawLen)
		fill(first, end, raw)

		var buf bytes.Buffer
		// Pre-size modestly to avoid repeated growth for typical UI screenshots.
		buf.Grow(rawLen/4 + 64)
		w, err := flate.NewWriter(&buf, flate.BestSpeed)
		if err != nil {
			out[i].err = err
			return
		}
		if _, err := w.Write(raw); err != nil {
			out[i].err = err
			return
		}
		if i+1 == bands {
			err = w.Close()
		} else {
			err = w.Flush()
		}
		if err != nil {
			out[i].err = err
			return
		}
		out[i] = encodedBand{
			data:   buf.Bytes(),
			rawLen: rawLen,
			adler:  adler32.Checksum(raw),
		}
	}

	if bands == 1 {
		runBand(0)
	} else {
		var wg sync.WaitGroup
		wg.Add(bands)
		for i := 0; i < bands; i++ {
			go func(idx int) {
				defer wg.Done()
				runBand(idx)
			}(i)
		}
		wg.Wait()
	}

	idatBodyLen := 2 + 4 // zlib header + adler32 trailer
	combinedAdler := uint32(1)
	for _, b := range out {
		if b.err != nil {
			return nil, b.err
		}
		idatBodyLen += len(b.data)
		combinedAdler = adler32Combine(combinedAdler, b.adler, b.rawLen)
	}

	// Exact size: 8 sig + 25 IHDR + 13 sRGB + (12 + idatBodyLen) IDAT + 12 IEND
	png := make([]byte, 0, 8+25+13+12+idatBodyLen+12)
	png = append(png, pngSig...)

	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], uint32(width))
	binary.BigEndian.PutUint32(ihdr[4:8], uint32(height))
	ihdr[8] = 8
	ihdr[9] = colorType
	png = appendChunk(png, "IHDR", ihdr[:])
	png = appendChunk(png, "sRGB", []byte{0})

	// IDAT chunk with incremental CRC32 directly over bands.
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(idatBodyLen))
	png = append(png, lenBuf[:]...)
	png = append(png, "IDAT"...)

	crc := crc32.NewIEEE()
	_, _ = crc.Write([]byte("IDAT"))

	zlibHdr := []byte{0x78, 0x01}
	png = append(png, zlibHdr...)
	_, _ = crc.Write(zlibHdr)

	for _, b := range out {
		png = append(png, b.data...)
		_, _ = crc.Write(b.data)
	}

	var adlerBuf [4]byte
	binary.BigEndian.PutUint32(adlerBuf[:], combinedAdler)
	png = append(png, adlerBuf[:]...)
	_, _ = crc.Write(adlerBuf[:])

	var crcBuf [4]byte
	binary.BigEndian.PutUint32(crcBuf[:], crc.Sum32())
	png = append(png, crcBuf[:]...)

	png = appendChunk(png, "IEND", nil)
	return png, nil
}

func appendChunk(dst []byte, typ string, payload []byte) []byte {
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], uint32(len(payload)))
	dst = append(dst, buf[:]...)
	dst = append(dst, typ...)
	dst = append(dst, payload...)
	crc := crc32.NewIEEE()
	_, _ = crc.Write([]byte(typ))
	_, _ = crc.Write(payload)
	binary.BigEndian.PutUint32(buf[:], crc.Sum32())
	return append(dst, buf[:]...)
}

// adler32Combine combines two Adler-32 checksums (identical to zlib's
// adler32_combine): given adler1 = adler32(A) and adler2 = adler32(B) where
// len2 = len(B), returns adler32(A || B).
func adler32Combine(adler1, adler2 uint32, len2 int) uint32 {
	const base = 65521
	rem := uint32(uint64(len2) % base)
	sum1 := adler1 & 0xffff
	sum2 := (rem * sum1) % base
	sum1 += (adler2 & 0xffff) + base - 1
	sum2 += ((adler1 >> 16) & 0xffff) + ((adler2 >> 16) & 0xffff) + base - rem
	if sum1 >= base {
		sum1 -= base
	}
	if sum1 >= base {
		sum1 -= base
	}
	if sum2 >= (base << 1) {
		sum2 -= base << 1
	}
	if sum2 >= base {
		sum2 -= base
	}
	return sum1 | (sum2 << 16)
}
