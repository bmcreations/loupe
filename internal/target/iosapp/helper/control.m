// The control channel: a Unix socket Loupe dials. A connection sends the token
// on its first line, then one command per line. Replies are "ok <n>\n" and n
// bytes, or "error <message>\n". "stream" turns the connection into a stream
// in the format of apksim's control stream (../android/apksim/glosstream.go).
#import "iosapp.h"
#import <mach-o/dyld.h>
#import <sys/event.h>
#import <sys/socket.h>
#import <sys/stat.h>
#import <sys/un.h>

BOOL sendAll(int fd, const void *bytes, size_t n) {
    for (const char *p = bytes; n > 0;) {
        ssize_t w = write(fd, p, n);
        if (w < 0 && errno == EINTR) continue;
        if (w <= 0) return NO;
        p += w;
        n -= w;
    }
    return YES;
}

static void reply(int fd, NSData *body) {
    char head[32];
    snprintf(head, sizeof head, "ok %lu\n", (unsigned long)body.length);
    if (sendAll(fd, head, strlen(head))) sendAll(fd, body.bytes, body.length);
}

static void replyError(int fd, NSString *message) {
    const char *line = [NSString stringWithFormat:@"error %@\n", message].UTF8String;
    sendAll(fd, line, strlen(line));
}

static NSData *json(id value) { return [NSJSONSerialization dataWithJSONObject:value options:NSJSONWritingSortedKeys error:nil]; }

// hidden reports whether the Mac shows none of the app's windows.
static BOOL hidden(void) {
    id app = SEND(id)((id)objc_getClass("NSApplication"), sel_registerName("sharedApplication"));
    for (id w in SEND(NSArray *)(app, sel_registerName("windows"))) {
        if (SEND(BOOL)(w, sel_registerName("isVisible")) && SEND(double)(w, sel_registerName("alphaValue")) > 0) return NO;
    }
    return app != nil;
}

static NSDictionary *info(void) {
    NSBundle *app = NSBundle.mainBundle;
    UIWindow *w = mainWindow();
    NSOperatingSystemVersion v = NSProcessInfo.processInfo.operatingSystemVersion;
    // The macOS versions this helper's hooks have been checked on.
    BOOL tested = v.majorVersion == 27 && v.minorVersion == 4;
    UIEdgeInsets safe = w.safeAreaInsets;
    return @{
        @"bundleId": app.bundleIdentifier ?: @"",
        @"version": [app objectForInfoDictionaryKey:@"CFBundleShortVersionString"] ?: @"",
        @"build": [app objectForInfoDictionaryKey:@"CFBundleVersion"] ?: @"",
        @"pid": @(getpid()),
        @"ready": w ? @YES : @NO,
        @"width": @(w.bounds.size.width), @"height": @(w.bounds.size.height), @"scale": @(kScale),
        @"safeTop": @(w.rootViewController.view.safeAreaInsets.top ?: safe.top),
        @"safeBottom": @(w.rootViewController.view.safeAreaInsets.bottom ?: safe.bottom),
        @"skippedHooks": skippedHooks(), @"testedOS": tested ? @YES : @NO,
        @"hidden": hidden() ? @YES : @NO,
    };
}

// run answers one command on the main thread. done is called once, from any
// thread, with a body or an error.
static void run(NSString *line, void (^done)(NSData *, NSString *)) {
    NSArray<NSString *> *a = [line componentsSeparatedByString:@" "];
    NSString *cmd = a[0];
    double (^n)(NSUInteger) = ^(NSUInteger i) { return i < a.count ? a[i].doubleValue : 0; };
    CGPoint (^pixels)(NSUInteger) = ^(NSUInteger i) { return CGPointMake(n(i) / kScale, n(i + 1) / kScale); };
    void (^answer)(NSString *) = ^(NSString *error) { done(error ? nil : NSData.data, error); };

    if (![@[@"info", @"ui", @"screenshot", @"stats"] containsObject:cmd]) wakeStream();
    if ([cmd isEqual:@"info"]) done(json(info()), nil);
    else if ([cmd isEqual:@"ui"]) done(json(accessibilityTree()), nil);
    else if ([cmd isEqual:@"screenshot"]) done(screenshotPNG(), nil);
    else if ([cmd isEqual:@"tap"]) tapAt(pixels(1), ^{ answer(nil); });
    else if ([cmd isEqual:@"swipe"]) swipe(pixels(1), pixels(3), n(5) / 1000, ^{ answer(nil); });
    // touch <phase> <x> <y> <stream scale>: a viewer's touch is in the
    // stream's pixels, which are not the device's.
    else if ([cmd isEqual:@"touch"] && n(4) > 0) { viewerTouch(a[1], CGPointMake(n(2) / n(4), n(3) / n(4))); answer(nil); }
    else if ([cmd isEqual:@"text"]) {
        NSData *quoted = [[line substringFromIndex:MIN(line.length, 5)] dataUsingEncoding:NSUTF8StringEncoding];
        NSString *text = [NSJSONSerialization JSONObjectWithData:quoted options:NSJSONReadingFragmentsAllowed error:nil];
        answer([text isKindOfClass:NSString.class] ? enterText(text) : @"text wants a JSON string");
    }
    else if ([cmd isEqual:@"key"] && a.count > 1) answer(pressKey(a[1]));
    else if ([cmd isEqual:@"appearance"] && a.count > 1) { setAppearance([a[1] isEqual:@"dark"]); answer(nil); }
    else if ([cmd isEqual:@"streamscale"] && n(1) > 0) { setStreamScale(n(1)); answer(nil); }
    else if ([cmd isEqual:@"maxfps"] && n(1) > 0) { setStreamMaxFPS(n(1)); answer(nil); }
    else if ([cmd isEqual:@"stats"]) done(json(streamStats()), nil);
    else done(nil, [NSString stringWithFormat:@"unknown command %@", cmd]);
}

