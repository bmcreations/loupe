
#if TARGET_OS_SIMULATOR
// Loaded only for an explicit test launch. The camera's normal global shim
// environment does not enable any of these hooks.
#import <UIKit/UIKit.h>
#import <LocalAuthentication/LocalAuthentication.h>
#import <notify.h>
#import <CoreMotion/CoreMotion.h>
#import <mach/mach_time.h>
#import <sys/socket.h>
#import <sys/un.h>
#import <unistd.h>
#import <stdatomic.h>

static NSLock *LHLock;
static NSOperationQueue *LHQueue;
static CMAccelerometerHandler LHHandler;
static AVAudioNodeTapBlock LHInput;
static AVAudioFormat *LHFormat;
static _Atomic(bool) LHActive;
static _Atomic(uint64_t) LHListenUntil;
static _Atomic(unsigned) LHWrite;
static _Atomic(short) LHOutput[8192];
static unsigned LHRead;

// Test apps using AVAudioEngine reserve the main mixer's output tap for
// playback. Never replace a running app tap or capture the Mac's system mix.
@implementation AVAudioEngine (LoupeHardware)
- (BOOL)lh_startAndReturnError:(NSError **)error {
    AVAudioMixerNode *mixer=self.mainMixerNode;
    BOOL ok=[self lh_startAndReturnError:error];
    if (ok && !objc_getAssociatedObject(mixer,@selector(lh_startAndReturnError:))) {
        @try {
            [mixer installTapOnBus:0 bufferSize:1024 format:nil block:^(AVAudioPCMBuffer *buffer,AVAudioTime *when){
                if (!atomic_load(&LHActive) || atomic_load(&LHListenUntil)<mach_absolute_time()) return;
                if (!buffer.floatChannelData || buffer.format.sampleRate<8000) return;
                unsigned write=atomic_load(&LHWrite);
                for (uint64_t n=0;n<buffer.frameLength*16000ULL;n+=(uint64_t)buffer.format.sampleRate) {
                    float value=buffer.floatChannelData[0][(n/16000)*buffer.stride];
                    atomic_store(&LHOutput[write++ % 8192],(short)(fmaxf(-1,fminf(value,1))*32767));
                }
                atomic_store(&LHWrite,write);
            }];
            objc_setAssociatedObject(mixer,@selector(lh_startAndReturnError:),@YES,OBJC_ASSOCIATION_RETAIN);
        } @catch (NSException *exception) { /* The app already owns this bus. */ }
    }
    return ok;
}
@end

// Test launches supply the input tap from the phone only. Do not fall back
// to the Mac microphone when the phone is silent or disconnected.
@implementation AVAudioInputNode (LoupeHardware)
- (void)lh_installTapOnBus:(AVAudioNodeBus)bus bufferSize:(AVAudioFrameCount)size
                    format:(AVAudioFormat *)format block:(AVAudioNodeTapBlock)block {
    AVAudioFormat *wanted=format ?: [self outputFormatForBus:bus];
    [LHLock lock];
    [LHInput release]; LHInput=[block copy];
    [LHFormat release]; LHFormat=[wanted retain];
    [LHLock unlock];
}
- (void)lh_removeTapOnBus:(AVAudioNodeBus)bus {
    [LHLock lock];
    [LHInput release]; LHInput=nil;
    [LHFormat release]; LHFormat=nil;
    [LHLock unlock];
}
@end

