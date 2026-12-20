// Package apksimtest tests tools/apksim: the capture dylib that apksim_engine
// loads as its SDL2, the frame ring it writes, and loupe-apksim-enc, which
// encodes that ring as scrcpy's H.264 stream.
//
// The tests build both with `make apksim` into a temp dir, drive the dylib
// with a fake engine (tools/apksim/test) against a fake SDL2 and, when an
// android CLI apksim pack is installed, against the pack's own libSDL2. They
// never run apksim itself. They need macOS and Xcode's command line tools, and
// skip elsewhere.
package apksimtest
