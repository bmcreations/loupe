// loupe-apksim-enc encodes the frames loupe-apksim-capture.dylib copies out of
// apksim_engine (../ring.h) into H.264 with VideoToolbox, and writes scrcpy's
// video wire to stdout: the 64-byte name, codec "h264", width, height, then
// packets of BE64 pts|flags, BE32 size and an Annex B payload, with a config
// packet (SPS and PPS) ahead of a keyframe whenever they change.
//
//   loupe-apksim-enc -ring <dir> [-name s] [-bitrate bps] [-fps n] [-maxsize px] [-keyint s] [-wait ms] [-idle WxH]
//   loupe-apksim-enc -check
//   loupe-apksim-enc -health -ring <dir> [-wait ms]
//   loupe-apksim-enc -snapshot -ring <dir> [-wait ms]
//   loupe-apksim-enc -remove -ring <dir>
//   loupe-apksim-enc -caps
//
// <dir> is the 0700 directory holding the instance's copy of the capture dylib.
// stdin, as simcap's: EOF stops; byte 17 asks for a keyframe; 0x80 and a BE u32
// sets the bitrate; 0x81 and a BE u16 sets the longest edge (0 = -maxsize's).
//
// -idle WxH starts the stream before there is a ring to read: the header and
// a black WxH picture go out at once, repeated as a still screen is, and the
// ring is left alone until stdin sends 0x82. The stream then opens the ring
// as it would have at start, waiting up to 2 s for it, and goes on with the
// engine's frames in the same session. Until then nothing holds the ring, so
// -snapshot can read it. A simulator whose engine starts with its first app
// shows a screen from the moment a viewer connects.
//
// Exit codes: 0 stdin closed or the reader left; 2 usage; 3 no frame in time;
// 4 no ring, a bad ring, or another encoder on it; 5 the encoder failed; 6 the
// engine that made the ring is gone. Every failure writes one line to stderr
// that starts "loupe-apksim-enc: error:".
//
// -snapshot writes the newest frame in the ring to stdout as one PNG (8-bit
// RGB, the ring's pixels unchanged), for loupe's check that the ring shows
// what the screen shows. It reads the ring as the stream does: it takes the
// consumer lock, so it fails with 4 while a stream runs on the ring, and it
// leaves the ring so that a stream started after it gets the same frame on a
// still screen. It waits -wait ms (default 0) for a frame. Exit codes: 0 the
// PNG is on stdout; 2 usage; 3 no frame within -wait; 4 no ring, a bad ring,
// or another reader holds it; 5 the PNG could not be made or written; 6 the
// engine that made the ring is gone. Only a failed write (5) can leave part
// of a PNG on stdout; every other failure writes nothing there.

import CoreGraphics
import CoreVideo
import Darwin
import Foundation
import ImageIO
import VideoToolbox

func fail(_ code: Int32, _ msg: String) -> Never {
    FileHandle.standardError.write("loupe-apksim-enc: error: \(msg)\n".data(using: .utf8)!)
    exit(code)
}

func log(_ msg: String) {
    FileHandle.standardError.write("loupe-apksim-enc: \(msg)\n".data(using: .utf8)!)
}

var args = Array(CommandLine.arguments.dropFirst())
func has(_ f: String) -> Bool {
    guard let i = args.firstIndex(of: f) else { return false }
    args.remove(at: i)
    return true
}
func value(_ f: String) -> String? {
    guard let i = args.firstIndex(of: f) else { return nil }
    guard i + 1 < args.count else { fail(2, "\(f) needs a value") }
    let v = args[i + 1]
    args.removeSubrange(i...i + 1)
    return v
}
func int(_ f: String, _ def: Int, _ range: ClosedRange<Int>) -> Int {
    guard let s = value(f) else { return def }
    guard let v = Int(s), range.contains(v) else { fail(2, "\(f) \(s) is not in \(range)") }
    return v
}