static BOOL LHMicrophone(NSData *pcm) {
    [LHLock lock];
    AVAudioNodeTapBlock callback=[[LHInput copy] autorelease];
    AVAudioFormat *format=[[LHFormat retain] autorelease];
    [LHLock unlock];
    if (!callback) return YES;
    if (format.sampleRate<=0 || !format.channelCount || !pcm.length || pcm.length%2) return NO;
    AVAudioFormat *wire=[[[AVAudioFormat alloc] initWithCommonFormat:AVAudioPCMFormatInt16
        sampleRate:16000 channels:1 interleaved:NO] autorelease];
    AVAudioPCMBuffer *inBuffer=[[[AVAudioPCMBuffer alloc] initWithPCMFormat:wire frameCapacity:(uint32_t)pcm.length/2] autorelease];
    inBuffer.frameLength=inBuffer.frameCapacity;
    memcpy(inBuffer.int16ChannelData[0],pcm.bytes,pcm.length);
    AVAudioConverter *converter=[[[AVAudioConverter alloc] initFromFormat:wire toFormat:format] autorelease];
    if (!converter) return NO;
    converter.primeMethod=AVAudioConverterPrimeMethod_None;
    AVAudioPCMBuffer *buffer=[[[AVAudioPCMBuffer alloc] initWithPCMFormat:format
        frameCapacity:(uint32_t)ceil(inBuffer.frameLength*format.sampleRate/16000)+32] autorelease];
    __block BOOL sent=NO;
    [converter convertToBuffer:buffer error:nil withInputFromBlock:^AVAudioBuffer *(AVAudioPacketCount count,AVAudioConverterInputStatus *status){
        if (sent) {*status=AVAudioConverterInputStatus_NoDataNow;return nil;}
        sent=YES; *status=AVAudioConverterInputStatus_HaveData;return inBuffer;
    }];
    if (buffer.frameLength) callback(buffer,[AVAudioTime timeWithHostTime:mach_absolute_time()]);
    return buffer.frameLength>0;
}

@interface LHAcceleration : CMAccelerometerData {
@public CMAcceleration value;
    NSTimeInterval time;
}
@end
@implementation LHAcceleration
- (CMAcceleration)acceleration { return value; }
- (NSTimeInterval)timestamp { return time; }
@end
static LHAcceleration *LHLatest;

@implementation CMMotionManager (LoupeHardware)
- (BOOL)lh_isAccelerometerAvailable { return YES; }
- (BOOL)lh_isAccelerometerActive { return LHQueue!=nil; }
- (void)lh_startAccelerometerUpdatesToQueue:(NSOperationQueue *)queue withHandler:(CMAccelerometerHandler)handler {
    [LHLock lock];
    [LHHandler release]; LHHandler=[handler copy];
    [LHQueue release]; LHQueue=[queue retain];
    [LHLock unlock];
}
- (void)lh_startAccelerometerUpdates { [self startAccelerometerUpdatesToQueue:NSOperationQueue.mainQueue withHandler:^(CMAccelerometerData *d,NSError *e){}]; }
- (void)lh_stopAccelerometerUpdates {
    [LHLock lock];
    [LHHandler release]; LHHandler=nil;
    [LHQueue release]; LHQueue=nil;
    [LHLatest release]; LHLatest=nil;
    [LHLock unlock];
}
- (CMAccelerometerData *)lh_accelerometerData {
    [LHLock lock];
    LHAcceleration *d=[[LHLatest retain] autorelease];
    [LHLock unlock]; return d;
}
@end

// This observer exists only in an explicitly launched simulator test app.
// The OS still evaluates the policy. Never export the reason, reply or context.
// A second simultaneous evaluation makes a simulator-wide match ambiguous.
static NSMutableSet *LHEvaluations;
static NSString *LHPending;
static LAContext *LHPendingContext; // Identity only. Never retain or message the context.
static NSTimeInterval LHDeadline;
static BOOL LHForeground;
static void LHClearPrompt(void) {
    [LHPending release];
    LHPending=nil;
    LHPendingContext=nil;
}

@implementation LAContext (LoupeSimulatorRequests)
- (void)lh_invalidate {
    @synchronized (LHEvaluations) {
        if (self==LHPendingContext) LHClearPrompt();
    }
    [self lh_invalidate];
}
- (void)lh_evaluatePolicy:(LAPolicy)policy localizedReason:(NSString *)reason
                    reply:(void (^)(BOOL, NSError *))reply {
    NSString *nonce=NSUUID.UUID.UUIDString;
    @synchronized (LHEvaluations) {
        LHClearPrompt();
        if (LHForeground && LHEvaluations.count==0 && !self.interactionNotAllowed &&
            (policy==LAPolicyDeviceOwnerAuthenticationWithBiometrics || policy==LAPolicyDeviceOwnerAuthentication)) {
            LHPending=[nonce copy];
            LHPendingContext=self;
            LHDeadline=NSProcessInfo.processInfo.systemUptime + 30;
        }
        [LHEvaluations addObject:nonce];
    }
    [self lh_evaluatePolicy:policy localizedReason:reason reply:^(BOOL ok, NSError *error) {
        @synchronized (LHEvaluations) {
            [LHEvaluations removeObject:nonce];
            if ([nonce isEqual:LHPending]) LHClearPrompt();
        }
        reply(ok,error);
    }];
}
@end

