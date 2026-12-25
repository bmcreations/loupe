// Applies the sandbox from inside the process, then proves it holds. This runs
// in the library's constructor, before the app's own frameworks load any code.
//
// It guards against accidents: an app reaching real services or the user's
// files. It is not a boundary against hostile code, so it is only for
// builds you made from source. Reads are denied in the home folder, not allowed one by one:
// the app can still read /Volumes, the shared user folder, /private/tmp and the user's
// system temp and cache folders. An app with a __RESTRICT section never loads
// this library, which is why Prepare refuses it.
#include <limits.h>
#include <arpa/inet.h>
#include <dirent.h>
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <pwd.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <unistd.h>

static void fail(const char *check) {
    fprintf(stderr, "loupe-iosapp: isolation check failed (%s)\n", check);
    _exit(78);
}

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
static const char *quote(const char *path, char *out, size_t size) {
    size_t n = 0;
    for (const char *p = path; *p; p++) {
        if (n + 3 > size || (unsigned char)*p < 0x20) fail("path");
        if (*p == '"' || *p == '\\') out[n++] = '\\';
        out[n++] = *p;
    }
    out[n] = 0;
    return out;
}

// allowAncestors lets path's parent folders be looked up, not listed.
static void allowAncestors(const char *path) {
    char dir[PATH_MAX], quoted[PATH_MAX * 2];
    strlcpy(dir, path, sizeof dir);
    for (char *slash; (slash = strrchr(dir, '/')) && slash != dir;) {
        *slash = 0;
        add("(allow file-read-metadata (literal \"%s\"))", quote(dir, quoted, sizeof quoted));
    }
}

// Copied once, as getenv is not safe while another thread changes the
// environment. The first caller is a system library that loads before this one's
// constructor runs, and it keeps the answer, so the constructor is too late.
static char dataFolder[PATH_MAX];
static void copyDataFolder(void) {
    const char *data = getenv("LOUPE_IOSAPP_DATA");
    if (data && strlcpy(dataFolder, data, sizeof dataFolder) >= sizeof dataFolder) *dataFolder = 0;
}
static char *movedHome(void) {
    static pthread_once_t once = PTHREAD_ONCE_INIT;
    pthread_once(&once, copyDataFolder);
    return *dataFolder ? dataFolder : NULL;
}

// The system's temp and cache folders are per user, whatever TMPDIR says. Files
// and preferences are saved through a temp one, so an app that cannot write
// there cannot save at all.
static size_t dataFolders(int name, char *out, size_t size) {
    const char *data = movedHome();
    const char *folder = name == _CS_DARWIN_USER_TEMP_DIR ? "tmp/" : name == _CS_DARWIN_USER_CACHE_DIR ? "Library/Caches/" : NULL;
    if (!data || !folder) return confstr(name, out, size);
    return (size_t)snprintf(out, size, "%s/%s", data, folder) + 1;
}
extern char *_dirhelper_relative(void *user, const char *near, char *out, size_t size);
extern char *_dirhelper_relative_with_hints(void *user, const char *near, char *out, size_t size, void *hints);
static char *saveFolder(void *user, const char *near, char *out, size_t size) {
    return dataFolders(_CS_DARWIN_USER_TEMP_DIR, out, size) <= size ? out : NULL;
}

// CoreFoundation keeps preferences in the user record's home, not HOME, so the
// record's home becomes the data folder too.
static struct passwd *moved(struct passwd *user) {
    // A copy: the system hands the same record to every caller, isolate too.
    static _Thread_local struct passwd copy;
    char *data = movedHome();
    if (!user || !data || user->pw_uid != getuid()) return user;
    copy = *user;
    copy.pw_dir = data;
    return &copy;
}
static struct passwd *userByID(uid_t id) { return moved(getpwuid(id)); }
static struct passwd *userByName(const char *name) { return moved(getpwnam(name)); }
static int userByIDInto(uid_t id, struct passwd *user, char *buffer, size_t size, struct passwd **out) {
    int error = getpwuid_r(id, user, buffer, size, out);
    if (!error && *out) *user = *moved(*out);
    return error;
}
static int userByNameInto(const char *name, struct passwd *user, char *buffer, size_t size, struct passwd **out) {
    int error = getpwnam_r(name, user, buffer, size, out);
    if (!error && *out) *user = *moved(*out);
    return error;
}

