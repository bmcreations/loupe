// The H.264 encoder and scrcpy's video wire format, adapted from simcap's
// encoder.swift (bmcreations/simcap): one stdout track, no rotation, no remote
// track. Input is the ring's BGRA frame in an IOSurface-backed CVPixelBuffer.
// Everything here runs on the main loop's thread except annexB, which
// VideoToolbox calls on its own; writeLock keeps stdout's packets whole.

import CoreMedia
import CoreVideo
import Foundation
import VideoToolbox

let writeLock = NSLock()

func be64(_ v: UInt64) -> Data { withUnsafeBytes(of: v.bigEndian) { Data($0) } }
func be32(_ v: UInt32) -> Data { withUnsafeBytes(of: v.bigEndian) { Data($0) } }

let flagConfig: UInt64 = 1 << 63
let flagKey: UInt64 = 1 << 62
let startCode = Data([0, 0, 0, 1])

// scaledSize fits w x h inside maxSize on its longest edge, keeping the shape,
// with both sides a multiple of 8 as scrcpy's own encoder rounds them. With no
// cap it only crops an odd side to even, which H.264 needs.
func scaledSize(_ w: Int, _ h: Int, _ maxSize: Int) -> (Int, Int) {
    let long = max(w, h)
    guard maxSize > 0, long > maxSize else { return (w & ~1, h & ~1) }
    let f = Double(maxSize) / Double(long)
    func r8(_ v: Int) -> Int { max(8, Int((Double(v) * f / 8).rounded()) * 8) }
    return (r8(w), r8(h))
}

// makePool makes a pool of w x h buffers in format backed by IOSurfaces.
func makePool(_ w: Int, _ h: Int, _ format: OSType) -> CVPixelBufferPool? {
    let attrs: [CFString: Any] = [
        kCVPixelBufferPixelFormatTypeKey: format,
        kCVPixelBufferWidthKey: w,
        kCVPixelBufferHeightKey: h,
        kCVPixelBufferIOSurfacePropertiesKey: [:] as [CFString: Any],
    ]
    var pool: CVPixelBufferPool?
    guard CVPixelBufferPoolCreate(nil, nil, attrs as CFDictionary, &pool) == kCVReturnSuccess else { return nil }
    return pool
}

final class Encoder {
    let out: FileHandle
    let name: String
    let fps: Int
    let keyframeSecs: Int
    var bitRate: Int
    var maxSize: Int
    let flagMaxSize: Int
    var session: VTCompressionSession?
    var width = 0, height = 0        // the ring frame's
    var outWidth = 0, outHeight = 0  // the encoded picture's
    var scaler: VTPixelTransferSession?
    var scaledPool: CVPixelBufferPool?
    var headerSent = false
    var forceKey = true
    var lastPTS: Int64 = -1
    var frames = 0
    private var lastParams = Data()
    // Set from VideoToolbox's thread: packets written and whether the session
    // failed, for -check.
    let statLock = NSLock()
    private(set) var packets = 0
    private(set) var keyframes = 0
    private(set) var configs = 0
    private(set) var encodeErrors = 0
    private(set) var dropped = 0
    private(set) var lastError: OSStatus = 0

    init(out: FileHandle, name: String, fps: Int, keyframeSecs: Int, bitRate: Int, maxSize: Int) {
        self.out = out
        self.name = name
        self.fps = fps
        self.keyframeSecs = keyframeSecs
        self.bitRate = bitRate
        self.maxSize = maxSize
        self.flagMaxSize = maxSize
    }

    func write(_ data: Data) {
        writeLock.lock()
        defer { writeLock.unlock() }
        do { try out.write(contentsOf: data) } catch { exit(0) }  // the reader is gone
    }

    func packet(pts: UInt64, flags: UInt64, _ payload: Data) {
        write(be64(pts | flags) + be32(UInt32(payload.count)) + payload)
    }

