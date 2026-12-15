package android

import (
	"archive/tar"
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// walkScript walks the folder in $R as the app and prints it as records,
// one line each with the name last, which walkTar turns into a tar.
//
// Each file is opened once ("3< ./name", relative to a cwd the kernel holds)
// and read only if the kernel's name for that descriptor, readlink
// /proc/self/fd/0 <&3, is exactly $R/<rel>; stat, cat and head use the same
// descriptor. Each folder is entered with cd ./name in a subshell and walked
// only if readlink /proc/self/cwd is exactly its expected path. Each compare
// is "$(readlink X; echo .)" against "$expected$nl.": $(...) strips every
// trailing newline, and without the . a kernel name "P<newline>" would
// equal "P". A symlink
// anywhere on the way, or an entry swapped, moved or deleted, changes that
// name, and the entry is left out. pwd -P and the [ -f/-d/-L ] tests are
// never the check: they only pick the branch, and mksh's pwd -P re-resolves
// the name it remembers rather than asking the kernel. Each level runs in a
// subshell so leaving it needs no cd .., and set -- before recursing keeps
// $1/$2 (w's kernel path and relative prefix) from being clobbered.
//
// p is mksh's builtin print on a device (printf is a separate binary there)
// and printf elsewhere. It keys on $KSH_VERSION, since a Linux box can have
// an unrelated print on PATH. No ${var#pat} here may contain |: mksh reads
// it as pattern alternation.
//
// The text ran on an API 36 and an API 29 emulator under run-as; change it
// only with a device run on both.
const walkScript = `exec 2>/dev/null
nl=$(echo; echo .); nl=${nl%.}
cd -- "$R" && [ "$(readlink /proc/self/cwd; echo .)" = "$R$nl." ] || exit 0
if [ -n "$KSH_VERSION" ]; then p() { print -r -- "$1"; }; else p() { printf '%s\n' "$1"; }; fi
w() {
  for f in ..?* .[!.]* *; do
    case $f in *"$nl"*) { [ -e "./$f" ] || [ -L "./$f" ]; } && p 'LOUPE_N='; continue;; esac
    if [ -L "./$f" ]; then p "LOUPE_L=$2$f"
    elif [ -d "./$f" ]; then
      ( cd -- "./$f" && [ "$(readlink /proc/self/cwd; echo .)" = "$1/$f$nl." ] || { p "LOUPE_X=$2$f"; exit 0; }
        set -- "$1/$f" "$2$f"
        p "LOUPE_D=$(stat -c %Y .)|$2"; w "$1" "$2/"; p "LOUPE_E=$2" )
    elif [ -f "./$f" ]; then
      o=0
      { o=1
        if [ "$(readlink /proc/self/fd/0 <&3; echo .)" = "$1/$f$nl." ]; then
          m=$(stat -L -c '%s %Y %F' /proc/self/fd/0 <&3); s=${m%% *}; r=${m#* }
          case ${r#* } in
          'regular file'|'regular empty file')
            p "LOUPE_F=$s|${r%% *}|$2$f"
            [ "$s" = 0 ] || cat - /dev/zero <&3 | head -c "$s"
            p "LOUPE_Z=$?";;
          *) p "LOUPE_X=$2$f";;
          esac
        else p "LOUPE_X=$2$f"; fi
      } 3< "./$f"
      [ $o = 1 ] || p "LOUPE_U=$2$f"
    elif [ -e "./$f" ]; then p "LOUPE_O=$2$f"
    fi
  done
}
p "LOUPE_D=$(stat -c %Y .)|."; w "$R" ""; p 'LOUPE_END='`

// dirWalk is the shell that walks the folder real as the app. real is the
// only value put in the text, quoted once; no name read from the device
// ever is.
func dirWalk(real string) string {
	return "R=" + ShellQuote(real) + "; " + walkScript
}

// maxWalkLine bounds one record line. Real lines stay under it: the names
// compared through /proc/self/fd are capped at PATH_MAX (4096).
const maxWalkLine = 8192

// newlineName is the tar name for an entry walkScript left out because its
// name holds a newline. CopySafeTar counts it in Skipped, like every other
// non-regular entry walkTar writes.
const newlineName = "(newline in name)"

// openAppDir streams the app-data folder pr as a tar in the device tar's
// layout ("./", "./sub/", "./sub/f"), built by walkTar from dirWalk's
// records, so CopySafeTar treats it as it treats tar's output.
func (d *Device) openAppDir(ctx context.Context, pr probed) (*target.DeviceFile, error) {
	cctx, cancel := context.WithCancel(ctx)
	src, err := d.adb.ExecOutStream(cctx, d.info.Serial, asApp(pr.pkg, pr.user, dirWalk(pr.real)))
	if err != nil {
		cancel()
		return nil, err
	}
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		// src.Close reports how adb exited once its stream reached EOF,
		// so walkTar calls it before the trailer: a whole stream from an
		// adb that then failed is still a failed pull. On any other path
		// it stops adb, and calling it again is a no-op.
		err := walkTar(w, src, src.Close)
		src.Close()
		w.CloseWithError(err)
	}()
	return &target.DeviceFile{Path: pr.real, Dir: true, Size: -1, Body: &walkBody{PipeReader: r, cancel: cancel, done: done}}, nil
}