let caps = has("-caps")
let check = has("-check")
let health = has("-health")
let snapshot = has("-snapshot")
let remove = has("-remove")
let ringDir = value("-ring")
let name = value("-name") ?? "apksim"
let bitRate = int("-bitrate", 8_000_000, 100_000...100_000_000)
let fps = int("-fps", 60, 1...120)  // at 240 the low-latency encoder drops every frame
let maxSize = int("-maxsize", 0, 0...8192)
let keyint = int("-keyint", 1, 1...60)
// The stream waits 10 s by default for its first frame; -health and -snapshot
// answer at once unless given -wait.
let waitMs = int("-wait", health || snapshot ? 0 : 10_000, 0...600_000)
let idleSize: (Int, Int)? = value("-idle").map { s in
    let p = s.split(separator: "x")
    guard p.count == 2, let w = Int(p[0]), let h = Int(p[1]), (16...8192).contains(w), (16...8192).contains(h) else {
        fail(2, "-idle \(s) is not WxH")
    }
    return (w, h)
}
if !args.isEmpty { fail(2, "unknown argument \(args[0])") }

func ringError(_ err: Int32) -> String {
    switch err {
    case Int32(LAPK_ERR_DIR): return "ring directory \(ringDir ?? "") is missing, not this user's, or open to group or others"
    case Int32(LAPK_ERR_ABSENT): return "no ring: the capture dylib has not created one"
    case Int32(LAPK_ERR_BAD): return "the ring is not a version \(1) ring owned by this user"
    case Int32(LAPK_ERR_LOCKED): return "another encoder is reading this ring"
    default: return "ring: \(String(cString: strerror(errno)))"
    }
}

func ms(_ ns: UInt64) -> UInt64 { ns / 1_000_000 }

// MARK: - -caps

if caps {
    print("bitrate resize check health remove snapshot idle")
    exit(0)
}

// MARK: - -check: can this Mac encode H.264 in real time?

if check {
    let sink = FileHandle(forWritingAtPath: "/dev/null")!
    let enc = Encoder(out: sink, name: "check", fps: fps, keyframeSecs: 1, bitRate: bitRate, maxSize: 0)
    guard let pool = makePool(1080, 1920, kCVPixelFormatType_32BGRA) else { fail(5, "CVPixelBufferPoolCreate") }
    for i in 0..<3 {
        var pb: CVPixelBuffer?
        guard CVPixelBufferPoolCreatePixelBuffer(nil, pool, &pb) == kCVReturnSuccess, let pb else { fail(5, "pixel buffer") }
        CVPixelBufferLockBaseAddress(pb, [])
        memset(CVPixelBufferGetBaseAddress(pb), Int32(40 * i), CVPixelBufferGetDataSize(pb))
        CVPixelBufferUnlockBaseAddress(pb, [])
        enc.encode(pb, ptsUs: Int64(i) * 16_667)
        usleep(16_667)  // real-time sessions drop frames that arrive faster than -fps
    }
    enc.flush()
    let hw = enc.hardware.map { "\($0)" } ?? "null"
    enc.statLock.lock()
    let (p, k, c, e, d, le) = (enc.packets, enc.keyframes, enc.configs, enc.encodeErrors, enc.dropped, enc.lastError)
    enc.statLock.unlock()
    let ok = p >= 1 && k >= 1 && c >= 1 && e == 0
    print("{\"ok\":\(ok),\"codec\":\"h264\",\"hardware\":\(hw),\"packets\":\(p),\"keyframes\":\(k),\"configs\":\(c),\"errors\":\(e),\"dropped\":\(d),\"last_error\":\(le),\"ring_version\":1}")
    if !ok { fail(5, "VideoToolbox H.264 produced \(p) packets, \(k) keyframes, \(c) configs, \(e) errors (last \(le))") }
    exit(0)
}

guard let ringDir else { fail(2, "usage: loupe-apksim-enc -ring <dir> | -check | -health -ring <dir> | -snapshot -ring <dir> | -remove -ring <dir> | -caps") }

