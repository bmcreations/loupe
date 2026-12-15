// A stand-in for a library an engine links that answers getuid and geteuid
// itself, through dyld's interposing: every image in the process, the capture
// dylib included, then sees uid 10000, an Android app's, while the files stay
// the real user's. fake_engine_uid links it, so the tests can check what the
// capture dylib does and reports when the two disagree. apksim_engine does
// this: the pack's libc_compat.dylib interposes getuid and geteuid the same
// way, while the engine's kernel uids stay the user's.

#include <unistd.h>

static uid_t fake_uid(void) { return 10000; }

#define INTERPOSE(repl, orig)                                                                     \
    __attribute__((used)) static const struct {                                                   \
        const void *r, *o;                                                                        \
    } interpose_##orig __attribute__((section("__DATA,__interpose"))) = {(const void *)(repl), \
                                                                         (const void *)(orig)}

INTERPOSE(fake_uid, geteuid);
INTERPOSE(fake_uid, getuid);
