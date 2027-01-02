// What the launcher, which applies the sandbox, and the library, which proves
// it holds, must agree on.

#include <stdint.h>
#include <sys/types.h>

// The Mac's clipboard, which holds whatever the user last copied.
#define CLIPBOARD "com.apple.pasteboard.1"

// System services that would act for the app outside the sandbox.
#define DENIED_SERVICES \
    "com.apple.nsurlsessiond", "com.apple.nsurlsessiond-launchondemand", /* background transfers */ \
    "com.apple.dnssd.service", "com.apple.mDNSResponder.control",        /* DNS */ \
    "com.apple.SecurityServer", "com.apple.securityd.xpc", "com.apple.securityd.general", /* keychains */ \
    "com.apple.cfprefsd.agent", "com.apple.cfprefsd.daemon"              /* preferences */

// Folders with the data of users, mounted disks and other programs. The home
// folder is closed as well, wherever it is.
#define CLOSED_FOLDERS \
    "/Users", "/Volumes", "/Library/Caches", "/private/tmp", "/private/var/tmp", "/private/var/folders"

// The launcher's permission to become the app: the class of a sandbox extension
// and the variable with its handle, which the library releases. It holds
// HANDOFF_OVER while the library proves that the permission is gone.
#define HANDOFF_CLASS "dev.bmcreations.loupe.handoff"
#define HANDOFF "LOUPE_IOSAPP_HANDOFF"
#define HANDOFF_OVER "over"

// From libsystem_sandbox, which has no public header for these.
extern char *sandbox_extension_issue_file(const char *class, const char *path, uint32_t flags);
extern int64_t sandbox_extension_consume(const char *token);
extern int sandbox_extension_release(int64_t handle);
// Returns 1 when the operation is denied, or, for no operation, when the process
// is in a sandbox.
extern int sandbox_check(pid_t pid, const char *operation, int filter, ...);
extern const int SANDBOX_CHECK_NO_REPORT;
enum { FILTER_NONE, FILTER_PATH };

// Ends the process; Loupe knows the exit code and reads check from the log.
void fail(const char *check) __attribute__((noreturn));
// Reports whether a new file at path is refused. It removes one it has made,
// and no other.
int writeRefused(const char *path);
// Writes the home folder of the user record, PATH_MAX bytes.
void realHome(char *home);
// Ends the process if any rule does not hold.
void selfTest(const char *home);
