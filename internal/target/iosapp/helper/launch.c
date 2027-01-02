// loupe-iosapp-launch: applies the sandbox to itself, checks it, then becomes
// the app, which so starts inside it. Applied any later, by the library, the
// sandbox would leave open what the system's frameworks connect to while they
// load: a rule stops new connections to the clipboard, not one already made.
//
// The sandbox guards against accidents: an app reaching real services or the
// user's files. It is not a boundary against hostile code, so it is only for
// builds you made from source. Reads are denied where users, disks and programs
// keep their data, not allowed one by one: the app can still read the system and
// installed software. An app with a __RESTRICT section never loads the library,
// which is why Prepare refuses it.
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

// Asking whether a file is there is not part of file-read*.
#define READ "file-read* file-test-existence"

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

// lookUp lets path and its parent folders be looked up, not listed.
static void lookUp(const char *path) {
    add("(allow file-read-metadata file-test-existence (literal \"%s\"))", quote(path));
    char dir[PATH_MAX];
    if (strlcpy(dir, path, sizeof dir) >= sizeof dir) fail("path");
    for (char *slash; (slash = strrchr(dir, '/')) && slash != dir;) {
        *slash = 0;
        add("(allow file-read-metadata file-test-existence (literal \"%s\"))", quote(dir));
    }
}

static void allow(const char *what, const char *filter, const char *path) {
    lookUp(path);
    add("(allow %s (%s \"%s\"))", what, filter, quote(path));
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
    // The one program that may start is the app, in place of this one, and only
    // with an extension this process is given below. The library gives it up,
    // as an app that started itself again would do so without the library.
    add("(deny process-fork)(deny process-exec*)(deny signal)(allow signal (target self))");
    add("(allow process-exec (require-all (literal \"%s\") (extension \"" HANDOFF_CLASS "\")))", quote(argv[1]));
    add("(deny file-issue-extension (extension-class \"" HANDOFF_CLASS "\"))");

    add("(deny file-write*)(allow file-write* (literal \"/dev/null\") (literal \"/dev/dtracehelper\") (literal \"/dev/tty\"))");
    static const char *closed[] = {CLOSED_FOLDERS};
    for (size_t i = 0; i <= sizeof closed / sizeof *closed; i++) {
        const char *folder = i < sizeof closed / sizeof *closed ? closed[i] : home;
        add("(deny " READ " (subpath \"%s\")", quote(folder));
        add(" (subpath \"/System/Volumes/Data%s\"))", quote(folder)); // its other name
    }
    lookUp(home); // the library looks it up again
    allow(READ, "subpath", app);
    allow(READ, "literal", helper);
    allow(READ " file-write*", "subpath", data);
    // The folder itself stays: Loupe opens it by name for the next launch.
    add("(deny file-write-unlink file-write-create (literal \"%s\"))", quote(data));
    allow(READ " file-write*", "literal", sock);

    // Before the sandbox, which allows nobody to issue one.
    char *pass = sandbox_extension_issue_file(HANDOFF_CLASS, argv[1], 0);
    if (!pass) fail("handoff");

    char *error = NULL;
    if (sandbox_init(profile, 0, &error)) {
        fprintf(stderr, "loupe-iosapp: %s\n", error ? error : "sandbox_init");
        fail("sandbox");
    }
    selfTest(home);

    char handoff[32];
    int64_t handle = sandbox_extension_consume(pass);
    if (handle < 0) fail("handoff");
    snprintf(handoff, sizeof handoff, "%lld", (long long)handle);
    if (setenv(HANDOFF, handoff, 1)) fail("handoff");
    if (setenv("DYLD_INSERT_LIBRARIES", helper, 1)) fail("helper");
    execv(argv[1], argv + 1);
    fprintf(stderr, "loupe-iosapp: %s: %s\n", argv[1], strerror(errno));
    fail("start");
}