static NSDictionary *LHBiometry(NSDictionary *request) {
    @synchronized (LHEvaluations) {
        NSTimeInterval now=NSProcessInfo.processInfo.systemUptime;
        if (!LHForeground || now>=LHDeadline) LHClearPrompt();
        if ([request[@"action"] isEqual:@"confirmBiometric"]) {
            if (!LHPending || ![LHPending isEqual:request[@"requestID"]]) return nil;
            LHClearPrompt();
            // Same simulated input as Loupe's manual button, consumed in the
            // test app so a delayed simctl launch cannot hit the next dialog.
            notify_post("com.apple.BiometricKit_Sim.pearl.match");
            notify_post("com.apple.BiometricKit_Sim.fingerTouch.match");
        }
        return @{@"ok":@YES, @"pid":@(getpid()), @"requestID":LHPending ?: @""};
    }
}

static NSDictionary *LHRequest(NSDictionary *request) {
    NSString *action=request[@"action"];
    // System authentication UI can temporarily resign active without
    // backgrounding the test app. Sensor reads still require active status.
    if ([action isEqual:@"biometricStatus"] || [action isEqual:@"confirmBiometric"]) return LHBiometry(request);
    if (!atomic_load(&LHActive)) {
        @synchronized (LHEvaluations) {
            if (![action isEqual:@"ready"] || !LHForeground) return nil;
        }
    }
    NSMutableDictionary *reply=[@{@"ok":@YES,@"pid":@(getpid())} mutableCopy];
    [reply autorelease];
    if ([action isEqual:@"audio"]) {
        mach_timebase_info_data_t info; mach_timebase_info(&info);
        uint64_t now=mach_absolute_time();
        if (atomic_load(&LHListenUntil)<now) LHRead=atomic_load(&LHWrite);
        atomic_store(&LHListenUntil,now+500000000ULL*info.denom/info.numer);
        for(int i=0;i<12 && atomic_load(&LHWrite)-LHRead<960;i++) usleep(5000);
        unsigned write=atomic_load(&LHWrite);
        unsigned count=MIN(write-LHRead,2048U);
        if (count) {
            short samples[2048];
            for(unsigned i=0;i<count;i++) samples[i]=atomic_load(&LHOutput[(write-count+i)%8192]);
            reply[@"pcm"]=[[NSData dataWithBytes:samples length:count*2] base64EncodedStringWithOptions:0];
        }
        LHRead=write;
    } else if ([action isEqual:@"stop.audio"]) atomic_store(&LHListenUntil,0);
    else if ([action isEqual:@"microphone"]) {
        NSData *data=[[[NSData alloc] initWithBase64EncodedString:request[@"pcm"] options:0] autorelease];
        if (!LHMicrophone(data)) return nil;
    } else if ([action isEqual:@"motion"]) {
        NSArray *v=request[@"values"];
        if (v.count!=3) return nil;
        LHAcceleration *d=[[[LHAcceleration alloc] init] autorelease];
        d->value=(CMAcceleration){[v[0] doubleValue]/-9.80665,[v[1] doubleValue]/-9.80665,[v[2] doubleValue]/-9.80665};
        d->time=NSProcessInfo.processInfo.systemUptime;
        [LHLock lock];
        [LHLatest release];LHLatest=[d retain];
        CMAccelerometerHandler callback=[[LHHandler copy] autorelease];
        if(callback && LHQueue.operationCount<2) [LHQueue addOperationWithBlock:^{if (atomic_load(&LHActive)) callback(d,nil);}];
        [LHLock unlock];
    } else if ([action isEqual:@"stop.motion"]) {
        [LHLock lock];[LHLatest release];LHLatest=nil;[LHLock unlock];
    }
    return reply;
}

