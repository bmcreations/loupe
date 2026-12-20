// A stand-in for a directory another user owns: stat, interposed through
// dyld, reports every file's owner as the caller's uid plus one.
// fake_engine_owner links it, so the tests can check the capture dylib turns
// capture off with reason=owner without root to chown a directory.

#include <sys/stat.h>

static int fake_stat(const char *path, struct stat *st) {
    int rc = stat(path, st); // dyld does not interpose calls from this image
    if (rc == 0) st->st_uid += 1;
    return rc;
}

#define INTERPOSE(repl, orig)                                                                     \
    __attribute__((used)) static const struct {                                                   \
        const void *r, *o;                                                                        \
    } interpose_##orig __attribute__((section("__DATA,__interpose"))) = {(const void *)(repl), \
                                                                         (const void *)(orig)}

INTERPOSE(fake_stat, stat);