// walkBody is the tar a walk writes. Close stops adb and waits for the
// goroutine, which owns the adb stream, to end.
type walkBody struct {
	*io.PipeReader
	cancel context.CancelFunc
	done   chan struct{}
}

func (b *walkBody) Close() error {
	b.cancel()
	b.PipeReader.Close()
	<-b.done
	return nil
}

// errWalk marks a walker stream that is cut or malformed.
var errWalk = errors.New("walker stream")

// walkTar reads walkScript's records from r and writes them to w as a tar.
// Folders and fd-checked regular files become TypeDir and TypeReg entries;
// links, other types, entries that failed their check and newline names
// become TypeSymlink or TypeFifo entries that CopySafeTar skips and counts.
// Nothing in the stream is trusted: every name must be a child of the
// folder open at that point, and the stream must end with LOUPE_END= and
// then EOF. Anything else is an error, never a short tar that looks whole.
// An empty stream (the root check refused, run-as failed) writes a tar with
// no entries, which CopySafeTar reports as errNoEntries.
//
// end, when set, runs once r is at EOF and before the tar trailer is
// written. After a non-empty stream its error fails the walk, so the reader
// never sees a whole tar; after an empty one it is ignored.
func walkTar(w io.Writer, r io.Reader, end func() error) error {
	br := bufio.NewReaderSize(r, 64<<10)
	tw := tar.NewWriter(w)
	var stack []string // folders open, root ("") first
	for n := 1; ; n++ {
		line, err := readWalkLine(br)
		if err == io.EOF && n == 1 {
			// An empty stream is the root check refusing or run-as
			// failing. Its answer is the clean empty tar, whatever adb's
			// exit says; end still runs, so adb is reaped.
			if end != nil {
				end()
			}
			return tw.Close()
		}
		fault := func(format string, a ...any) error {
			return fmt.Errorf("%w: record %d: %s", errWalk, n, fmt.Sprintf(format, a...))
		}
		if err == io.EOF {
			return fault("cut: no LOUPE_END=")
		}
		if err != nil {
			return fault("%v", err)
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			return fault("not a record")
		}
		if n == 1 {
			mtime, rel, ok := splitNum(val)
			if key != "LOUPE_D" || !ok || rel != "." {
				return fault("first record is not the root")
			}
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "./", Mode: 0o755, ModTime: mtime, Format: tar.FormatPAX}); err != nil {
				return err
			}
			stack = append(stack, "")
			continue
		}
		top := stack[len(stack)-1]
		switch key {
		case "LOUPE_D":
			mtime, rel, ok := splitNum(val)
			if !ok || !isChild(top, rel) {
				return fault("bad folder record")
			}
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "./" + rel + "/", Mode: 0o755, ModTime: mtime, Format: tar.FormatPAX}); err != nil {
				return err
			}
			stack = append(stack, rel)
		case "LOUPE_E":
			if len(stack) == 1 || val != top {
				return fault("leaves a folder that is not open")
			}
			stack = stack[:len(stack)-1]
		case "LOUPE_F":
			size, rest, ok := splitSize(val)
			var mtime time.Time
			var rel string
			if ok {
				mtime, rel, ok = splitNum(rest)
			}
			if !ok || !isChild(top, rel) {
				return fault("bad file record")
			}
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "./" + rel, Mode: 0o644, Size: size, ModTime: mtime, Format: tar.FormatPAX}); err != nil {
				return err
			}
			// A read failure comes back as is (io.EOF when the stream
			// ends early); a write failure comes back as a writeErr.
			if _, err := io.CopyN(tagWriter{tw}, br, size); err != nil {
				var we writeErr
				if errors.As(err, &we) {
					return we.err
				}
				if err == io.EOF {
					return fault("file content cut short")
				}
				return fmt.Errorf("%w: record %d: reading file content: %w", errWalk, n, err)
			}
			z, err := readWalkLine(br)
			if err != nil || z != "LOUPE_Z=0" {
				return fault("file content not followed by LOUPE_Z=0")
			}
		case "LOUPE_L", "LOUPE_O", "LOUPE_X", "LOUPE_U":
			if !isChild(top, val) {
				return fault("bad %s record", key)
			}
			typ := byte(tar.TypeFifo)
			if key == "LOUPE_L" {
				typ = tar.TypeSymlink
			}
			if err := skipEntry(tw, typ, "./"+val); err != nil {
				return err
			}
		case "LOUPE_N":
			if val != "" {
				return fault("bad LOUPE_N record")
			}
			name := "./" + newlineName
			if top != "" {
				name = "./" + top + "/" + newlineName
			}
			if err := skipEntry(tw, tar.TypeFifo, name); err != nil {
				return err
			}
		case "LOUPE_END":
			if val != "" {
				return fault("bad LOUPE_END record")
			}
			if len(stack) != 1 {
				return fault("LOUPE_END= with folders still open")
			}
			if _, err := br.ReadByte(); err != io.EOF {
				if err != nil {
					return fault("%v", err)
				}
				return fault("bytes after LOUPE_END=")
			}
			return finish(tw, end)
		default:
			return fault("unknown record")
		}
	}
}