    func annexB(_ sbuf: CMSampleBuffer) {
        guard let block = CMSampleBufferGetDataBuffer(sbuf), let fmt = CMSampleBufferGetFormatDescription(sbuf) else { return }
        let attachments = CMSampleBufferGetSampleAttachmentsArray(sbuf, createIfNecessary: false) as? [[CFString: Any]]
        let key = !(attachments?.first?[kCMSampleAttachmentKey_NotSync] as? Bool ?? false)
        let pts = UInt64(max(0, CMSampleBufferGetPresentationTimeStamp(sbuf).value))  // timescale is 1 MHz

        var nalLen: Int32 = 4
        if key {
            var params = Data()
            var count = 0
            CMVideoFormatDescriptionGetH264ParameterSetAtIndex(fmt, parameterSetIndex: 0, parameterSetPointerOut: nil,
                                                               parameterSetSizeOut: nil, parameterSetCountOut: &count,
                                                               nalUnitHeaderLengthOut: &nalLen)
            for i in 0..<count {
                var ptr: UnsafePointer<UInt8>?
                var size = 0
                CMVideoFormatDescriptionGetH264ParameterSetAtIndex(fmt, parameterSetIndex: i, parameterSetPointerOut: &ptr,
                                                                   parameterSetSizeOut: &size, parameterSetCountOut: nil,
                                                                   nalUnitHeaderLengthOut: nil)
                guard let ptr else { continue }
                params += startCode + Data(bytes: ptr, count: size)
            }
            if params != lastParams {
                lastParams = params
                packet(pts: 0, flags: flagConfig, params)
                statLock.lock(); configs += 1; statLock.unlock()
            }
        }

        var total = 0
        var raw: UnsafeMutablePointer<CChar>?
        guard CMBlockBufferGetDataPointer(block, atOffset: 0, lengthAtOffsetOut: nil, totalLengthOut: &total,
                                          dataPointerOut: &raw) == noErr, let raw else { return }
        var payload = Data(capacity: total)
        var off = 0
        let n = Int(nalLen)
        while off + n <= total {
            var len = 0
            for i in 0..<n { len = len << 8 | Int(UInt8(bitPattern: raw[off + i])) }
            off += n
            guard off + len <= total else { break }
            payload += startCode
            payload.append(UnsafeRawPointer(raw + off).assumingMemoryBound(to: UInt8.self), count: len)
            off += len
        }
        packet(pts: pts, flags: key ? flagKey : 0, payload)
        statLock.lock()
        packets += 1
        if key { keyframes += 1 }
        statLock.unlock()
    }

    // makeSession returns nil and the status when VideoToolbox refuses.
    func makeSession(_ w: Int, _ h: Int) -> OSStatus {
        var s: VTCompressionSession?
        let spec: [CFString: Any] = [kVTVideoEncoderSpecification_EnableLowLatencyRateControl: true]
        let st = VTCompressionSessionCreate(allocator: nil, width: Int32(w), height: Int32(h), codecType: kCMVideoCodecType_H264,
                                            encoderSpecification: spec as CFDictionary, imageBufferAttributes: nil,
                                            compressedDataAllocator: nil, outputCallback: nil, refcon: nil,
                                            compressionSessionOut: &s)
        guard st == noErr, let s else { return st == noErr ? -1 : st }
        let props: [CFString: Any] = [
            kVTCompressionPropertyKey_RealTime: true,
            kVTCompressionPropertyKey_AllowFrameReordering: false,
            kVTCompressionPropertyKey_ProfileLevel: kVTProfileLevel_H264_High_AutoLevel,
            kVTCompressionPropertyKey_ExpectedFrameRate: fps,
            kVTCompressionPropertyKey_AverageBitRate: bitRate,
            kVTCompressionPropertyKey_MaxKeyFrameIntervalDuration: Double(keyframeSecs),
        ]
        for (k, v) in props { VTSessionSetProperty(s, key: k, value: v as CFTypeRef) }
        VTCompressionSessionPrepareToEncodeFrames(s)
        session = s
        return noErr
    }

    // hardware is nil when VideoToolbox does not say: the low-latency encoder
    // answers kVTPropertyNotSupportedErr, and on Apple silicon it is the
    // hardware encoder.
    var hardware: Bool? {
        guard let s = session else { return nil }
        var v: CFTypeRef?
        let st = withUnsafeMutablePointer(to: &v) {
            VTSessionCopyProperty(s, key: kVTCompressionPropertyKey_UsingHardwareAcceleratedVideoEncoder,
                                  allocator: nil, valueOut: $0)
        }
        return st == noErr ? (v as? Bool ?? false) : nil
    }

    func makeScaler() {
        if let s = scaler { VTPixelTransferSessionInvalidate(s) }
        scaler = nil
        scaledPool = nil
        guard (outWidth, outHeight) != (width, height) else { return }
        var s: VTPixelTransferSession?
        guard VTPixelTransferSessionCreate(allocator: nil, pixelTransferSessionOut: &s) == noErr, let s else {
            fail(5, "VTPixelTransferSessionCreate")
        }
        VTSessionSetProperty(s, key: kVTPixelTransferPropertyKey_ScalingMode, value: kVTScalingMode_Normal)
        scaler = s
        guard let pool = makePool(outWidth, outHeight, kCVPixelFormatType_420YpCbCr8BiPlanarVideoRange) else {
            fail(5, "CVPixelBufferPoolCreate \(outWidth)x\(outHeight)")
        }
        scaledPool = pool
    }