// MARK: - -remove

if remove {
    let rc = lapk_unlink(ringDir)
    if rc != LAPK_OK { fail(4, ringError(rc)) }
    exit(0)
}

// MARK: - -health

// state: "frames" (exit 0), "no_frames" (3), "no_ring", "bad_dir" or "bad_ring" (4),
// "producer_gone" (6). With -wait, waits up to that long for "frames".
if health {
    let deadline = lapk_now_ns() + UInt64(waitMs) * 1_000_000
    while true {
        var err: Int32 = 0
        let r = lapk_open(ringDir, 0, &err)
        var line = ""
        var code: Int32 = 0
        if let r {
            var st = lapk_stats()
            lapk_stats_read(r, &st)
            lapk_close(r)
            let age = st.last_publish_ns > 0 && st.now_ns > st.last_publish_ns ? Int64(ms(st.now_ns - st.last_publish_ns)) : -1
            let state: String
            if st.producer_alive == 0 { state = "producer_gone"; code = 6 }
            else if st.retired != 0 { state = "no_frames"; code = 3 }  // replaced mid-read; ask again
            else if st.frames_published == 0 { state = "no_frames"; code = 3 }
            else { state = "frames"; code = 0 }
            let shm = withUnsafeBytes(of: st.name) { String(cString: $0.bindMemory(to: CChar.self).baseAddress!) }
            line = "{\"ok\":\(code == 0),\"state\":\"\(state)\",\"ring\":\"\(shm)\",\"producer_pid\":\(st.producer_pid),"
                + "\"producer_alive\":\(st.producer_alive != 0),\"frames\":\(st.frames_published),\"last_frame_age_ms\":\(age),"
                + "\"width\":\(st.last_width),\"height\":\(st.last_height),\"textures_created\":\(st.textures_created),"
                + "\"ignored_format\":\(st.ignored_format),\"ignored_small\":\(st.ignored_small),"
                + "\"partial_updates\":\(st.partial_updates),\"rings_replaced\":\(st.rings_replaced),"
                + "\"ring_age_ms\":\(ms(st.now_ns &- st.created_ns))}"
        } else {
            code = 4
            let state = err == Int32(LAPK_ERR_ABSENT) ? "no_ring" : err == Int32(LAPK_ERR_DIR) ? "bad_dir" : "bad_ring"
            line = "{\"ok\":false,\"state\":\"\(state)\",\"error\":\"\(ringError(err))\"}"
        }
        if code == 0 || lapk_now_ns() >= deadline || err == Int32(LAPK_ERR_DIR) || code == 6 {
            print(line)
            exit(code)
        }
        usleep(50_000)
    }
}

// MARK: - stream

final class ManagedAtomicCounter {
    private let lock = NSLock()
    private var v = 0
    func add(_ n: Int) { lock.lock(); v += n; lock.unlock() }
    var value: Int { lock.lock(); defer { lock.unlock() }; return v }
}

// Commands from stdin, applied on the main loop.
final class Control {
    let lock = NSLock()
    var key = false
    var bitRate: Int?
    var maxSize: Int?
    var attach = false  // -idle: open the ring now
}
let control = Control()
let skipped = ManagedAtomicCounter()  // engine frames published but never encoded