static void serve(int fd, const char *token) {
    FILE *in = fdopen(fd, "r");
    char *line = NULL;
    size_t size = 0;
    ssize_t n = getline(&line, &size, in);
    if (n < 1 || (line[n - 1] = 0, strcmp(line, token))) {
        replyError(fd, @"wrong token");
        fclose(in);
        free(line);
        return;
    }
    BOOL hold = NO;
    while ((n = getline(&line, &size, in)) > 0) @autoreleasepool {
        line[n - 1] = 0;
        int kbps = 0;
        if (sscanf(line, "stream %*d h264 %d", &kbps) == 1) {
            serveStream(fd, in, kbps);
            break;
        }
        // The connection that says hold is Loupe itself: the app does not
        // outlive it.
        if (!strcmp(line, "hold")) {
            hold = YES;
            reply(fd, NSData.data);
            continue;
        }
        NSString *command = [NSString stringWithUTF8String:line];
        if (!command) { replyError(fd, @"not UTF-8"); continue; }
        dispatch_semaphore_t finished = dispatch_semaphore_create(0);
        __block NSData *body;
        __block NSString *error;
        dispatch_async(dispatch_get_main_queue(), ^{
            run(command, ^(NSData *b, NSString *e) {
                body = b;
                error = e;
                dispatch_semaphore_signal(finished);
            });
        });
        dispatch_semaphore_wait(finished, DISPATCH_TIME_FOREVER);
        if (error) replyError(fd, error);
        else reply(fd, body);
    }
    if (hold) _exit(0);
    fclose(in);
    free(line);
}

void startControl(const char *sock, const char *token) {
    signal(SIGPIPE, SIG_IGN);
    pid_t parent = getppid();
    [NSThread detachNewThreadWithBlock:^{
        int queue = kqueue();
        struct kevent watch;
        EV_SET(&watch, parent, EVFILT_PROC, EV_ADD, NOTE_EXIT, 0, NULL);
        if (kevent(queue, &watch, 1, NULL, 0, NULL) == 0) kevent(queue, NULL, 0, &watch, 1, NULL);
        else while (getppid() == parent) sleep(1);
        _exit(0);
    }];

    struct sockaddr_un address = {.sun_family = AF_UNIX};
    strlcpy(address.sun_path, sock, sizeof address.sun_path);
    unlink(sock);
    int listener = socket(AF_UNIX, SOCK_STREAM, 0);
    if (listener < 0 || bind(listener, (struct sockaddr *)&address, sizeof address) || chmod(sock, 0600) || listen(listener, 8)) {
        fprintf(stderr, "loupe-iosapp: control socket: %s\n", strerror(errno));
        _exit(79);
    }
    NSString *secret = @(token);
    [NSThread detachNewThreadWithBlock:^{
        for (;;) {
            int fd = accept(listener, NULL, NULL);
            if (fd < 0) continue;
            [NSThread detachNewThreadWithBlock:^{ serve(fd, secret.UTF8String); }];
        }
    }];
}

__attribute__((constructor)) static void start(void) {
    const char *sock = getenv("LOUPE_IOSAPP_SOCKET"), *token = getenv("LOUPE_IOSAPP_TOKEN");
    const char *data = getenv("LOUPE_IOSAPP_DATA"), *app = getenv("LOUPE_IOSAPP_APP"), *network = getenv("LOUPE_IOSAPP_NETWORK");
    if (!sock || !token || !*token || !data || !app || !network || strcmp(network, "blocked")) {
        fprintf(stderr, "loupe-iosapp: not launched by Loupe\n");
        _exit(77);
    }
    isolate();
    // Neither is the app's business. Both go before any thread starts, as
    // another one could be reading the environment.
    token = strdup(token);
    unsetenv("LOUPE_IOSAPP_TOKEN");
    unsetenv("DYLD_INSERT_LIBRARIES");
    installHooks();
    startControl(sock, token);
}