static void LHServe(int listener) {
    for (;;) @autoreleasepool {
        int fd=accept(listener,NULL,NULL);
        if(fd<0) break;
        int yes=1;
        struct timeval limit={0,300000};
        setsockopt(fd,SOL_SOCKET,SO_NOSIGPIPE,&yes,sizeof(yes));
        setsockopt(fd,SOL_SOCKET,SO_RCVTIMEO,&limit,sizeof(limit));
        setsockopt(fd,SOL_SOCKET,SO_SNDTIMEO,&limit,sizeof(limit));
        char buf[16384];size_t n=0;
        while(n<sizeof(buf)) {
            ssize_t got=read(fd,buf+n,sizeof(buf)-n);
            if(got<=0) break;
            n+=got;
            if(buf[n-1]=='\n') break;
        }
        @try {
            NSDictionary *request=[NSJSONSerialization JSONObjectWithData:[NSData dataWithBytes:buf length:n] options:0 error:NULL];
            NSDictionary *reply=LHRequest(request) ?: @{};
            NSData *out=[NSJSONSerialization dataWithJSONObject:reply options:0 error:NULL];
            size_t sent=0;
            while(sent<out.length) {
                ssize_t wrote=write(fd,(const char *)out.bytes+sent,out.length-sent);
                if(wrote<=0) break;
                sent+=wrote;
            }
        } @catch (NSException *exception) {}
        close(fd);
    }
    close(listener);
}

__attribute__((constructor)) static void LHInstall(void) {
    @autoreleasepool {
        const char *path=getenv("LOUPE_TEST_SOCKET");
        if(!path || !getenv("LOUPE_TEST_BUNDLE") ||
            ![NSBundle.mainBundle.bundleIdentifier isEqual:NSProcessInfo.processInfo.environment[@"LOUPE_TEST_BUNDLE"]]) return;
        struct sockaddr_un address={.sun_family=AF_UNIX};
        if(strlcpy(address.sun_path,path,sizeof(address.sun_path))>=sizeof(address.sun_path))return;
        int fd=socket(AF_UNIX,SOCK_STREAM,0);
        if(fd<0)return;
        if(bind(fd,(struct sockaddr *)&address,sizeof(address)) || listen(fd,8)){close(fd);return;}
        LHLock=[NSLock new];
        LHEvaluations=[NSMutableSet new];
        LCSwap(LAContext.class,@selector(invalidate),@selector(lh_invalidate));
        LCSwap(LAContext.class,@selector(evaluatePolicy:localizedReason:reply:),@selector(lh_evaluatePolicy:localizedReason:reply:));
        NSNotificationCenter *center=NSNotificationCenter.defaultCenter;
        [center addObserverForName:UIApplicationDidBecomeActiveNotification object:nil queue:nil usingBlock:^(NSNotification *note){
            @synchronized (LHEvaluations) { LHForeground=YES; }
            atomic_store(&LHActive,true);
        }];
        [center addObserverForName:UIApplicationDidEnterBackgroundNotification object:nil queue:nil usingBlock:^(NSNotification *note){
            @synchronized (LHEvaluations) { LHForeground=NO; LHClearPrompt(); }
        }];
        [center addObserverForName:UIApplicationWillResignActiveNotification object:nil queue:nil usingBlock:^(NSNotification *note){
            atomic_store(&LHActive,false); atomic_store(&LHListenUntil,0);
        }];
        LCSwap(AVAudioEngine.class,@selector(startAndReturnError:),@selector(lh_startAndReturnError:));
        LCSwap(AVAudioInputNode.class,@selector(installTapOnBus:bufferSize:format:block:),@selector(lh_installTapOnBus:bufferSize:format:block:));
        LCSwap(AVAudioInputNode.class,@selector(removeTapOnBus:),@selector(lh_removeTapOnBus:));
        Class motion=CMMotionManager.class;
        LCSwap(motion,@selector(isAccelerometerAvailable),@selector(lh_isAccelerometerAvailable));
        LCSwap(motion,@selector(isAccelerometerActive),@selector(lh_isAccelerometerActive));
        LCSwap(motion,@selector(startAccelerometerUpdatesToQueue:withHandler:),@selector(lh_startAccelerometerUpdatesToQueue:withHandler:));
        LCSwap(motion,@selector(startAccelerometerUpdates),@selector(lh_startAccelerometerUpdates));
        LCSwap(motion,@selector(stopAccelerometerUpdates),@selector(lh_stopAccelerometerUpdates));
        LCSwap(motion,@selector(accelerometerData),@selector(lh_accelerometerData));
        dispatch_async(dispatch_get_global_queue(QOS_CLASS_USER_INITIATED,0),^{LHServe(fd);});
    }
}
#endif