func startControl() {
    signal(SIGPIPE, SIG_IGN)
    Thread.detachNewThread {
        var b = [UInt8](repeating: 0, count: 64)
        var q: [UInt8] = []
        while true {
            let n = read(0, &b, b.count)
            if n <= 0 {
                enc.statLock.lock()
                log("stdin closed: \(enc.packets) packets, \(enc.keyframes) keyframes, \(enc.dropped) dropped by the encoder, \(enc.encodeErrors) errors, \(skipped.value) engine frames skipped")
                enc.statLock.unlock()
                exit(0)
            }
            q += b[0..<n]
            // Parsed as a stream rather than scanned for 17, because the u32
            // can contain one.
            while let op = q.first {
                if op == 17 {
                    q.removeFirst()
                    control.lock.lock(); control.key = true; control.lock.unlock()
                } else if op == 0x80 {
                    guard q.count >= 5 else { break }
                    let bps = q[1...4].reduce(0) { $0 << 8 | Int($1) }
                    q.removeFirst(5)
                    control.lock.lock(); control.bitRate = bps; control.lock.unlock()
                } else if op == 0x81 {
                    guard q.count >= 3 else { break }
                    let px = Int(q[1]) << 8 | Int(q[2])
                    q.removeFirst(3)
                    control.lock.lock(); control.maxSize = px; control.lock.unlock()
                } else if op == 0x82 {
                    q.removeFirst()
                    control.lock.lock(); control.attach = true; control.lock.unlock()
                } else {
                    q.removeFirst()
                }
            }
        }
    }
}

// openRing waits for a ring whose engine is running, giving up at deadline.
// A ring left by an engine that exited is skipped: the next engine in the
// directory replaces it.
func openRing(until deadline: UInt64) -> OpaquePointer {
    var last: Int32 = 0
    var deadPid: Int32 = 0
    while true {
        var err: Int32 = 0
        if let r = lapk_open(ringDir, 1, &err) {
            var st = lapk_stats()
            lapk_stats_read(r, &st)
            if st.producer_alive != 0 && st.retired == 0 { return r }
            deadPid = st.producer_pid
            lapk_close(r)
        } else {
            last = err
            if err == Int32(LAPK_ERR_DIR) || err == Int32(LAPK_ERR_LOCKED) { fail(4, ringError(err)) }
        }
        if lapk_now_ns() >= deadline {
            if deadPid != 0 { fail(6, "the engine (pid \(deadPid)) that made the ring is gone") }
            fail(4, ringError(last))
        }
        usleep(20_000)
    }
}

// MARK: - -snapshot

// pngData encodes tightly packed BGRA rows (ARGB8888 in little-endian memory)
// as an RGB PNG. The alpha byte is skipped, not premultiplied, so every RGB
// value reaches the file as the ring holds it.
func pngData(_ px: [UInt8], _ w: Int, _ h: Int) -> Data? {
    guard let provider = CGDataProvider(data: Data(px) as CFData),
          let space = CGColorSpace(name: CGColorSpace.sRGB),
          let img = CGImage(width: w, height: h, bitsPerComponent: 8, bitsPerPixel: 32, bytesPerRow: w * 4, space: space,
                            bitmapInfo: CGBitmapInfo(rawValue: CGBitmapInfo.byteOrder32Little.rawValue | CGImageAlphaInfo.noneSkipFirst.rawValue),
                            provider: provider, decode: nil, shouldInterpolate: false, intent: .defaultIntent)
    else { return nil }
    let out = NSMutableData()
    guard let dest = CGImageDestinationCreateWithData(out as CFMutableData, "public.png" as CFString, 1, nil) else { return nil }
    CGImageDestinationAddImage(dest, img, nil)
    guard CGImageDestinationFinalize(dest) else { return nil }
    return out as Data
}

if snapshot {
    signal(SIGPIPE, SIG_IGN)  // a caller that leaves gets exit 5, not a signal
    let deadline = lapk_now_ns() + UInt64(waitMs) * 1_000_000
    var r = openRing(until: deadline)
    while true {
        if lapk_replaced(r) != 0 {
            lapk_close(r)
            r = openRing(until: max(deadline, lapk_now_ns()))
        }
        var f = lapk_frame()
        if lapk_acquire(r, &f) != 0 || lapk_current(r, &f) != 0 {
            let w = Int(f.width), h = Int(f.height)
            var px = [UInt8](repeating: 0, count: w * 4 * h)
            if px.withUnsafeMutableBytes({ lapk_copy(r, $0.baseAddress, w * 4) }) != 0 {
                guard let png = pngData(px, w, h) else { fail(5, "could not encode the \(w)x\(h) frame as PNG") }
                let failed: Int32? = png.withUnsafeBytes { b in
                    var off = 0
                    while off < b.count {
                        let n = write(1, b.baseAddress! + off, b.count - off)
                        if n < 0 {
                            if errno == EINTR { continue }
                            return errno
                        }
                        off += n
                    }
                    return nil
                }
                if let failed { fail(5, "writing the PNG: \(String(cString: strerror(failed)))") }
                exit(0)
            }
        }
        if lapk_now_ns() >= deadline {
            var st = lapk_stats()
            lapk_stats_read(r, &st)
            if st.producer_alive == 0 { fail(6, "the engine (pid \(st.producer_pid)) that made the ring is gone") }
            fail(3, "no frame from the engine within \(waitMs)ms")
        }
        usleep(5_000)
    }
}

