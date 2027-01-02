// What the launcher, which applies the sandbox, and the library, which proves
// it holds, must agree on.

// The Mac's clipboard, which holds whatever the user last copied.
#define CLIPBOARD "com.apple.pasteboard.1"

// System services that would act for the app outside the sandbox.
#define DENIED_SERVICES \
    "com.apple.nsurlsessiond", "com.apple.nsurlsessiond-launchondemand", /* background transfers */ \
    "com.apple.dnssd.service", "com.apple.mDNSResponder.control",        /* DNS */ \
    "com.apple.SecurityServer", "com.apple.securityd.xpc", "com.apple.securityd.general", /* keychains */ \
    "com.apple.cfprefsd.agent", "com.apple.cfprefsd.daemon"              /* preferences */

// Ends the process; Loupe knows the exit code and reads check from the log.
void fail(const char *check) __attribute__((noreturn));
// Writes the home folder of the user record, PATH_MAX bytes.
void realHome(char *home);
// Ends the process if any rule does not hold.
void selfTest(const char *home);
