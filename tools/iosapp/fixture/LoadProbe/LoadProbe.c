#include "LoadProbe.h"
#include <TargetConditionals.h>
#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <mach/mach.h>
#include <pwd.h>
#include <signal.h>
#include <spawn.h>
#include <stdio.h>
#include <string.h>
#include <sys/select.h>
#include <stdlib.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <sys/wait.h>
#include <unistd.h>

static char result[64] = "not run";

const char *LoadProbeResult(void) { return result; }

// Headless, the user record names the app's own folder, so the gates pass the
// real one in.
const char *ProbeRealHome(void) {
    const char *home = getenv("FIXTURE_REAL_HOME");
    if (home) return home;
    struct passwd *p = getpwuid(getuid());
    return p ? p->pw_dir : "/nonexistent";
}

int ProbeTCP(const char *ipv4, int port) {
    struct sockaddr_in a = {.sin_len = sizeof a, .sin_family = AF_INET, .sin_port = htons(port)};
    inet_pton(AF_INET, ipv4, &a.sin_addr);
    int fd = socket(AF_INET, SOCK_STREAM, 0), err = 0;
    if (fd < 0) return errno;
    fcntl(fd, F_SETFL, O_NONBLOCK);
    if (connect(fd, (struct sockaddr *)&a, sizeof a)) err = errno;
    if (err == EINPROGRESS) {
        fd_set w;
        FD_ZERO(&w);
        FD_SET(fd, &w);
        struct timeval t = {3, 0};
        socklen_t n = sizeof err;
        if (select(fd + 1, NULL, &w, NULL, &t) != 1) err = ETIMEDOUT;
        else getsockopt(fd, SOL_SOCKET, SO_ERROR, &err, &n);
    }
    close(fd);
    return err;
}

int ProbeUnixSocket(const char *path) {
    struct sockaddr_un a = {.sun_family = AF_UNIX};
    strlcpy(a.sun_path, path, sizeof a.sun_path);
    int fd = socket(AF_UNIX, SOCK_STREAM, 0);
    if (fd < 0) return errno;
    int err = connect(fd, (struct sockaddr *)&a, sizeof a) ? errno : 0;
    close(fd);
    return err;
}

int ProbeWrite(const char *path) {
    int fd = open(path, O_CREAT | O_EXCL | O_WRONLY, 0600);
    if (fd < 0) return errno;
    close(fd);
    unlink(path);
    return 0;
}

int ProbeExec(const char *path) {
    pid_t child;
    int err = posix_spawn(&child, path, NULL, NULL, (char *[]){(char *)path, NULL}, NULL);
    if (!err) waitpid(child, NULL, 0);
    return err;
}

// Signal 0 only asks whether a signal would be allowed.
int ProbeSignal(int pid) { return kill(pid, 0) ? errno : 0; }

// iOS has these, but no header for them.
extern mach_port_t bootstrap_port;
extern kern_return_t bootstrap_look_up(mach_port_t from, const char *name, mach_port_t *out);
int ProbeService(const char *name) {
    mach_port_t port = MACH_PORT_NULL;
    kern_return_t err = bootstrap_look_up(bootstrap_port, name, &port);
    if (!err) mach_port_deallocate(mach_task_self(), port);
    return err;
}

// A simulator app can reach the real home folder too, so the load-time probes
// run only in a device build.
__attribute__((constructor)) static void probe(void) {
#if !TARGET_OS_SIMULATOR
    char path[1024];
    snprintf(path, sizeof path, "%s/.loupe-fixture-load-probe", ProbeRealHome());
    int tcp = ProbeTCP("1.1.1.1", 443);
    snprintf(result, sizeof result, "tcp=%d write=%d", tcp, ProbeWrite(path));
#endif
}
