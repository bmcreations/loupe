// Keeps the app inside its data folder, and checks the sandbox the launcher
// applied (see launch.c). This runs in the library's constructor, before the
// app's own frameworks load any code.
#include "isolate.h"
#include <dlfcn.h>
#include <errno.h>
#include <limits.h>
#include <mach-o/dyld.h>
#include <pthread.h>
#include <pwd.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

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

extern char ***_NSGetEnviron(void);

// endHandoff gives up the launcher's permission to become the app, and proves
// that this program can no longer start itself.
static void endHandoff(void) {
#ifdef LOUPE_TEST_NO_LAUNCHER // as if the app had started on its own
    unsetenv(HANDOFF);
#endif
    const char *handoff = getenv(HANDOFF);
    if (!handoff || !*handoff) fail("no launcher");
    // Set here, so the program did start itself.
    if (!strcmp(handoff, HANDOFF_OVER)) fail("handoff");
    if (sandbox_check(getpid(), NULL, FILTER_NONE) != 1) fail("no sandbox");

    char *end, program[PATH_MAX];
    uint32_t size = sizeof program;
    int64_t handle = strtoll(handoff, &end, 10);
    if (*end || sandbox_extension_release(handle)) fail("handoff");
    if (_NSGetExecutablePath(program, &size) || setenv(HANDOFF, HANDOFF_OVER, 1)) fail("handoff");
    execve(program, (char *[]){program, NULL}, *_NSGetEnviron());
    if (errno != EPERM) fail("handoff");
    unsetenv(HANDOFF);
}

void isolate(void) {
    endHandoff();
    if (!movedHome()) fail("data folder");
    // Without it the preferences service is already connected by now.
    if (!getenv("__CFPREFERENCES_AVOID_DAEMON")) fail("preferences");
    char home[PATH_MAX];
    realHome(home);
    selfTest(home);

    // The app holds its own preferences service, which writes to disk about
    // 10 s late. Write at once, so stopping the app loses nothing.
    void (*now)(unsigned char) = dlsym(RTLD_DEFAULT, "_CFPrefsSetSynchronizeIsSynchronous");
    if (now) now(1);
}
