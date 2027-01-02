// Screenshots and the live stream, both drawn by the app itself: its window is
// hidden, so there is nothing on a display to capture.
#import "iosapp.h"
#import <CoreMedia/CoreMedia.h>
#import <CoreVideo/CoreVideo.h>
#import <VideoToolbox/VideoToolbox.h>
#import <poll.h>

// One instance draws and encodes a 3x frame in 12 ms on an M5 Pro, no slower
// than a 2x one, and that leaves room at 60 a second. TestGateStreamCost checks it.
static _Atomic double streamScale = kScale, streamFPS = 60;
void setStreamScale(double scale) { streamScale = MIN(MAX(scale, 1), kScale); }
void setStreamMaxFPS(double fps) { streamFPS = MIN(MAX(fps, 1), 60); }

static _Thread_local BOOL drawing; // the app draws images on other threads too

// UIKit hands over the window's picture as sRGB with an extended range.
// CoreGraphics converts that to plain sRGB, which changes no 8-bit value and
// takes nine tenths of a capture, so the picture gets the plain label first.
static void drawPlain(CGContextRef c, CGRect rect, CGImageRef image) {
    CGColorSpaceRef given = drawing && image ? CGImageGetColorSpace(image) : NULL; // a mask has none
    CFStringRef name = given ? CGColorSpaceCopyName(given) : NULL;
    CGImageRef plain = NULL;
    if (name && CFEqual(name, kCGColorSpaceExtendedSRGB)) {
        CGColorSpaceRef space = CGColorSpaceCreateWithName(kCGColorSpaceSRGB);
        plain = CGImageCreateCopyWithColorSpace(image, space);
        CGColorSpaceRelease(space);
    }
    if (name) CFRelease(name);
    CGContextDrawImage(c, rect, plain ?: image);
    CGImageRelease(plain);
}
__attribute__((used, section("__DATA,__interpose"))) static struct { const void *with, *what; } drawImage = {(const void *)drawPlain, (const void *)CGContextDrawImage};

static void drawWindows(void) {
    drawing = YES;
    for (UIWindow *w in appWindows()) [w drawViewHierarchyInRect:w.bounds afterScreenUpdates:YES];
    drawing = NO;
}

NSData *screenshotPNG(void) {
    UIGraphicsImageRendererFormat *format = [UIGraphicsImageRendererFormat preferredFormat];
    format.scale = kScale;
    format.opaque = NO; // YES drops the alpha of a clear overlay window, which then covers the app in black
    format.preferredRange = UIGraphicsImageRendererFormatRangeStandard;
    UIGraphicsImageRenderer *renderer = [[UIGraphicsImageRenderer alloc] initWithSize:CGSizeMake(kWidth, kHeight) format:format];
    return [renderer PNGDataWithActions:^(UIGraphicsImageRendererContext *c) { drawWindows(); }];
}

#pragma mark - Timing

typedef struct { double total; int frames; } Timing;
static Timing captureTime, encodeTime;

static void record(Timing *t, double seconds) {
    @synchronized(NSProcessInfo.processInfo) { t->total += seconds * 1000; t->frames++; }
}

static NSDictionary *summary(Timing t) { return @{@"frames": @(t.frames), @"mean": @(t.frames ? t.total / t.frames : 0)}; }

// streamStats covers the time since the last call, in milliseconds. A capture
// runs on the main thread, so its time is also time the app is blocked.
NSDictionary *streamStats(void) {
    @synchronized(NSProcessInfo.processInfo) {
        NSDictionary *out = @{@"capture": summary(captureTime), @"encode": summary(encodeTime)};
        captureTime = encodeTime = (Timing){0};
        return out;
    }
}

#pragma mark - Stream

static CVPixelBufferRef capture(CVPixelBufferPoolRef pool, double scale) {
    CVPixelBufferRef buffer = NULL;
    if (CVPixelBufferPoolCreatePixelBuffer(NULL, pool, &buffer)) return NULL;
    CVPixelBufferLockBaseAddress(buffer, 0);
    size_t height = CVPixelBufferGetHeight(buffer);
    CGColorSpaceRef space = CGColorSpaceCreateWithName(kCGColorSpaceSRGB);
    CGContextRef c = CGBitmapContextCreate(CVPixelBufferGetBaseAddress(buffer), CVPixelBufferGetWidth(buffer), height, 8,
                                           CVPixelBufferGetBytesPerRow(buffer), space, kCGImageAlphaPremultipliedFirst | kCGBitmapByteOrder32Little);
    CGColorSpaceRelease(space);
    CGContextClearRect(c, CGRectMake(0, 0, CVPixelBufferGetWidth(buffer), height)); // the pool reuses buffers
    CGContextTranslateCTM(c, 0, height);
    CGContextScaleCTM(c, scale, -scale);
    dispatch_sync(dispatch_get_main_queue(), ^{
        @autoreleasepool {
            double start = CACurrentMediaTime();
            UIGraphicsPushContext(c);
            drawWindows();
            UIGraphicsPopContext();
            record(&captureTime, CACurrentMediaTime() - start);
        }
    });
    CGContextRelease(c);
    CVPixelBufferUnlockBaseAddress(buffer, 0);
    return buffer;
}

