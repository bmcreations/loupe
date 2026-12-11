package ios

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

// The profile and capabilities of iPhone 17 on Xcode 27, trimmed to the keys
// read, in the shape plutil -convert json prints them.
const (
	iPhone17Profile = `{"chromeIdentifier":"com.apple.dt.devicekit.chrome.phone11",
		"framebufferMask":"4E5532ED-1470-47D1-BDF4-7AA90C26957A"}`
	iPhone17Caps = `{"capabilities":{
		"ScreenDimensionsCapability":{"main-screen-scale":3,"main-screen-width":1206,"main-screen-height":2622},
		"displays":[{"cornerRadiusUL":62,"cornerRadiusUR":62,"cornerRadiusLL":62,"cornerRadiusLR":62}]}}`
)

func fakeDeviceKit(t *testing.T) string {
	t.Helper()
	return fakeDeviceKitWith(t, "phone11", `{"images":{"composite":"PhoneComposite"}}`)
}

// fakeDeviceKitWith is a DeviceKit directory holding one chrome.
func fakeDeviceKitWith(t *testing.T, chrome, chromeJSON string) string {
	t.Helper()
	kit := t.TempDir()
	res := filepath.Join(kit, "Chrome", chrome+".devicechrome", "Contents", "Resources")
	if err := os.MkdirAll(res, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(res, "chrome.json"), []byte(chromeJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	return kit
}

func TestParseSimChromeResolvesTheChromeAndMask(t *testing.T) {
	kit := fakeDeviceKit(t)
	ch, err := parseSimChrome([]byte(iPhone17Profile), []byte(iPhone17Caps), kit, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := simChrome{
		composite: filepath.Join(kit, "Chrome", "phone11.devicechrome", "Contents", "Resources", "PhoneComposite.pdf"),
		mask:      filepath.Join(kit, "FramebufferMasks", "4E5532ED-1470-47D1-BDF4-7AA90C26957A.pdf"),
		scale:     3, screenW: 1206, screenH: 2622, radius: 62,
	}
	if ch != want {
		t.Fatalf("got %+v\nwant %+v", ch, want)
	}
}

// iPhone 17e on Xcode 27 gives its corner radius in fractional points.
const iPhone17eCaps = `{"capabilities":{
	"ScreenDimensionsCapability":{"main-screen-scale":3,"main-screen-width":1170,"main-screen-height":2532},
	"displays":[{"cornerRadiusUL":47.33333206176758,"width":1170,"height":2532,"scale":3}]}}`

func TestParseSimChromeReadsAFractionalCornerRadius(t *testing.T) {
	kit := fakeDeviceKit(t)
	ch, err := parseSimChrome([]byte(iPhone17Profile), []byte(iPhone17eCaps), kit, 0)
	if err != nil {
		t.Fatal(err)
	}
	f, err := simFrameGeometry(436, 908, ch)
	if err != nil {
		t.Fatal(err)
	}
	// 47.33 points at 3x is 142 pixels; rounding the points first gives 141.
	if f.CornerRadius != 142 {
		t.Fatalf("corner radius %d px, want 142", f.CornerRadius)
	}
}

func TestParseSimChromeFallsBackToBorderMinusRimWithoutDisplays(t *testing.T) {
	// Xcode 26 device types omit capabilities.displays; full-screen phones
	// derive inner screen corner radius from simpleOutsideBorder - max(rim).
	capsNoDisplays := `{"capabilities":{"ScreenDimensionsCapability":{"main-screen-scale":3,"main-screen-width":1206,"main-screen-height":2622}}}`
	phone11 := `{"images":{"composite":"PhoneComposite","sizing":{"leftWidth":18,"rightWidth":18,"topHeight":18,"bottomHeight":18}},
		"paths":{"simpleOutsideBorder":{"cornerRadiusX":80,"cornerRadiusY":80}}}`
	kit := fakeDeviceKitWith(t, "phone11", phone11)
	ch, err := parseSimChrome([]byte(iPhone17Profile), []byte(capsNoDisplays), kit, 0)
	if err != nil {
		t.Fatal(err)
	}
	f, err := simFrameGeometry(436, 908, ch)
	if err != nil {
		t.Fatal(err)
	}
	if f.CornerRadius != 186 {
		t.Fatalf("iPhone 17 fallback corner radius = %d px, want 186", f.CornerRadius)
	}

	// Home-button devices have a chin/forehead larger than border radius, so
	// their square display keeps cornerRadius == 0.
	phoneSE := `{"images":{"composite":"PhoneComposite","sizing":{"leftWidth":28,"rightWidth":28,"topHeight":111,"bottomHeight":111}},
		"paths":{"simpleOutsideBorder":{"cornerRadiusX":61,"cornerRadiusY":61}}}`
	kitSE := fakeDeviceKitWith(t, "phone11", phoneSE)
	chSE, err := parseSimChrome([]byte(iPhone17Profile), []byte(capsNoDisplays), kitSE, 0)
	if err != nil {
		t.Fatal(err)
	}
	if chSE.radius != 0 {
		t.Fatalf("home-button fallback radius = %v, want 0", chSE.radius)
	}
}

// iPhone 17e's profile on Xcode 27, and its phone13 chrome.json trimmed to
// the images and the outer border: no composite, only the pieces.
const (
	iPhone17eProfile = `{"chromeIdentifier":"com.apple.dt.devicekit.chrome.phone13",
		"framebufferMask":"9A0C207C-B633-46E3-ACF9-D32963533173"}`
	phone13Chrome = `{"identifier":"com.apple.dt.devicekit.chrome.phone13",
		"images":{"topLeft":"Phone TL","top":"PhoneTop","topRight":"Phone TR","right":"PhoneRight",
			"bottomRight":"Phone BR","bottom":"PhoneBase","bottomLeft":"Phone BL","left":"PhoneLeft",
			"screen":"Screen",
			"sizing":{"leftWidth":22,"rightWidth":22,"topHeight":22,"bottomHeight":22},
			"padding":{"width":9,"height":0},"devicePadding":{"top":0,"left":9,"bottom":0,"right":9}},
		"paths":{"simpleOutsideBorder":{"cornerRadiusX":68,"cornerRadiusY":68}}}`
)

func TestParseSimChromeReadsAChromeInPieces(t *testing.T) {
	kit := fakeDeviceKitWith(t, "phone13", phone13Chrome)
	ch, err := parseSimChrome([]byte(iPhone17eProfile), []byte(iPhone17eCaps), kit, 0)
	if err != nil {
		t.Fatal(err)
	}
	res := filepath.Join(kit, "Chrome", "phone13.devicechrome", "Contents", "Resources")
	pdf := func(name string) string { return filepath.Join(res, name+".pdf") }
	want := simChrome{
		pieces: simPieces{
			pieceTopLeft: pdf("Phone TL"), pieceTop: pdf("PhoneTop"), pieceTopRight: pdf("Phone TR"),
			pieceRight: pdf("PhoneRight"), pieceBottomRight: pdf("Phone BR"), pieceBottom: pdf("PhoneBase"),
			pieceBottomLeft: pdf("Phone BL"), pieceLeft: pdf("PhoneLeft"), pieceScreen: pdf("Screen"),
		},
		mask:  filepath.Join(kit, "FramebufferMasks", "9A0C207C-B633-46E3-ACF9-D32963533173.pdf"),
		scale: 3, screenW: 1170, screenH: 2532, radius: 47.33333206176758,
		rim: [4]int{22, 22, 22, 22}, corner: 68,
	}
	if ch != want {
		t.Fatalf("got %+v\nwant %+v", ch, want)
	}
	// With no composite the frame is the screen plus the 22 pt rim.
	f, err := simFrameGeometry(0, 0, ch)
	if err != nil {
		t.Fatal(err)
	}
	if f.Width != 1302 || f.Height != 2664 || f.CornerRadius != 142 ||
		f.Display != (target.FrameRect{X: 66, Y: 66, Width: 1170, Height: 2532}) {
		t.Errorf("frame %+v", f)
	}
	ch.rim = [4]int{}
	if _, err := simFrameGeometry(0, 0, ch); err == nil {
		t.Error("a chrome in pieces with no sizing accepted")
	}
}

// phone11 names its pieces as well as a composite, with a sizing a point
// wider than the composite's bezel. The composite is what it draws.
func TestParseSimChromePrefersTheComposite(t *testing.T) {
	kit := fakeDeviceKitWith(t, "phone11", `{"images":{"composite":"PhoneComposite",
		"topLeft":"Phone TL","top":"Phone Top","topRight":"Phone TR","right":"Phone Right",
		"bottomRight":"Phone BR","bottom":"Phone Base","bottomLeft":"Phone BL","left":"Phone Left",
		"screen":"Screen","sizing":{"leftWidth":18,"rightWidth":18,"topHeight":18,"bottomHeight":18}}}`)
	ch, err := parseSimChrome([]byte(iPhone17Profile), []byte(iPhone17Caps), kit, 0)
	if err != nil {
		t.Fatal(err)
	}
	if ch.pieces.named() || filepath.Base(ch.composite) != "PhoneComposite.pdf" {
		t.Fatalf("chrome %+v", ch)
	}
	f, err := simFrameGeometry(436, 908, ch)
	if err != nil {
		t.Fatal(err)
	}
	if f.Width != 1308 || f.Height != 2724 || f.Display.X != 51 {
		t.Errorf("frame %+v, want iPhone 17's 1308x2724 at 51", f)
	}
}

func TestParseSimChromeRefusesAMissingOrPathPiece(t *testing.T) {
	for _, images := range []string{
		`{"topLeft":"TL","top":"T","topRight":"TR","right":"R","bottomRight":"BR","bottom":"B","bottomLeft":"BL","left":"L"}`,
		`{"topLeft":"../TL","top":"T","topRight":"TR","right":"R","bottomRight":"BR","bottom":"B","bottomLeft":"BL","left":"L","screen":"S"}`,
		`{}`,
	} {
		kit := fakeDeviceKitWith(t, "phone13", `{"images":`+images+`}`)
		if _, err := parseSimChrome([]byte(iPhone17eProfile), []byte(iPhone17eCaps), kit, 0); err == nil {
			t.Errorf("%s: accepted", images)
		}
	}
}

// solid is a w x h piece of one colour.
func solid(w, h int, c color.NRGBA) image.Image {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.R, c.G, c.B, c.A
	}
	return img
}

// Pieces shaped like phone13's at 1x: 3 px corners, edges 3 px deep and one
// long, a one-pixel screen. Each lands in its own place, the edges and the
// screen stretched to fill what the corners leave.
func TestAssemblePiecesTilesTheBezel(t *testing.T) {
	colour := func(i int) color.NRGBA { return color.NRGBA{R: uint8(20 * (i + 1)), G: 7, B: 9, A: 255} }
	var parts [len(simPieces{})]image.Image
	for i := range parts {
		switch i {
		case pieceTop, pieceBottom:
			parts[i] = solid(1, 3, colour(i))
		case pieceLeft, pieceRight:
			parts[i] = solid(3, 1, colour(i))
		case pieceScreen:
			parts[i] = solid(1, 1, colour(i))
		default:
			parts[i] = solid(3, 3, colour(i))
		}
	}
	// A clear pixel in the top-left corner must stay clear and in place.
	parts[pieceTopLeft].(*image.NRGBA).SetNRGBA(0, 0, color.NRGBA{})
	out, err := assemblePieces(parts, 10, 12)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 10 || b.Dy() != 12 {
		t.Fatalf("size %v", b)
	}
	for _, c := range []struct {
		x, y, piece int
	}{
		{1, 0, pieceTopLeft}, {2, 2, pieceTopLeft},
		{3, 0, pieceTop}, {6, 2, pieceTop},
		{7, 0, pieceTopRight}, {9, 2, pieceTopRight},
		{9, 3, pieceRight}, {7, 8, pieceRight},
		{7, 9, pieceBottomRight}, {9, 11, pieceBottomRight},
		{3, 9, pieceBottom}, {6, 11, pieceBottom},
		{0, 9, pieceBottomLeft}, {2, 11, pieceBottomLeft},
		{0, 3, pieceLeft}, {2, 8, pieceLeft},
		{3, 3, pieceScreen}, {6, 8, pieceScreen},
	} {
		if got := color.NRGBAModel.Convert(img.At(c.x, c.y)).(color.NRGBA); got != colour(c.piece) {
			t.Errorf("(%d,%d) is %v, want piece %d's %v", c.x, c.y, got, c.piece, colour(c.piece))
		}
	}
	if _, _, _, a := img.At(0, 0).RGBA(); a != 0 {
		t.Error("the corner's clear pixel was filled")
	}

	// Corners wider than the bezel, and an edge shallower than its corners.
	if _, err := assemblePieces(parts, 6, 12); err == nil {
		t.Error("corners wider than the bezel accepted")
	}
	parts[pieceTop] = solid(1, 2, colour(pieceTop))
	if _, err := assemblePieces(parts, 10, 12); err == nil {
		t.Error("an edge shallower than its corners accepted")
	}
}

func TestParseSimChromeRefusesAPathInTheProfile(t *testing.T) {
	kit := fakeDeviceKit(t)
	for _, profile := range []string{
		`{"chromeIdentifier":"com.apple.dt.devicekit.chrome.../../etc","framebufferMask":"m"}`,
		`{"chromeIdentifier":"com.apple.dt.devicekit.chrome.phone11","framebufferMask":"../x"}`,
		`{"chromeIdentifier":"something.else","framebufferMask":"m"}`,
	} {
		if _, err := parseSimChrome([]byte(profile), []byte(iPhone17Caps), kit, 0); err == nil {
			t.Errorf("%s: accepted", profile)
		}
	}
}

// Measured on iPhone 17: a 436x908 pt composite around a 402x874 pt screen,
// which at 3x is 51 px of bezel on every side.
func TestSimFrameGeometryCentresTheScreen(t *testing.T) {
	f, err := simFrameGeometry(436, 908, simChrome{scale: 3, screenW: 1206, screenH: 2622, radius: 62})
	if err != nil {
		t.Fatal(err)
	}
	if f.Width != 1308 || f.Height != 2724 {
		t.Errorf("frame %dx%d, want 1308x2724", f.Width, f.Height)
	}
	if f.Display != (target.FrameRect{X: 51, Y: 51, Width: 1206, Height: 2622}) {
		t.Errorf("display %+v", f.Display)
	}
	if f.CornerRadius != 186 || f.Source != "skin" || f.Background != simFrameBack || f.Mask != simFrameMask {
		t.Errorf("frame %+v", f)
	}
}

func TestSimFrameGeometryRefusesAChromeThatDoesNotCentreTheScreen(t *testing.T) {
	ch := simChrome{scale: 3, screenW: 1206, screenH: 2622}
	for _, size := range [][2]int{{400, 908}, {436, 800}} {
		if _, err := simFrameGeometry(size[0], size[1], ch); err == nil {
			t.Errorf("%v: accepted", size)
		}
	}
	// An odd difference cannot be split evenly across two sides.
	if _, err := simFrameGeometry(11, 11, simChrome{scale: 1, screenW: 10, screenH: 10}); err == nil {
		t.Error("odd bezel accepted")
	}
}

func TestParseSipsSize(t *testing.T) {
	out := "/Library/Developer/DeviceKit/x.pdf\n  pixelWidth: 436.000\n  pixelHeight: 908.000\n"
	w, h, err := parseSipsSize(out)
	if err != nil || w != 436 || h != 908 {
		t.Fatalf("got %d %d %v", w, h, err)
	}
	if _, _, err := parseSipsSize("  pixelWidth: 436.5\n  pixelHeight: 908\n"); err == nil {
		t.Error("fractional size accepted")
	}
}

func TestParseDeviceTypeBundle(t *testing.T) {
	raw := []byte(`{"devicetypes":[
		{"identifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-17","bundlePath":"/P/iPhone 17.simdevicetype"}]}`)
	got, err := parseDeviceTypeBundle(raw, "com.apple.CoreSimulator.SimDeviceType.iPhone-17")
	if err != nil || got != "/P/iPhone 17.simdevicetype" {
		t.Fatalf("got %q %v", got, err)
	}
	if _, err := parseDeviceTypeBundle(raw, "nope"); err == nil {
		t.Error("unknown device type found")
	}
}

func encodePNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// The screen's shape is opaque over the screen. What covers the canvas must be
// clear there and the bezel's own pixels in the corners, including where the
// bezel is itself clear.
func TestCornerMaskShowsTheBezelOnlyOutsideTheScreen(t *testing.T) {
	grey := color.NRGBA{R: 90, G: 90, B: 90, A: 255}
	back := image.NewNRGBA(image.Rect(0, 0, 5, 3))
	back.SetNRGBA(1, 1, grey) // display (1,1): a corner, over the grey rim
	// display (2,1) is a corner over clear art; (3,1) is screen.
	shape := image.NewNRGBA(image.Rect(0, 0, 3, 1))
	shape.SetNRGBA(2, 0, color.NRGBA{A: 255})

	out, err := cornerMask(encodePNG(t, back), encodePNG(t, shape), target.FrameRect{X: 1, Y: 1, Width: 3, Height: 1})
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	at := func(x int) color.NRGBA { return color.NRGBAModel.Convert(img.At(x, 0)).(color.NRGBA) }
	if got := at(0); got != grey {
		t.Errorf("rim corner %v, want the bezel's %v", got, grey)
	}
	if got := at(1); got.A != 0 {
		t.Errorf("clear-art corner %v, want clear", got)
	}
	if got := at(2); got.A != 0 {
		t.Errorf("screen %v, want clear", got)
	}
}

func TestCornerMaskRefusesAMaskOfTheWrongSize(t *testing.T) {
	back := encodePNG(t, image.NewNRGBA(image.Rect(0, 0, 4, 4)))
	shape := encodePNG(t, image.NewNRGBA(image.Rect(0, 0, 2, 2)))
	if _, err := cornerMask(back, shape, target.FrameRect{Width: 3, Height: 3}); err == nil {
		t.Error("accepted")
	}
}

// The iPhone Duo's displays on Xcode 27, trimmed: the outer panel, the TV-out
// that names no chrome, and the inner panel, whose framebuffer is portrait
// under a Home Screen drawn landscape.
const duoCaps = `{"capabilities":{
	"ScreenDimensionsCapability":{"main-screen-scale":3,"main-screen-width":1398,"main-screen-height":2034},
	"displays":[
		{"screenID":1,"chromeIdentifier":"com.apple.dt.devicekit.chrome.phone15","framebufferMaskIdentifier":"OUTER",
		 "width":1398,"height":2034,"scale":3,"cornerRadiusUL":8,"nativeRotation":0},
		{"screenID":2,"width":1920,"height":1080,"scale":1},
		{"screenID":3,"chromeIdentifier":"com.apple.dt.devicekit.chrome.phone14","framebufferMaskIdentifier":"BF0DC480",
		 "width":2007,"height":2853,"scale":3,"cornerRadiusUL":55,"nativeRotation":270}]}}`

func TestSimChromePanelsListsOnlyPanelsWithChrome(t *testing.T) {
	got := simChromePanels([]byte(duoCaps))
	if len(got) != 2 || got[0] != 1 || got[1] != 3 {
		t.Errorf("panels %v, want [1 3]", got)
	}
	if got := simChromePanels([]byte(iPhone17Caps)); len(got) != 0 {
		t.Errorf("iPhone 17 panels %v, want none", got)
	}
}

func TestParseSimChromeReadsTheLitPanel(t *testing.T) {
	kit := t.TempDir()
	res := filepath.Join(kit, "Chrome", "phone14.devicechrome", "Contents", "Resources")
	if err := os.MkdirAll(res, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(res, "chrome.json"), []byte(`{"images":{"composite":"C",
		"sizing":{"leftWidth":17,"rightWidth":17,"topHeight":17,"bottomHeight":17}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	ch, err := parseSimChrome([]byte(iPhone17Profile), []byte(duoCaps), kit, 3)
	if err != nil {
		t.Fatal(err)
	}
	if ch.screenW != 2007 || ch.screenH != 2853 || ch.scale != 3 || ch.radius != 55 || ch.turns != 3 {
		t.Errorf("chrome %+v", ch)
	}
	if ch.mask != filepath.Join(kit, "FramebufferMasks", "BF0DC480.pdf") || ch.rim != [4]int{17, 17, 17, 17} {
		t.Errorf("chrome %+v", ch)
	}
	// The TV-out names no chrome, and neither does a screen that is not there.
	for _, screen := range []int{2, 9} {
		if _, err := parseSimChrome([]byte(iPhone17Profile), []byte(duoCaps), kit, screen); err == nil {
			t.Errorf("screen %d accepted", screen)
		}
	}
}

// phone14's composite is 660x924 pt, smaller than the 669x951 pt inner panel,
// so the frame is the panel plus chrome.json's rim, then turned upright.
func TestSimFrameGeometrySizesASmallChromeByItsRim(t *testing.T) {
	ch := simChrome{scale: 3, screenW: 2007, screenH: 2853, radius: 55, rim: [4]int{17, 17, 17, 17}, turns: 3}
	f, err := simFrameGeometry(660, 924, ch)
	if err != nil {
		t.Fatal(err)
	}
	if f.Width != 2109 || f.Height != 2955 || f.Display != (target.FrameRect{X: 51, Y: 51, Width: 2007, Height: 2853}) {
		t.Errorf("frame %+v", f)
	}
	up := f.Turned(ch.turns)
	if up.Width != 2955 || up.Height != 2109 || up.Display.Width != 2853 || up.Display.Height != 2007 {
		t.Errorf("turned %+v", up)
	}
}

func TestNineSliceKeepsCornersAndStretchesEdges(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 10, 10))
	src.Set(0, 0, color.NRGBA{255, 0, 0, 255})
	src.Set(9, 9, color.NRGBA{0, 0, 255, 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, src); err != nil {
		t.Fatal(err)
	}
	out, err := nineSlice(buf.Bytes(), 16, 20, 2)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 16 || b.Dy() != 20 {
		t.Fatalf("size %v", b)
	}
	if r, _, _, _ := img.At(0, 0).RGBA(); r>>8 != 255 {
		t.Error("top-left corner moved")
	}
	if _, _, b, _ := img.At(15, 19).RGBA(); b>>8 != 255 {
		t.Error("bottom-right corner moved")
	}
	if _, err := nineSlice(buf.Bytes(), 16, 20, 5); err == nil {
		t.Error("a corner half the art accepted")
	}
}

// Entries as `simctl list -j devicetypes` writes them on Xcode 27, cut to the
// fields read and to the shapes that matter: an iPhone, an iPad, and a model
// identifier two device types could be confused over.
func TestDeviceTypeForModel(t *testing.T) {
	raw := []byte(`{"devicetypes":[
		{"productFamily":"iPhone","bundlePath":"/P/iPhone 16 Pro.simdevicetype","identifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-16-Pro","modelIdentifier":"iPhone17,1","name":"iPhone 16 Pro"},
		{"productFamily":"iPhone","bundlePath":"/P/iPhone 17.simdevicetype","identifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-17","modelIdentifier":"iPhone18,3","name":"iPhone 17"},
		{"productFamily":"iPhone","bundlePath":"/P/iPhone X.simdevicetype","identifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-X","modelIdentifier":"iPhone10,6","name":"iPhone X"},
		{"productFamily":"iPad","bundlePath":"/P/iPad Pro.simdevicetype","identifier":"com.apple.CoreSimulator.SimDeviceType.iPad-Pro-11-inch-M4-8GB","modelIdentifier":"iPad16,3","name":"iPad Pro 11-inch (M4)"},
		{"productFamily":"Apple Watch","bundlePath":"/P/Watch.simdevicetype","identifier":"com.apple.CoreSimulator.SimDeviceType.Apple-Watch-Series-10-46mm","modelIdentifier":"Watch7,4","name":"Apple Watch Series 10 (46mm)"}]}`)
	for _, tc := range []struct {
		model string
		want  string // "" for no frame
	}{
		{"iPhone17,1", "com.apple.CoreSimulator.SimDeviceType.iPhone-16-Pro"},
		{"iPhone18,3", "com.apple.CoreSimulator.SimDeviceType.iPhone-17"},
		{"iPhone10,6", "com.apple.CoreSimulator.SimDeviceType.iPhone-X"},
		// The same phone's other identifier: Xcode lists one per type.
		{"iPhone10,3", ""},
		{"iPad16,3", ""},
		{"Watch7,4", ""},
		{"iPhone99,9", ""},
		{"", ""},
	} {
		got, err := parseDeviceTypeForModel(raw, tc.model)
		if tc.want == "" {
			if err == nil {
				t.Errorf("%q: matched %q, want no device type", tc.model, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%q: got %q %v, want %q", tc.model, got, err, tc.want)
		}
	}
	if _, err := parseDeviceTypeForModel([]byte("not json"), "iPhone17,1"); err == nil {
		t.Error("unreadable list matched")
	}
}

// An iPad has no phone chrome to wear, and is refused before anything is
// asked of simctl. Neither has any name but the two the frame declares.
func TestAPhysicalIPadHasNoFrame(t *testing.T) {
	ipad := NewDevice(DeviceInfo{UDID: "U", Form: "tablet", ProductType: "iPad16,3"})
	if f, err := ipad.DeviceFrame(context.Background()); err == nil {
		t.Errorf("iPad framed: %+v", f)
	}
	phone := NewDevice(DeviceInfo{UDID: "U", Form: "phone", ProductType: "iPhone17,1"})
	for _, name := range []string{"layout", "../back.png", "back-1.png", ""} {
		if _, _, err := phone.FrameAsset(context.Background(), name); err == nil {
			t.Errorf("served undeclared asset %q", name)
		}
	}
}
