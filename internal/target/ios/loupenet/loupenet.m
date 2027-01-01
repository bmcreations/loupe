// Only the selected simulator debug process loads this library. Traffic in
// WebKit's networking process and the background transfer daemon is outside it.
#import <Foundation/Foundation.h>
#import <CFNetwork/CFNetwork.h>
#include <dns_sd.h>
#import <Network/Network.h>
#import <SystemConfiguration/SystemConfiguration.h>
#include <fcntl.h>
#include <netdb.h>
#include <stdatomic.h>
#include <sys/uio.h>
#include "addresses.h"

#if !TARGET_OS_SIMULATOR
#error loupenet is simulator only
#endif

#define INTERPOSE(fn) __attribute__((used, section("__DATA,__interpose"))) \
    static const struct { const void *replacement, *original; } pair_##fn = {ln_##fn, fn}

static atomic_bool offline;
static bool remotePeer(int fd) {
    struct sockaddr_storage addr;
    socklen_t len = sizeof addr;
    int saved = errno;
    bool ok = getpeername(fd, (struct sockaddr *)&addr, &len) == 0;
    errno = saved;
    return ok && remoteAddress((struct sockaddr *)&addr, len);
}

static int denied(void) {
    errno = ENETUNREACH;
    return -1;
}

static int ln_connect(int fd, const struct sockaddr *addr, socklen_t len) {
    if (offline && remoteAddress(addr, len)) return denied();
    return connect(fd, addr, len);
}
INTERPOSE(connect);

static int ln_connectx(int fd, const sa_endpoints_t *ep, sae_associd_t aid, unsigned flags,
                       const struct iovec *iov, unsigned n, size_t *sent, sae_connid_t *cid) {
    if (offline && ep && remoteAddress(ep->sae_dstaddr, ep->sae_dstaddrlen)) return denied();
    return connectx(fd, ep, aid, flags, iov, n, sent, cid);
}
INTERPOSE(connectx);

static ssize_t ln_sendto(int fd, const void *data, size_t n, int flags,
                         const struct sockaddr *addr, socklen_t len) {
    if (offline && (addr ? remoteAddress(addr, len) : remotePeer(fd))) return denied();
    return sendto(fd, data, n, flags, addr, len);
}
INTERPOSE(sendto);

static ssize_t ln_sendmsg(int fd, const struct msghdr *msg, int flags) {
    if (offline && msg && (msg->msg_name ? remoteAddress(msg->msg_name, msg->msg_namelen) : remotePeer(fd))) return denied();
    return sendmsg(fd, msg, flags);
}
INTERPOSE(sendmsg);

static ssize_t ln_send(int fd, const void *data, size_t n, int flags) {
    if (offline && remotePeer(fd)) return denied();
    return send(fd, data, n, flags);
}
INTERPOSE(send);

static ssize_t ln_write(int fd, const void *data, size_t n) {
    if (offline && remotePeer(fd)) return denied();
    return write(fd, data, n);
}
INTERPOSE(write);

static ssize_t ln_writev(int fd, const struct iovec *iov, int n) {
    if (offline && remotePeer(fd)) return denied();
    return writev(fd, iov, n);
}
INTERPOSE(writev);

static bool localName(const char *name) {
    if (!name || !strcasecmp(name,"localhost") || !strcasecmp(name,"localhost.")) return true;
    struct sockaddr_in v4 = {.sin_family = AF_INET};
    struct sockaddr_in6 v6 = {.sin6_family = AF_INET6};
    if (inet_pton(AF_INET, name, &v4.sin_addr)) return !remoteAddress((struct sockaddr *)&v4, sizeof v4);
    if (inet_pton(AF_INET6, name, &v6.sin6_addr)) return !remoteAddress((struct sockaddr *)&v6, sizeof v6);
    return false;
}

static int ln_getaddrinfo(const char *name, const char *port, const struct addrinfo *hints, struct addrinfo **result) {
    if (offline && !localName(name)) return EAI_NONAME;
    return getaddrinfo(name, port, hints, result);
}
INTERPOSE(getaddrinfo);

static struct hostent *ln_gethostbyname(const char *name) {
    if (offline && !localName(name)) { h_errno = HOST_NOT_FOUND; return NULL; }
    return gethostbyname(name);
}
INTERPOSE(gethostbyname);

static struct hostent *ln_gethostbyname2(const char *name, int family) {
    if (offline && !localName(name)) { h_errno = HOST_NOT_FOUND; return NULL; }
    return gethostbyname2(name, family);
}
INTERPOSE(gethostbyname2);