static BOOL samePixels(CVPixelBufferRef a, CVPixelBufferRef b) {
    if (!a || !b) return NO;
    CVPixelBufferLockBaseAddress(a, kCVPixelBufferLock_ReadOnly);
    CVPixelBufferLockBaseAddress(b, kCVPixelBufferLock_ReadOnly);
    BOOL same = !memcmp(CVPixelBufferGetBaseAddress(a), CVPixelBufferGetBaseAddress(b), CVPixelBufferGetDataSize(a));
    CVPixelBufferUnlockBaseAddress(a, kCVPixelBufferLock_ReadOnly);
    CVPixelBufferUnlockBaseAddress(b, kCVPixelBufferLock_ReadOnly);
    return same;
}

static void append32(NSMutableData *d, uint32_t v) { v = CFSwapInt32HostToBig(v); [d appendBytes:&v length:4]; }
static void append64(NSMutableData *d, uint64_t v) { v = CFSwapInt64HostToBig(v); [d appendBytes:&v length:8]; }

// annexB rewrites the encoder's length-prefixed units with start codes, with
// the parameter sets in front of a keyframe.
static NSData *annexB(CMSampleBufferRef sample, BOOL key) {
    static const char start[4] = {0, 0, 0, 1};
    NSMutableData *out = [NSMutableData new];
    if (key) {
        CMFormatDescriptionRef format = CMSampleBufferGetFormatDescription(sample);
        size_t count = 0;
        CMVideoFormatDescriptionGetH264ParameterSetAtIndex(format, 0, NULL, NULL, &count, NULL);
        for (size_t i = 0; i < count; i++) {
            const uint8_t *set;
            size_t size;
            if (CMVideoFormatDescriptionGetH264ParameterSetAtIndex(format, i, &set, &size, NULL, NULL)) return nil;
            [out appendBytes:start length:4];
            [out appendBytes:set length:size];
        }
    }
    CMBlockBufferRef block = CMSampleBufferGetDataBuffer(sample);
    NSMutableData *units = [NSMutableData dataWithLength:CMBlockBufferGetDataLength(block)];
    if (CMBlockBufferCopyDataBytes(block, 0, units.length, units.mutableBytes)) return nil;
    for (size_t at = 0; at + 4 <= units.length;) {
        uint32_t size;
        memcpy(&size, units.bytes + at, 4);
        size = CFSwapInt32BigToHost(size);
        at += 4;
        if (size > units.length - at) return nil;
        [out appendBytes:start length:4];
        [out appendBytes:units.bytes + at length:size];
        at += size;
    }
    return out;
}

static VTCompressionSessionRef makeEncoder(int width, int height, int kbps, double fps) {
    VTCompressionSessionRef session = NULL;
    NSDictionary *spec = @{(id)kVTVideoEncoderSpecification_EnableLowLatencyRateControl: @YES};
    if (VTCompressionSessionCreate(NULL, width, height, kCMVideoCodecType_H264, (__bridge CFDictionaryRef)spec, NULL, NULL, NULL, NULL, &session)) return NULL;
    NSDictionary *properties = @{
        (id)kVTCompressionPropertyKey_RealTime: @YES,
        (id)kVTCompressionPropertyKey_AllowFrameReordering: @NO,
        (id)kVTCompressionPropertyKey_ProfileLevel: (id)kVTProfileLevel_H264_High_AutoLevel,
        (id)kVTCompressionPropertyKey_AverageBitRate: @(kbps * 1000),
        (id)kVTCompressionPropertyKey_ExpectedFrameRate: @(fps),
        (id)kVTCompressionPropertyKey_MaxKeyFrameInterval: @100000,
        (id)kVTCompressionPropertyKey_ColorPrimaries: (id)kCVImageBufferColorPrimaries_ITU_R_709_2,
        (id)kVTCompressionPropertyKey_TransferFunction: (id)kCVImageBufferTransferFunction_ITU_R_709_2,
        (id)kVTCompressionPropertyKey_YCbCrMatrix: (id)kCVImageBufferYCbCrMatrix_ITU_R_709_2,
    };
    VTSessionSetProperties(session, (__bridge CFDictionaryRef)properties);
    VTCompressionSessionPrepareToEncodeFrames(session);
    return session;
}

