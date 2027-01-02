// Proves that the sandbox holds. The launcher runs this before it becomes the
// app, and the library again inside the app.
#include "isolate.h"
#include <arpa/inet.h>
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <mach/mach.h>
#include <pwd.h>
#include <servers/bootstrap.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <unistd.h>

void fail(const char *check) {
    fprintf(stderr, "loupe-iosapp: isolation check failed (%s)\n", check);
    _exit(78);
}

void realHome(char *home) {
    // HOME is already the data folder.
    struct passwd *user = getpwuid(getuid());
    if (!user || !realpath(user->pw_dir, home)) fail("home folder");
}

// Only "not permitted" counts: a Mac that is offline fails to connect too.
static int refused(int result) { return result < 0 && errno == EPERM; }

static int serviceRefused(const char *name) {
    mach_port_t port;
    return bootstrap_look_up(bootstrap_port, name, &port) == BOOTSTRAP_NOT_PRIVILEGED;
}

int writeRefused(const char *path) {
    int fd = open(path, O_CREAT | O_EXCL | O_NOFOLLOW | O_WRONLY, 0600);
    if (fd < 0) return errno == EPERM;
    close(fd);
    unlink(path);
    return 0;
}

// Asks the system about the rule, so nothing in folder is touched.
static int readDenied(const char *folder) {
    return sandbox_check(getpid(), "file-read-data", FILTER_PATH | SANDBOX_CHECK_NO_REPORT, folder) == 1;
}

void selfTest(const char *home) {
    // First, as the checks below try what only the sandbox stops.
    if (sandbox_check(getpid(), NULL, FILTER_NONE) != 1) fail("no sandbox");

    int fd = socket(AF_INET, SOCK_STREAM, 0);
    if (fd >= 0) {
        struct sockaddr_in public = {.sin_len = sizeof public, .sin_family = AF_INET, .sin_port = htons(443)};
        inet_pton(AF_INET, "1.1.1.1", &public.sin_addr);
        fcntl(fd, F_SETFL, O_NONBLOCK);
        if (!refused(connect(fd, (struct sockaddr *)&public, sizeof public))) fail("network");
        close(fd);
    } else if (errno != EPERM) fail("network");

    struct sockaddr_un dns = {.sun_family = AF_UNIX, .sun_path = "/var/run/mDNSResponder"};
    fd = socket(AF_UNIX, SOCK_STREAM, 0);
    if (fd < 0 || !refused(connect(fd, (struct sockaddr *)&dns, sizeof dns))) fail("DNS");
    close(fd);

    char path[PATH_MAX];
    snprintf(path, sizeof path, "%s/.loupe-isolation-%08x%08x", home, arc4random(), arc4random());
    if (!writeRefused(path)) fail("file write");
    snprintf(path, sizeof path, "%s/Library/Preferences", home);
    if (opendir(path) || errno != EPERM) fail("file read");
    static const char *closed[] = {CLOSED_FOLDERS};
    for (size_t i = 0; i < sizeof closed / sizeof *closed; i++) {
        snprintf(path, sizeof path, "/System/Volumes/Data%s", closed[i]);
        if (!readDenied(closed[i]) || !readDenied(path)) fail(closed[i]);
    }

#ifndef LOUPE_TEST_NO_CLIPBOARD_CHECK // set by the clipboard gate alone
    if (!serviceRefused(CLIPBOARD)) fail("clipboard");
#endif
#ifdef LOUPE_TEST_CLIPBOARD_REACHED // as if the line above had found it open
    fail("clipboard");
#endif
    static const char *services[] = {DENIED_SERVICES};
    for (size_t i = 0; i < sizeof services / sizeof *services; i++) if (!serviceRefused(services[i])) fail(services[i]);

    if (!refused(kill(getppid(), 0))) fail("signal");
    pid_t child = fork();
    if (child == 0) _exit(0);
    if (!refused(child)) fail("fork");
    // If this one starts, the app never does.
    execl("/usr/bin/true", "true", NULL);
    if (errno != EPERM) fail("exec");
}