static DNSServiceErrorType ln_DNSServiceGetAddrInfo(DNSServiceRef *ref, DNSServiceFlags flags,
        uint32_t interface, DNSServiceProtocol protocol, const char *name,
        DNSServiceGetAddrInfoReply callback, void *context) {
    if (offline && !localName(name)) return kDNSServiceErr_NoSuchName;
    return DNSServiceGetAddrInfo(ref, flags, interface, protocol, name, callback, context);
}
INTERPOSE(DNSServiceGetAddrInfo);

// CFHost can start an asynchronous lookup without calling getaddrinfo.
static Boolean ln_CFHostStartInfoResolution(CFHostRef host, CFHostInfoType info, CFStreamError *error) {
    if (offline && info == kCFHostAddresses) {
        NSArray *names = (__bridge NSArray *)CFHostGetNames(host, NULL);
        for (NSString *name in names) {
            if (localName(name.UTF8String)) continue;
            if (error) *error = (CFStreamError){kCFStreamErrorDomainNetDB, EAI_NONAME};
            return false;
        }
    }
    return CFHostStartInfoResolution(host, info, error);
}
INTERPOSE(CFHostStartInfoResolution);

// Keep each observer on its original queue. The framework retains its
// callback, so the registry can hold weak references and skip cancelled work.
@interface LNObserver : NSObject
@property dispatch_queue_t queue;
@property nw_path_t path;
@property(copy) nw_path_monitor_update_handler_t handler;
@property SCNetworkReachabilityCallBack callback;
@property SCNetworkReachabilityContext context;
@property id loop;
@property id mode;
@end
@implementation LNObserver
- (void)dealloc {
    if (_context.release) _context.release(_context.info);
}
@end

static NSMapTable *observers;
static LNObserver *observer(id key) {
    @synchronized(observers) {
        LNObserver *item = [observers objectForKey:key];
        if (!item) {
            item = [LNObserver new];
            [observers setObject:item forKey:key];
        }
        return item;
    }
}

static nw_path_status_t ln_nw_path_get_status(nw_path_t path) {
    return offline ? nw_path_status_unsatisfied : nw_path_get_status(path);
}
INTERPOSE(nw_path_get_status);

static void ln_nw_path_monitor_set_queue(nw_path_monitor_t m, dispatch_queue_t queue) {
    observer(m).queue = queue;
    nw_path_monitor_set_queue(m, queue);
}
INTERPOSE(nw_path_monitor_set_queue);

static void ln_nw_path_monitor_set_update_handler(nw_path_monitor_t m, nw_path_monitor_update_handler_t handler) {
    LNObserver *item = observer(m);
    item.handler = handler;
    nw_path_monitor_set_update_handler(m, ^(nw_path_t p) {
        item.path = p;
        handler(p);
    });
}
INTERPOSE(nw_path_monitor_set_update_handler);

static void ln_nw_path_monitor_cancel(nw_path_monitor_t m) {
    @synchronized(observers) { [observers removeObjectForKey:m]; }
    nw_path_monitor_cancel(m);
}
INTERPOSE(nw_path_monitor_cancel);

static Boolean ln_SCNetworkReachabilityGetFlags(SCNetworkReachabilityRef r, SCNetworkReachabilityFlags *flags) {
    if (offline && flags) { *flags = 0; return true; }
    return SCNetworkReachabilityGetFlags(r, flags);
}
INTERPOSE(SCNetworkReachabilityGetFlags);

static void reachUpdate(SCNetworkReachabilityRef r, SCNetworkReachabilityFlags flags, void *info) {
    LNObserver *item = (__bridge LNObserver *)info;
    item.callback(r, offline ? 0 : flags, item.context.info);
}

static Boolean ln_SCNetworkReachabilitySetCallback(SCNetworkReachabilityRef r,
        SCNetworkReachabilityCallBack cb, SCNetworkReachabilityContext *ctx) {
    id key = (__bridge id)r;
    LNObserver *item = [LNObserver new];
    item.callback = cb;
    if (ctx && cb) {
        SCNetworkReachabilityContext copy = *ctx;
        if (copy.retain) copy.info = (void *)copy.retain(copy.info);
        item.context = copy;
    }
    SCNetworkReachabilityContext wrapper = {0, (__bridge void *)item, CFRetain, CFRelease, NULL};
    if (!SCNetworkReachabilitySetCallback(r, cb ? reachUpdate : NULL, cb ? &wrapper : NULL)) return false;
    @synchronized(observers) {
        LNObserver *old = [observers objectForKey:key];
        item.queue = old.queue;
        item.loop = old.loop;
        item.mode = old.mode;
        [observers setObject:item forKey:key];
    }
    return true;
}
INTERPOSE(SCNetworkReachabilitySetCallback);