let enc = Encoder(out: FileHandle.standardOutput, name: name, fps: fps, keyframeSecs: keyint, bitRate: bitRate, maxSize: maxSize)
startControl()  // after enc: the reader thread logs its counters on EOF
let start = lapk_now_ns()
var pool: CVPixelBufferPool?
var poolSize = (0, 0)
var lastBuffer: CVPixelBuffer?  // the frame last encoded, for a keyframe on a static screen
var timeBase: UInt64 = 0  // the stream's 0, on the capture clock
var lastPts: Int64 = -1
var lastEncode: UInt64 = 0
var lastFrameAt = start
var gotFirst = false
var lastFrameNo: UInt64 = 0
var lastReplacedCheck = start
let minGap = UInt64(1_000_000_000 / fps) * 3 / 4
let idleFloor: UInt64 = 250_000_000
let goneAfter: UInt64 = 2_000_000_000

// ptsUs puts a capture time, or the clock for a repeat, on the stream's
// timeline. The ring keeps its newest frame, so the first one can predate the
// stream by minutes: it counts as captured when the stream started, or the
// next repeat would land that far after it. A frame captured before the
// packet last sent (a repeat or keyframe taken from the clock while it was on
// its way) goes 1 µs after that packet, so timestamps always rise.
func ptsUs(_ ns: UInt64) -> Int64 {
    let t = max(ns, start)
    if timeBase == 0 { timeBase = t }
    let pts = max(t > timeBase ? Int64((t - timeBase) / 1000) : 0, lastPts + 1)
    lastPts = pts
    return pts
}

// Exit 3 counts from here: the start, or for -idle the 0x82 that opened the ring.
var frameDeadline = start + UInt64(waitMs) * 1_000_000

if let (iw, ih) = idleSize {
    // One black buffer, encoded on the still-screen cadence until 0x82. It
    // goes through the encoder as an engine frame would, so -maxsize, bitrate
    // and keyframe requests behave the same before and after.
    guard let idlePool = makePool(iw, ih, kCVPixelFormatType_32BGRA) else { fail(5, "CVPixelBufferPoolCreate \(iw)x\(ih)") }
    var made: CVPixelBuffer?
    guard CVPixelBufferPoolCreatePixelBuffer(nil, idlePool, &made) == kCVReturnSuccess, let black = made else {
        fail(5, "CVPixelBufferPoolCreatePixelBuffer \(iw)x\(ih)")
    }
    CVPixelBufferLockBaseAddress(black, [])
    memset(CVPixelBufferGetBaseAddress(black), 0, CVPixelBufferGetBytesPerRow(black) * ih)
    CVPixelBufferUnlockBaseAddress(black, [])
    log("idle \(iw)x\(ih) until 0x82")
    var lastIdle: UInt64 = 0
    while true {
        let now = lapk_now_ns()
        control.lock.lock()
        let wantKey = control.key, newRate = control.bitRate, newSize = control.maxSize, attach = control.attach
        control.key = false; control.bitRate = nil; control.maxSize = nil
        control.lock.unlock()
        if let newRate { enc.setBitRate(newRate) }
        var reencode = false
        if let newSize, enc.setMaxSize(newSize) { reencode = true }
        if wantKey { enc.forceKey = true; reencode = true }
        if attach { break }
        if lastIdle == 0 || reencode || now &- lastIdle >= idleFloor {
            enc.encode(black, ptsUs: ptsUs(now))
            lastIdle = lapk_now_ns()
        }
        usleep(5_000)
    }
    let now = lapk_now_ns()
    log("0x82: opening the ring")
    frameDeadline = now + UInt64(waitMs) * 1_000_000
    lastFrameAt = now
    lastReplacedCheck = now
}
var reader = openRing(until: idleSize == nil ? frameDeadline : lapk_now_ns() + goneAfter)
// The first engine frame starts a new picture; for -idle it is the one that
// replaces black, so it goes out as a keyframe.
enc.forceKey = true

