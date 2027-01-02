// loupe-iosapp-launch: applies the sandbox to itself, checks it, then becomes
// the app, which so starts inside it. Applied any later, by the library, the
// sandbox would leave open what the system's frameworks connect to while they
// load: a rule stops new connections to the clipboard, not one already made.
//
// The sandbox guards against accidents: an app reaching real services or the
// user's files. It is not a boundary against hostile code, so it is only for
// builds you made from source. Reads are denied in the home folder, not allowed one by one:
// the app can still read /Volumes, the shared user folder, /private/tmp and the user's
// system temp and cache folders. An app with a __RESTRICT section never loads
// the library, which is why Prepare refuses it.
//
// usage: loupe-iosapp-launch <executable> [argument ...]
#include "isolate.h"
#include <errno.h>
#include <limits.h>
#include <sandbox.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#pragma clang diagnostic ignored "-Wdeprecated-declarations" // sandbox_init

static char profile[32768];

static void add(const char *format, ...) {
    size_t n = strlen(profile);
    va_list args;
    va_start(args, format);
    int wrote = vsnprintf(profile + n, sizeof profile - n, format, args);
    va_end(args);
    if (wrote < 0 || (size_t)wrote >= sizeof profile - n) fail("profile too long");
}

// quote makes path safe inside a profile string.
static const char *quote(const char *path) {
    static char out[PATH_MAX * 2];
    size_t n = 0;
    if (*path != '/') fail("path");
    for (const char *p = path; *p; p++) {
        if (n + 3 > sizeof out || (unsigned char)*p < 0x20) fail("path");
        if (*p == '"' || *p == '\\') out[n++] = '\\';
        out[n++] = *p;
    }
    out[n] = 0;
    return out;
}

// allow adds a rule for path, and lets its parent folders be looked up, not
// listed.
static void allow(const char *what, const char *filter, const char *path) {
    add("(allow %s (%s \"%s\"))", what, filter, quote(path));
    char dir[PATH_MAX];
    if (strlcpy(dir, path, sizeof dir) >= sizeof dir) fail("path");
    for (char *slash; (slash = strrchr(dir, '/')) && slash != dir;) {
        *slash = 0;
        add("(allow file-read-metadata (literal \"%s\"))", quote(dir));
    }
}

static const char *setting(const char *name) {
    const char *value = getenv(name);
    if (!value || !*value) fail(name);
    return value;
}

int main(int argc, char **argv) {
    if (argc < 2) fail("no app");
    const char *app = setting("LOUPE_IOSAPP_APP"), *data = setting("LOUPE_IOSAPP_DATA");
    const char *sock = setting("LOUPE_IOSAPP_SOCKET"), *helper = setting("LOUPE_IOSAPP_HELPER");
    char home[PATH_MAX];
    realHome(home);

    add("(version 1)(allow default)");
    // The network, and every Unix socket but ours, so the DNS socket too.
    add("(deny network*)(allow network-bind network-inbound (local unix-socket (path-literal \"%s\")))", quote(sock));
    static const char *services[] = {DENIED_SERVICES};
    for (size_t i = 0; i < sizeof services / sizeof *services; i++) add("(deny mach-lookup (global-name \"%s\"))", services[i]);
#ifndef LOUPE_TEST_NO_CLIPBOARD_RULE // set by the clipboard gate alone
    add("(deny mach-lookup (global-name \"%s\"))", CLIPBOARD);
#endif
    add("(deny lsopen)"); // opening a link would start the user's browser

    // A child would run without the library, and iOS lets an app start none.
    // The one program that may start is the app, in place of this one.
    add("(deny process-fork)(deny process-exec*)(deny signal)(allow signal (target self))");
    add("(allow process-exec (literal \"%s\"))", quote(argv[1]));

    add("(deny file-write*)(allow file-write* (literal \"/dev/null\") (literal \"/dev/dtracehelper\") (literal \"/dev/tty\"))");
    add("(deny file-read* (subpath \"%s\"))", quote(home));
    add("(allow file-read-metadata (literal \"%s\"))", quote(home)); // the library looks it up again
    allow("file-read*", "subpath", app);
    allow("file-read*", "literal", helper);
    allow("file-read* file-write*", "subpath", data);
    allow("file-read* file-write*", "literal", sock);

    char *error = NULL;
    if (sandbox_init(profile, 0, &error)) {
        fprintf(stderr, "loupe-iosapp: %s\n", error ? error : "sandbox_init");
        fail("sandbox");
    }
    selfTest(home);

    if (setenv("DYLD_INSERT_LIBRARIES", helper, 1)) fail("helper");
    execv(argv[1], argv + 1);
    fprintf(stderr, "loupe-iosapp: %s: %s\n", argv[1], strerror(errno));
    fail("start");
}