// keyRequested reads whatever the viewer has sent without waiting for more.
// The connection's end shows as *open going false.
static BOOL keyRequested(int fd, BOOL *open) {
    BOOL key = NO;
    struct pollfd p = {.fd = fd, .events = POLLIN};
    while (poll(&p, 1, 0) > 0) {
        char bytes[256];
        ssize_t n = read(fd, bytes, sizeof bytes);
        if (n <= 0) { *open = NO; return NO; }
        if (memmem(bytes, n, "key", 3)) key = YES;
    }
    return key;
}

static _Atomic double wokenAt;
void wakeStream(void) { wokenAt = CACurrentMediaTime(); }

// serveStream sends frames until the viewer goes. A screen that has not
// changed sends nothing, and after half a second without a change or any
// input is looked at ten times a second.
void serveStream(int fd, FILE *in, int kbps) {
    double scale = streamScale;
    int width = (int)(kWidth * scale) & ~1, height = (int)(kHeight * scale) & ~1;
    NSDictionary *attributes = @{(id)kCVPixelBufferPixelFormatTypeKey: @(kCVPixelFormatType_32BGRA), (id)kCVPixelBufferWidthKey: @(width),
                                 (id)kCVPixelBufferHeightKey: @(height), (id)kCVPixelBufferIOSurfacePropertiesKey: @{}};
    CVPixelBufferPoolRef pool = NULL;
    VTCompressionSessionRef encoder = makeEncoder(width, height, kbps, streamFPS);
    if (!encoder || CVPixelBufferPoolCreate(NULL, NULL, (__bridge CFDictionaryRef)attributes, &pool)) {
        sendAll(fd, "error no encoder\n", 17);
        if (encoder) CFRelease(encoder);
        return;
    }
    sendAll(fd, "ok stream h264\n", 15);

    __block CVPixelBufferRef last = NULL;
    __block BOOL open = YES;
    BOOL wantKey = YES;
    double began = CACurrentMediaTime(), start = began, changed = began, next = began;
    while (open) @autoreleasepool {
        double now = CACurrentMediaTime(), due = MAX(next, now);
        while (now < due && (wokenAt < start || due - now < 1 / streamFPS)) {
            usleep((useconds_t)(MIN(due - now, 0.01) * 1e6));
            now = CACurrentMediaTime();
        }
        next = MIN(due, now) + (now - MAX(changed, wokenAt) > 0.5 ? 0.1 : 1 / streamFPS);

        BOOL stillOpen = YES;
        if (keyRequested(fd, &stillOpen)) wantKey = YES;
        if (!stillOpen) break;
        start = CACurrentMediaTime();
        CVPixelBufferRef frame = capture(pool, scale);
        if (!frame) break;
        BOOL same = samePixels(frame, last);
        if (!same) changed = start;
        if (same && !wantKey) { CVPixelBufferRelease(frame); continue; }
        if (last) CVPixelBufferRelease(last);
        last = frame;

        double encodeStart = CACurrentMediaTime();
        NSDictionary *options = wantKey ? @{(id)kVTEncodeFrameOptionKey_ForceKeyFrame: @YES} : nil;
        int64_t at = (int64_t)((start - began) * 1e6);
        CMTime stamp = CMTimeMake(at, 1000000);
        OSStatus status = VTCompressionSessionEncodeFrameWithOutputHandler(encoder, frame, stamp, kCMTimeInvalid, (__bridge CFDictionaryRef)options, NULL,
            ^(OSStatus result, VTEncodeInfoFlags flags, CMSampleBufferRef sample) {
                double took = CACurrentMediaTime() - encodeStart;
                if (!result && sample) {
                    record(&encodeTime, took);
                    CFArrayRef list = CMSampleBufferGetSampleAttachmentsArray(sample, false);
                    BOOL key = !list || !CFDictionaryContainsKey(CFArrayGetValueAtIndex(list, 0), kCMSampleAttachmentKey_NotSync);
                    NSData *unit = annexB(sample, key);
                    NSMutableData *packet = [NSMutableData new];
                    append32(packet, (uint32_t)(4 + 4 + 8 + 4 + 1 + unit.length));
                    append32(packet, width);
                    append32(packet, height);
                    append64(packet, at);
                    append32(packet, (uint32_t)(took * 1e6));
                    [packet appendBytes:&(uint8_t){key} length:1];
                    if (unit) [packet appendData:unit];
                    if (!unit || !sendAll(fd, packet.bytes, packet.length)) open = NO;
                }
            });
        if (status) break;
        // One frame at a time: the next capture must not queue behind this one.
        VTCompressionSessionCompleteFrames(encoder, kCMTimeInvalid);
        wantKey = NO;
    }
    if (last) CVPixelBufferRelease(last);
    VTCompressionSessionInvalidate(encoder);
    CFRelease(encoder);
    CVPixelBufferPoolRelease(pool);
}