static Boolean ln_SCNetworkReachabilitySetDispatchQueue(SCNetworkReachabilityRef r, dispatch_queue_t queue) {
    if (!SCNetworkReachabilitySetDispatchQueue(r, queue)) return false;
    observer((__bridge id)r).queue = queue;
    return true;
}
INTERPOSE(SCNetworkReachabilitySetDispatchQueue);

static Boolean ln_SCNetworkReachabilityScheduleWithRunLoop(SCNetworkReachabilityRef r, CFRunLoopRef loop, CFStringRef mode) {
    if (!SCNetworkReachabilityScheduleWithRunLoop(r, loop, mode)) return false;
    LNObserver *item = observer((__bridge id)r);
    item.loop = (__bridge id)loop;
    item.mode = (__bridge id)mode;
    return true;
}
INTERPOSE(SCNetworkReachabilityScheduleWithRunLoop);

static Boolean ln_SCNetworkReachabilityUnscheduleFromRunLoop(SCNetworkReachabilityRef r, CFRunLoopRef loop, CFStringRef mode) {
    if (!SCNetworkReachabilityUnscheduleFromRunLoop(r, loop, mode)) return false;
    observer((__bridge id)r).loop = nil;
    return true;
}
INTERPOSE(SCNetworkReachabilityUnscheduleFromRunLoop);

static void notifyObservers(void) {
    NSArray *keys;
    @synchronized(observers) { keys = observers.keyEnumerator.allObjects; }
    for (id key in keys) {
        LNObserver *item;
        @synchronized(observers) { item = [observers objectForKey:key]; }
        dispatch_queue_t queue = item.queue;
        id savedLoop = item.loop;
        CFRunLoopRef loop = (__bridge CFRunLoopRef)savedLoop;
        dispatch_block_t update = ^{
            @synchronized(observers) {
                if ([observers objectForKey:key] != item || item.queue != queue ||
                    item.loop != savedLoop) return;
            }
            if (item.handler && item.path) item.handler(item.path);
            if (item.callback) {
                SCNetworkReachabilityRef r = (__bridge SCNetworkReachabilityRef)key;
                SCNetworkReachabilityFlags flags = 0;
                ln_SCNetworkReachabilityGetFlags(r, &flags);
                item.callback(r, flags, item.context.info);
            }
        };
        if (queue) dispatch_async(queue, update);
        else if (loop) {
            CFRunLoopPerformBlock(loop, (__bridge CFStringRef)item.mode, update);
            CFRunLoopWakeUp(loop);
        }
    }
}

// The first word is a random request with the desired state in its low bit.
// Acknowledge after shutting down existing peers. Ignore our own vnode events.
static void applyCommand(int fd) {
    static uint64_t last;
    uint64_t cmd;
    if (pread(fd, &cmd, sizeof cmd, 0) != sizeof cmd || cmd == last) return;
    bool on = cmd & 1;
    if (atomic_exchange(&offline, on) != on) {
        if (on) {
            int limit = getdtablesize();
            for (int i = 0; i < limit; ++i) {
                if (!remotePeer(i)) continue;
                // Take our own reference before shutdown in case the app
                // closed and reused the descriptor during the scan.
                int copy = dup(i);
                if (copy < 0) continue;
                if (remotePeer(copy)) shutdown(copy, SHUT_RDWR);
                close(copy);
            }
        }
        notifyObservers();
    }
    last = cmd;
    uint64_t reply[] = {cmd, (uint64_t)getpid()};
    pwrite(fd, reply, sizeof reply, 8);
}

__attribute__((constructor)) static void install(void) {
    const char *file = getenv("LOUPE_OFFLINE_FILE");
    if (!file) return;
    int fd = open(file, O_RDWR | O_CLOEXEC | O_NOFOLLOW);
    if (fd < 0) return;
    @autoreleasepool {
        observers = [NSMapTable mapTableWithKeyOptions:NSPointerFunctionsWeakMemory |
                     NSPointerFunctionsObjectPointerPersonality valueOptions:NSPointerFunctionsStrongMemory];
        static dispatch_source_t changes;
        changes = dispatch_source_create(DISPATCH_SOURCE_TYPE_VNODE, fd, DISPATCH_VNODE_WRITE,
                                           dispatch_queue_create("loupe.offline", DISPATCH_QUEUE_SERIAL));
        if (!changes) { close(fd); return; }
        dispatch_source_set_event_handler(changes, ^{ applyCommand(fd); });
        applyCommand(fd);
        dispatch_resume(changes);
    }
}