    // The stream header needs dimensions, so it goes out with the first frame.
    func writeHeader(_ w: Int, _ h: Int) {
        var n = Data(name.utf8.prefix(63))
        n += Data(count: 64 - n.count)
        write(n + be32(0x6832_3634) + be32(UInt32(w)) + be32(UInt32(h)))  // "h264"
    }

    // ensureSession starts the session on the first frame and rebuilds it when
    // the frame's size changes, as a rotation does. The wire re-announces a
    // size only through the SPS, which the config packet carries.
    func ensureSession(_ w: Int, _ h: Int) {
        guard session == nil || w != width || h != height else { return }
        if let s = session {
            VTCompressionSessionCompleteFrames(s, untilPresentationTimeStamp: .invalid)
            VTCompressionSessionInvalidate(s)
            session = nil
        }
        width = w; height = h
        (outWidth, outHeight) = scaledSize(w, h, maxSize)
        if !headerSent {
            writeHeader(outWidth, outHeight)
            headerSent = true
        }
        makeScaler()
        let st = makeSession(outWidth, outHeight)
        if st != noErr { fail(5, "VTCompressionSessionCreate \(outWidth)x\(outHeight): \(st)") }
        forceKey = true
        log("\(name) \(w)x\(h) as \(outWidth)x\(outHeight) \(bitRate)bps \(fps)fps")
    }

    // encode submits one BGRA frame of the ring's size. ptsUs must rise.
    func encode(_ pixels: CVPixelBuffer, ptsUs: Int64) {
        ensureSession(CVPixelBufferGetWidth(pixels), CVPixelBufferGetHeight(pixels))
        var input = pixels
        if let scaler, let scaledPool {
            var out: CVPixelBuffer?
            guard CVPixelBufferPoolCreatePixelBuffer(nil, scaledPool, &out) == kCVReturnSuccess, let out,
                  VTPixelTransferSessionTransferImage(scaler, from: pixels, to: out) == noErr else { return }
            input = out
        }
        let pts = max(ptsUs, lastPTS + 1)
        lastPTS = pts
        let opts: [CFString: Any]? = forceKey ? [kVTEncodeFrameOptionKey_ForceKeyFrame: true] : nil
        forceKey = false
        frames += 1
        let st = VTCompressionSessionEncodeFrame(session!, imageBuffer: input,
                                                 presentationTimeStamp: CMTime(value: pts, timescale: 1_000_000),
                                                 duration: .invalid, frameProperties: opts as CFDictionary?,
                                                 infoFlagsOut: nil) { [self] st, _, sbuf in
            if st == noErr, let sbuf { annexB(sbuf); return }
            statLock.lock()
            if st == noErr { dropped += 1 } else { encodeErrors += 1; lastError = st }  // nil buffer: VT dropped it
            statLock.unlock()
        }
        if st != noErr {
            statLock.lock(); encodeErrors += 1; lastError = st; statLock.unlock()
        }
    }

    func flush() {
        if let s = session { VTCompressionSessionCompleteFrames(s, untilPresentationTimeStamp: .invalid) }
    }

    func setBitRate(_ bps: Int) {
        bitRate = bps
        guard let s = session else { return }
        let st = VTSessionSetProperty(s, key: kVTCompressionPropertyKey_AverageBitRate, value: bps as CFTypeRef)
        log("bitrate \(bps)bps\(st == noErr ? "" : " failed: \(st)")")
    }

    // setMaxSize changes the longest edge, 0 meaning the -maxsize flag's, and
    // rebuilds the session only when the encoded size would change. Returns
    // whether it did, so the caller re-encodes the last frame at once.
    func setMaxSize(_ px: Int) -> Bool {
        maxSize = px == 0 ? flagMaxSize : (flagMaxSize > 0 ? min(px, flagMaxSize) : px)
        guard session != nil else { return false }
        guard scaledSize(width, height, maxSize) != (outWidth, outHeight) else { return false }
        let (w, h) = (width, height)
        width = 0  // forces ensureSession to rebuild on the next frame
        ensureSession(w, h)
        log("maxsize \(maxSize): now \(outWidth)x\(outHeight)")
        return true
    }
}