while true {
    let now = lapk_now_ns()

    control.lock.lock()
    let wantKey = control.key, newRate = control.bitRate, newSize = control.maxSize
    control.key = false; control.bitRate = nil; control.maxSize = nil
    control.lock.unlock()
    if let newRate { enc.setBitRate(newRate) }
    var reencode = false
    if let newSize, enc.setMaxSize(newSize) { reencode = true }
    if wantKey { enc.forceKey = true; reencode = true }

    if lapk_retired(reader) != 0 || (now &- lastReplacedCheck >= idleFloor && lapk_replaced(reader) != 0) {
        lapk_close(reader)
        reader = openRing(until: now + goneAfter)
        lastFrameNo = 0  // a new ring counts from 1
    }
    if now &- lastReplacedCheck >= idleFloor { lastReplacedCheck = now }

    var f = lapk_frame()
    if now &- lastEncode >= minGap, lapk_acquire(reader, &f) != 0 {
        let w = Int(f.width), h = Int(f.height)
        if pool == nil || poolSize != (w, h) {
            pool = makePool(w, h, kCVPixelFormatType_32BGRA)
            poolSize = (w, h)
            if pool == nil { fail(5, "CVPixelBufferPoolCreate \(w)x\(h)") }
        }
        var pb: CVPixelBuffer?
        if CVPixelBufferPoolCreatePixelBuffer(nil, pool!, &pb) == kCVReturnSuccess, let pb {
            CVPixelBufferLockBaseAddress(pb, [])
            let copied = lapk_copy(reader, CVPixelBufferGetBaseAddress(pb), CVPixelBufferGetBytesPerRow(pb))
            CVPixelBufferUnlockBaseAddress(pb, [])
            if copied != 0 {
                if lastFrameNo != 0 && f.frame_no > lastFrameNo + 1 { skipped.add(Int(f.frame_no - lastFrameNo - 1)) }
                lastFrameNo = f.frame_no
                enc.encode(pb, ptsUs: ptsUs(f.capture_ns))
                lastBuffer = pb
                // After the call: building the session on the first frame takes
                // a few hundred ms, and the next pass should take the newest
                // frame rather than repeat this one.
                lastEncode = lapk_now_ns()
                lastFrameAt = now
                gotFirst = true
                continue
            }
        }
    }

    if !gotFirst {
        if now >= frameDeadline {
            fail(3, "no frame from the engine within \(waitMs)ms")
        }
    } else if reencode || now &- lastEncode >= idleFloor, let lastBuffer {
        // A static screen updates no texture; a viewer that joins or sheds a
        // frame still needs a picture, and a keyframe needs one at once.
        enc.encode(lastBuffer, ptsUs: ptsUs(now))
        lastEncode = lapk_now_ns()
        continue
    }

    if now &- lastFrameAt >= goneAfter {
        var st = lapk_stats()
        lapk_stats_read(reader, &st)
        if st.producer_alive == 0 { fail(6, "the engine (pid \(st.producer_pid)) that made the ring is gone") }
        lastFrameAt = now  // check again in goneAfter
    }
    usleep(now &- lastFrameAt < 100_000_000 ? 1_000 : 4_000)
}