// dyld does not apply these to this library's own calls.
__attribute__((used, section("__DATA,__interpose"))) static const struct { const void *new, *old; } interposed[] = {
    {dataFolders, confstr}, {saveFolder, _dirhelper_relative}, {saveFolder, _dirhelper_relative_with_hints},
    {userByID, getpwuid}, {userByName, getpwnam}, {userByIDInto, getpwuid_r}, {userByNameInto, getpwnam_r},
};

static int refused(int result) { return result < 0 && errno == EPERM; }

static void selfTest(const char *home) {
    // Only "not permitted" counts: a Mac that is offline fails to connect too.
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
    snprintf(path, sizeof path, "%s/.loupe-isolation-probe", home);
    if (!refused(open(path, O_CREAT | O_WRONLY, 0600))) {
        unlink(path);
        fail("file write");
    }
    snprintf(path, sizeof path, "%s/Library/Preferences", home);
    if (opendir(path) || errno != EPERM) fail("file read");
}

void isolate(const char *app, const char *data, const char *sock) {
    if (!movedHome()) fail("data folder");
    // The home folder from the user record: HOME is already the data folder.
    struct passwd *user = getpwuid(getuid());
    if (!user) fail("home folder");
    char home[PATH_MAX], q[PATH_MAX * 2];
    if (!realpath(user->pw_dir, home)) fail("home folder");
    // Without it the preferences service is already connected by now.
    if (!getenv("__CFPREFERENCES_AVOID_DAEMON")) fail("preferences");

    add("(version 1)(allow default)");
    // The network, and every Unix socket but ours, so the DNS socket too.
    add("(deny network*)(allow network-bind network-inbound (local unix-socket (path-literal \"%s\")))", quote(sock, q, sizeof q));
    // System services that would act for the app outside the sandbox.
    static const char *services[] = {
        "com.apple.nsurlsessiond", "com.apple.nsurlsessiond-launchondemand", // background transfers
        "com.apple.dnssd.service", "com.apple.mDNSResponder.control",        // DNS
        "com.apple.SecurityServer", "com.apple.securityd.xpc", "com.apple.securityd.general", // keychains
        "com.apple.cfprefsd.agent", "com.apple.cfprefsd.daemon",             // preferences
    };
    for (size_t i = 0; i < sizeof services / sizeof *services; i++) add("(deny mach-lookup (global-name \"%s\"))", services[i]);
    add("(deny lsopen)"); // opening a link would start the user's browser

    // A child would run without this library, and iOS lets an app start none.
    add("(deny process-fork)(deny process-exec*)(deny signal)(allow signal (target self))");

    add("(deny file-write*)(allow file-write* (literal \"/dev/null\") (literal \"/dev/dtracehelper\") (literal \"/dev/tty\"))");
    add("(deny file-read* (subpath \"%s\"))", quote(home, q, sizeof q));
    allowAncestors(app);
    allowAncestors(data);
    allowAncestors(sock);
    add("(allow file-read* (subpath \"%s\"))", quote(app, q, sizeof q));
    add("(allow file-read* file-write* (subpath \"%s\"))", quote(data, q, sizeof q));
    add("(allow file-read* file-write* (literal \"%s\"))", quote(sock, q, sizeof q));

    // Catalyst has no header for this, so it cannot be linked.
    int (*init)(const char *, uint64_t, char **) = dlsym(RTLD_DEFAULT, "sandbox_init");
    if (!init) fail("sandbox unavailable");
    char *error = NULL;
    if (init(profile, 0, &error)) {
        fprintf(stderr, "loupe-iosapp: %s\n", error ? error : "sandbox_init");
        fail("sandbox");
    }
    selfTest(home);

    // The app holds its own preferences service, which writes to disk about
    // 10 s late. Write at once, so stopping the app loses nothing.
    void (*now)(unsigned char) = dlsym(RTLD_DEFAULT, "_CFPrefsSetSynchronizeIsSynchronous");
    if (now) now(1);
}