// finish ends a walk that read a whole non-empty stream: end first, then
// the trailer.
func finish(tw *tar.Writer, end func() error) error {
	if end != nil {
		if err := end(); err != nil {
			return err
		}
	}
	return tw.Close()
}

// writeErr is a failure writing the tar, kept apart from a failure reading
// the stream so walkTar reports each as what it is.
type writeErr struct{ err error }

func (e writeErr) Error() string { return e.err.Error() }

// tagWriter marks its writer's errors as writeErr.
type tagWriter struct{ w io.Writer }

func (t tagWriter) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	if err != nil {
		err = writeErr{err}
	}
	return n, err
}

// readWalkLine reads one record line without its newline. A line past
// maxWalkLine, or one cut by EOF, is an error; EOF before any byte is
// io.EOF.
func readWalkLine(br *bufio.Reader) (string, error) {
	line, err := br.ReadSlice('\n')
	switch {
	case err == io.EOF && len(line) == 0:
		return "", io.EOF
	case err == io.EOF:
		return "", errors.New("record cut short")
	case err == bufio.ErrBufferFull || len(line)-1 > maxWalkLine:
		return "", errors.New("record line too long")
	case err != nil:
		return "", err
	}
	return string(line[:len(line)-1]), nil
}

// isChild reports whether rel names an entry directly inside the folder
// top ("" for the root): top/base, or base at the root, where base is a
// single name.
func isChild(top, rel string) bool {
	base := rel
	if top != "" {
		var ok bool
		if base, ok = strings.CutPrefix(rel, top+"/"); !ok {
			return false
		}
	}
	return base != "" && base != "." && base != ".." && !strings.ContainsAny(base, "/\x00")
}

// splitSize splits "<n>|rest" where n is a non-negative base-10 int64.
func splitSize(s string) (int64, string, bool) {
	num, rest, ok := strings.Cut(s, "|")
	if !ok {
		return 0, "", false
	}
	n, err := strconv.ParseUint(num, 10, 63)
	if err != nil {
		return 0, "", false
	}
	return int64(n), rest, true
}

// maxMtime is the last second of the year 9999, the latest mtime a walk
// keeps.
const maxMtime = 253402300799

// splitNum splits "<mtime>|rest", mtime in Unix seconds: digits with an
// optional leading -. An mtime before 1970 (an app can touch -d 1960 a
// file) or past maxMtime, int64 overflow included, is dated 0 rather than
// failing the pull; anything that is not a number is still a fault.
func splitNum(s string) (time.Time, string, bool) {
	num, rest, ok := strings.Cut(s, "|")
	digits := strings.TrimPrefix(num, "-")
	if !ok || digits == "" || strings.Trim(digits, "0123456789") != "" {
		return time.Time{}, "", false
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n < 0 || n > maxMtime {
		n = 0
	}
	return time.Unix(n, 0), rest, true
}

// skipEntry writes an entry CopySafeTar will skip and count.
func skipEntry(tw *tar.Writer, typ byte, name string) error {
	return tw.WriteHeader(&tar.Header{Typeflag: typ, Name: name, Mode: 0o644, ModTime: time.Unix(0, 0), Format: tar.FormatPAX})
}
