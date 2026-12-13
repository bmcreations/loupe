// loupe-apksim-capture.dylib: the SDL2 that apksim_engine loads through
// DROIDSIM_SDL2_LIB. It re-exports Google's packaged libSDL2-2.0.0.dylib, so
// every SDL call the engine and libandroid_runtime make goes to Google's code,
// and defines three functions of its own:
//
//   SDL_CreateTexture   counts the texture
//   SDL_UpdateTexture   copies ARGB8888 pixels into the frame ring (ring.h)
//   SDL_DestroyTexture  forgets the texture if it was the one followed
//
// Each calls Google's function first and returns its result unchanged. Nothing
// here may abort, block or slow the engine beyond one frame copy: when the ring
// cannot be made, capture stops and the calls go straight through.
//
// The ring's directory is the one this dylib copy sits in. The producer
// captures only when that directory is owned by its effective uid with no
// group or other bits (loupe makes one 0700 directory per instance and copies
// the dylib into it), so a dylib loaded from a shared build directory passes
// through. The effective uid is the kernel's, read with sysctl: apksim_engine
// loads the pack's libc_compat.dylib, which interposes geteuid and getuid to
// answer 10000, an Android app's uid, in every image of the process.
//
// Every reason capture stops is silent unless diagnostics are asked for, in
// one of two ways, before the engine starts:
//
//   a file named loupe-apksim-capture.diag beside this dylib: lines are
//       appended to it
//   LOUPE_APKSIM_DIAG=1 in the engine's environment: lines go to stderr
//
// The lines say what resolve found (the directory, its owner and mode, the
// uids this process reports and the kernel's euid, capture on or off and
// why), the first textures
// created, the first update, each reason an update was not captured, and the
// ring's creation or the call that failed. Each event is written once and a
// process writes at most DIAG_MAX_LINES lines, so nothing grows per frame.

#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <libgen.h>
#include <limits.h>
#include <pthread.h>
#include <stdarg.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <sys/sysctl.h>
#include <time.h>
#include <unistd.h>

#include "ring.h"

typedef struct SDL_Texture SDL_Texture;
typedef struct SDL_Renderer SDL_Renderer;
typedef struct {
    int x, y, w, h;
} SDL_Rect;

#define EXPORT __attribute__((visibility("default")))

typedef SDL_Texture *(*create_fn)(SDL_Renderer *, uint32_t, int, int, int);
typedef int (*update_fn)(SDL_Texture *, const SDL_Rect *, const void *, int);
typedef void (*destroy_fn)(SDL_Texture *);
typedef int (*query_fn)(SDL_Texture *, uint32_t *, int *, int *, int *);

static pthread_once_t g_once = PTHREAD_ONCE_INIT;
static create_fn real_create;
static update_fn real_update;
static destroy_fn real_destroy;
static query_fn real_query;

static pthread_mutex_t g_mu = PTHREAD_MUTEX_INITIALIZER;
static int g_ring_off;  // capture disabled for good: bad directory or a failed create
static char g_dir[PATH_MAX];
static char g_name[32];
static lapk_header *g_ring;
static size_t g_ring_size;
static uint32_t g_back;
static int g_last = -1;  // the slot last published: the producer may still read it
static uint64_t g_frame_no;

static SDL_Texture *g_tex;  // the texture being followed: the largest ARGB8888 one updated
static int64_t g_area;
static uint8_t *g_shadow;  // the followed texture's whole picture, once a partial update arrives
static size_t g_shadow_size;

EXPORT SDL_Texture *SDL_CreateTexture(SDL_Renderer *, uint32_t, int, int, int);
EXPORT int SDL_UpdateTexture(SDL_Texture *, const SDL_Rect *, const void *, int);
EXPORT void SDL_DestroyTexture(SDL_Texture *);

static uint64_t now_ns(void) { return clock_gettime_nsec_np(CLOCK_UPTIME_RAW); }

#define DIAG_NAME "loupe-apksim-capture.diag"
#define DIAG_MAX_LINES 24
#define DIAG_MAX_CREATES 4
#define DIAG_MAX_FORMATS 4

// One bit per event that is written once.
enum {
    DIAG_NO_CREATE = 1 << 0,
    DIAG_NO_UPDATE = 1 << 1,
    DIAG_FIRST_UPDATE = 1 << 2,
    DIAG_UPDATE_FAILED = 1 << 3,
    DIAG_NO_QUERY = 1 << 4,
    DIAG_QUERY_FAILED = 1 << 5,
    DIAG_SMALL = 1 << 6,
    DIAG_FIRST_FRAME = 1 << 7,
};

static int g_diag;  // set in resolve, before any other use
static int g_diag_fd = -1;
static _Atomic int g_diag_lines;
static _Atomic uint32_t g_diag_seen;
static _Atomic int g_diag_creates;
static uint32_t g_diag_formats[DIAG_MAX_FORMATS];  // under g_mu
static int g_diag_nformats;
static const char *g_ring_step;  // the call make_ring failed in, and its errno
static int g_ring_errno;

// diag writes one line to the marker file, or to stderr without one.
__attribute__((format(printf, 1, 2))) static void diag(const char *fmt, ...) {
    if (!g_diag || atomic_fetch_add_explicit(&g_diag_lines, 1, memory_order_relaxed) >= DIAG_MAX_LINES) return;
    char buf[PATH_MAX + 512];
    int n = snprintf(buf, sizeof buf, "apksim-capture[%d] ", (int)getpid());
    va_list ap;
    va_start(ap, fmt);
    int m = vsnprintf(buf + n, sizeof buf - (size_t)n - 1, fmt, ap);
    va_end(ap);
    if (m < 0) return;
    n = m > (int)sizeof buf - n - 2 ? (int)sizeof buf - 2 : n + m;
    buf[n++] = '\n';
    if (g_diag_fd < 0 || write(g_diag_fd, buf, (size_t)n) != n) (void)!write(STDERR_FILENO, buf, (size_t)n);
}

// diag_once is true the first time an event is seen with diagnostics on.
static int diag_once(uint32_t bit) {
    if (!g_diag || (atomic_load_explicit(&g_diag_seen, memory_order_relaxed) & bit)) return 0;
    return !(atomic_fetch_or_explicit(&g_diag_seen, bit, memory_order_relaxed) & bit);
}

// diag_open turns diagnostics on when asked. The marker sits beside the dylib
// as the loader named it, so it is found before any check on that directory.
// It must be a regular file with one link, opened without following a
// symlink: the directory may be one other users can write to, which is one of
// the things reported here.
static void diag_open(const char *dylib) {
    const char *env = getenv("LOUPE_APKSIM_DIAG");
    if (env && *env && strcmp(env, "0") != 0) g_diag = 1;
    const char *slash = dylib ? strrchr(dylib, '/') : NULL;
    char marker[PATH_MAX];
    if (!slash || (size_t)(slash - dylib) + sizeof "/" DIAG_NAME > sizeof marker) return;
    snprintf(marker, sizeof marker, "%.*s/%s", (int)(slash - dylib), dylib, DIAG_NAME);
    int fd = open(marker, O_WRONLY | O_APPEND | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC);
    if (fd < 0) {
        if (errno != ENOENT) g_diag = 1;  // asked for, but not a file to write: stderr
        return;
    }
    g_diag = 1;
    struct stat st;
    if (fstat(fd, &st) != 0 || !S_ISREG(st.st_mode) || st.st_nlink != 1) {
        close(fd);
        return;
    }
    g_diag_fd = fd;
}

// kernel_euid reads this process's effective uid from the kernel's process
// table. sysctl is not among the calls libc_compat.dylib interposes, so the
// answer is the real one. It returns 0, or an errno when the kernel gave no
// answer for this pid, and then capture stays off.
static int kernel_euid(uid_t *out) {
    struct kinfo_proc kp;
    size_t len = sizeof kp;
    int mib[4] = {CTL_KERN, KERN_PROC, KERN_PROC_PID, (int)getpid()};
    memset(&kp, 0, sizeof kp);
    if (sysctl(mib, 4, &kp, &len, NULL, 0) != 0) return errno ? errno : EIO;
    if (len != sizeof kp || kp.kp_proc.p_pid != getpid()) return ESRCH;
    *out = kp.kp_eproc.e_ucred.cr_uid;
    return 0;
}

// resolve finds Google's functions. A direct call would bind to the
// definitions above, so it looks up a symbol this dylib only re-exports
// (SDL_GetError) to learn which image is Google's, then asks that image.
static void resolve(void) {
    Dl_info self;
    if (!dladdr((const void *)&SDL_UpdateTexture, &self) || !self.dli_fname) {
        diag_open(NULL);
        diag("resolve: dladdr found no image for this dylib");
        return;
    }
    diag_open(self.dli_fname);
    void *me = dlopen(self.dli_fname, RTLD_LAZY | RTLD_NOLOAD);
    if (!me) {
        diag("resolve: dlopen %s: no handle", self.dli_fname);
        return;
    }
    void *probe = dlsym(me, "SDL_GetError");
    Dl_info sdl;
    const char *sdl_image = NULL;
    if (probe && dladdr(probe, &sdl) && sdl.dli_fname && sdl.dli_fbase != self.dli_fbase) {
        sdl_image = sdl.dli_fname;
        void *lib = dlopen(sdl.dli_fname, RTLD_LAZY | RTLD_NOLOAD);
        if (lib) {
            real_create = (create_fn)dlsym(lib, "SDL_CreateTexture");
            real_update = (update_fn)dlsym(lib, "SDL_UpdateTexture");
            real_destroy = (destroy_fn)dlsym(lib, "SDL_DestroyTexture");
            real_query = (query_fn)dlsym(lib, "SDL_QueryTexture");
        }
    }
    // A lookup that came back to this image would recurse forever.
    if ((void *)real_create == (void *)&SDL_CreateTexture) real_create = NULL;
    if ((void *)real_update == (void *)&SDL_UpdateTexture) real_update = NULL;
    if ((void *)real_destroy == (void *)&SDL_DestroyTexture) real_destroy = NULL;
    diag("resolve: dylib=%s sdl=%s create=%d update=%d destroy=%d query=%d", self.dli_fname,
         sdl_image ? sdl_image : "none", real_create != NULL, real_update != NULL, real_destroy != NULL,
         real_query != NULL);
    dlclose(me);

    // The checks run in this order and the first that fails turns capture off.
    char path[PATH_MAX];
    struct stat st;
    memset(&st, 0, sizeof st);
    const char *why = NULL;
    char *dir = NULL;
    int err = 0;
    uid_t kuid = (uid_t)-1;
    if (!realpath(self.dli_fname, path)) {
        why = "realpath";
        err = errno;
    } else if (!(dir = dirname(path))) {
        why = "dirname";
    } else if (stat(dir, &st) != 0) {
        why = "stat";
        err = errno;
    } else if ((err = kernel_euid(&kuid)) != 0) {
        why = "kuid";
    } else if (st.st_uid != kuid) {
        why = "owner";
    } else if ((st.st_mode & 077) != 0) {
        why = "mode";
    } else if (strlen(dir) >= sizeof g_dir) {
        why = "long";
    }
    if (why) {
        g_ring_off = 1;
    } else {
        strcpy(g_dir, dir);
        lapk_shm_name(g_dir, g_name);
    }
    diag("dir: capture=%s reason=%s errno=%d dir=%s owner=%u mode=%o euid=%u uid=%u kuid=%u ring=%s",
         why ? "off" : "on", why ? why : "none", err, dir ? dir : "none", (unsigned)st.st_uid,
         (unsigned)(st.st_mode & 07777), (unsigned)geteuid(), (unsigned)getuid(), (unsigned)kuid,
         why ? "none" : g_name);
}

static void retire_ring(void) {
    if (!g_ring) return;
    atomic_fetch_or_explicit(&g_ring->flags, LAPK_RETIRED, memory_order_release);
    shm_unlink(g_name);
    munmap(g_ring, g_ring_size);
    g_ring = NULL;
    g_ring_size = 0;
}

// make_ring creates a ring whose slots hold `bytes`. Called under g_mu.
static int make_ring(uint64_t bytes) {
    uint64_t stride = lapk_round_page(bytes);
    size_t total = (size_t)lapk_total_size(stride);
    uint64_t old_nonce = g_ring ? g_ring->nonce : 0;
    uint64_t replaced = g_ring ? atomic_load(&g_ring->rings_replaced) + 1 : 0;
    retire_ring();
    shm_unlink(g_name);  // a ring left by an engine that died
    int fd = shm_open(g_name, O_RDWR | O_CREAT | O_EXCL, 0600);
    if (fd < 0) {
        g_ring_step = "shm_open";
        g_ring_errno = errno;
        return -1;
    }
    if (ftruncate(fd, (off_t)total) != 0) {
        g_ring_step = "ftruncate";
        g_ring_errno = errno;
        close(fd);
        shm_unlink(g_name);
        return -1;
    }
    void *p = mmap(NULL, total, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
    if (p == MAP_FAILED) {
        g_ring_step = "mmap";
        g_ring_errno = errno;
    }
    close(fd);
    if (p == MAP_FAILED) {
        shm_unlink(g_name);
        return -1;
    }
    lapk_header *h = p;
    memset(h, 0, sizeof *h);
    h->version = LAPK_VERSION;
    h->slot_count = LAPK_SLOTS;
    h->header_size = LAPK_HEADER_SIZE;
    h->slot_capacity = bytes;
    h->slot_stride = stride;
    h->producer_pid = getpid();
    h->created_ns = now_ns();
    h->nonce = (old_nonce + 1) ^ ((uint64_t)arc4random() << 32);
    atomic_store_explicit(&h->rings_replaced, replaced, memory_order_relaxed);
    atomic_store_explicit(&h->state, 1, memory_order_relaxed);
    atomic_store_explicit(&h->front, 0, memory_order_relaxed);
    atomic_store_explicit(&h->back, 2, memory_order_relaxed);
    atomic_store_explicit((_Atomic uint32_t *)&h->magic, LAPK_MAGIC, memory_order_release);
    g_ring = h;
    g_ring_size = total;
    g_back = 2;
    g_last = -1;
    return 0;
}

// ensure_ring makes the first ring, or a larger one. Called under g_mu.
static int ensure_ring(uint64_t bytes) {
    if (g_ring_off) return -1;
    if (g_ring && bytes <= g_ring->slot_capacity) return 0;
    if (make_ring(bytes) != 0) {
        g_ring_off = 1;
        diag("ring: capture=off reason=%s errno=%d name=%s bytes=%llu", g_ring_step ? g_ring_step : "none",
             g_ring_errno, g_name, (unsigned long long)bytes);
        return -1;
    }
    diag("ring: made name=%s bytes=%llu", g_name, (unsigned long long)bytes);
    return 0;
}

static void copy_rows(uint8_t *dst, size_t dst_pitch, const uint8_t *src, size_t src_pitch, size_t row, int rows) {
    if (dst_pitch == row && src_pitch == row) {
        memcpy(dst, src, row * (size_t)rows);
        return;
    }
    for (int y = 0; y < rows; y++) memcpy(dst + y * dst_pitch, src + y * src_pitch, row);
}

// capture copies one texture update into the producer's slot and publishes
// it. Called under g_mu, after Google's SDL_UpdateTexture succeeded.
static void capture(SDL_Texture *t, const SDL_Rect *rect, const void *pixels, int pitch) {
    uint32_t fmt = 0;
    int w = 0, h = 0;
    if (!real_query) {
        if (diag_once(DIAG_NO_QUERY)) diag("update: not captured, no SDL_QueryTexture");
        return;
    }
    int qrc = real_query(t, &fmt, NULL, &w, &h);
    if (qrc != 0 || w <= 0 || h <= 0) {
        if (diag_once(DIAG_QUERY_FAILED)) diag("update: not captured, SDL_QueryTexture rc=%d size=%dx%d", qrc, w, h);
        return;
    }
    if (fmt != LAPK_FMT_ARGB8888) {
        if (g_ring) atomic_fetch_add_explicit(&g_ring->ignored_format, 1, memory_order_relaxed);
        if (g_diag && g_diag_nformats < DIAG_MAX_FORMATS) {
            int seen = 0;
            for (int i = 0; i < g_diag_nformats; i++) seen |= g_diag_formats[i] == fmt;
            if (!seen) {
                g_diag_formats[g_diag_nformats++] = fmt;
                diag("update: not captured, format=0x%08x size=%dx%d, want 0x%08x", fmt, w, h, LAPK_FMT_ARGB8888);
            }
        }
        return;
    }
    int64_t area = (int64_t)w * h;
    if (t != g_tex) {
        if (g_tex && area < g_area) {
            if (g_ring) atomic_fetch_add_explicit(&g_ring->ignored_small, 1, memory_order_relaxed);
            if (diag_once(DIAG_SMALL)) diag("update: not captured, %dx%d is smaller than the texture followed", w, h);
            return;
        }
        g_tex = t;
        g_area = area;
        free(g_shadow);
        g_shadow = NULL;
        g_shadow_size = 0;
    }
    size_t row = (size_t)w * 4;
    size_t bytes = row * (size_t)h;
    if (ensure_ring(bytes) != 0) return;

    int full = !rect || (rect->x <= 0 && rect->y <= 0 && rect->x + rect->w >= w && rect->y + rect->h >= h);
    const uint8_t *src = pixels;
    size_t src_pitch = (size_t)pitch;
    if (!full) {
        atomic_fetch_add_explicit(&g_ring->partial_updates, 1, memory_order_relaxed);
        if (!g_shadow || g_shadow_size != bytes) {
            free(g_shadow);
            g_shadow = calloc(1, bytes);
            g_shadow_size = g_shadow ? bytes : 0;
            if (!g_shadow) return;
            // Start from the last frame published, when it is this texture's
            // size. Only the producer writes slots, and it will not write
            // that one again until it comes back as the back slot.
            lapk_slot *prev = g_last >= 0 ? &g_ring->slots[g_last] : NULL;
            if (prev && prev->width == (uint32_t)w && prev->height == (uint32_t)h)
                memcpy(g_shadow, lapk_slot_data(g_ring, (uint32_t)g_last), bytes);
        }
        int x0 = rect->x < 0 ? 0 : rect->x, y0 = rect->y < 0 ? 0 : rect->y;
        int x1 = rect->x + rect->w > w ? w : rect->x + rect->w;
        int y1 = rect->y + rect->h > h ? h : rect->y + rect->h;
        if (x1 <= x0 || y1 <= y0) return;
        // pixels is the rect's top-left corner; skip what fell outside the texture.
        const uint8_t *s = src + (size_t)(y0 - rect->y) * src_pitch + (size_t)(x0 - rect->x) * 4;
        copy_rows(g_shadow + (size_t)y0 * row + (size_t)x0 * 4, row, s, src_pitch, (size_t)(x1 - x0) * 4, y1 - y0);
        src = g_shadow;
        src_pitch = row;
    } else if (g_shadow) {
        // Once partial updates have been seen, keep the whole picture current.
        copy_rows(g_shadow, row, src, src_pitch, row, h);
        src = g_shadow;
        src_pitch = row;
    }

    lapk_header *r = g_ring;
    lapk_slot *slot = &r->slots[g_back];
    uint32_t seq = atomic_load_explicit(&slot->seq, memory_order_relaxed);
    atomic_store_explicit(&slot->seq, seq + 1, memory_order_relaxed);
    atomic_thread_fence(memory_order_release);
    copy_rows(lapk_slot_data(r, g_back), row, src, src_pitch, row, h);
    uint64_t ns = now_ns();
    slot->width = (uint32_t)w;
    slot->height = (uint32_t)h;
    slot->pitch = (uint32_t)row;
    slot->format = fmt;
    slot->bytes = (uint32_t)bytes;
    slot->capture_ns = ns;
    slot->frame_no = ++g_frame_no;
    atomic_store_explicit(&slot->seq, seq + 2, memory_order_release);

    // back reads 3 while the swap is in flight, so a consumer that derives its
    // front from state and back (ringread.c) waits instead of trusting a back
    // that is about to change.
    atomic_store_explicit(&r->back, 3, memory_order_relaxed);
    uint32_t old = atomic_exchange_explicit(&r->state, g_back | LAPK_FRESH, memory_order_acq_rel);
    g_last = (int)g_back;
    g_back = old & 3;
    atomic_store_explicit(&r->back, g_back, memory_order_release);
    atomic_store_explicit(&r->last_width, (uint32_t)w, memory_order_relaxed);
    atomic_store_explicit(&r->last_height, (uint32_t)h, memory_order_relaxed);
    atomic_store_explicit(&r->last_publish_ns, ns, memory_order_relaxed);
    atomic_fetch_add_explicit(&r->frames_published, 1, memory_order_release);
    if (diag_once(DIAG_FIRST_FRAME)) diag("frame: first published size=%dx%d full=%d", w, h, full);
}

EXPORT SDL_Texture *SDL_CreateTexture(SDL_Renderer *renderer, uint32_t format, int access, int w, int h) {
    pthread_once(&g_once, resolve);
    if (!real_create) {
        if (diag_once(DIAG_NO_CREATE)) diag("create: no SDL_CreateTexture to call");
        return NULL;
    }
    SDL_Texture *t = real_create(renderer, format, access, w, h);
    if (g_diag && atomic_load_explicit(&g_diag_creates, memory_order_relaxed) < DIAG_MAX_CREATES &&
        atomic_fetch_add_explicit(&g_diag_creates, 1, memory_order_relaxed) < DIAG_MAX_CREATES)
        diag("create: format=0x%08x access=%d size=%dx%d result=%s", format, access, w, h, t ? "ok" : "null");
    if (t && format == LAPK_FMT_ARGB8888 && w > 0 && h > 0) {
        // Make the ring now, so -health can tell "loaded, no frames yet"
        // from "never loaded" before the first update.
        pthread_mutex_lock(&g_mu);
        if (ensure_ring((uint64_t)w * 4 * (uint64_t)h) == 0)
            atomic_fetch_add_explicit(&g_ring->textures_created, 1, memory_order_relaxed);
        pthread_mutex_unlock(&g_mu);
    } else if (t) {
        pthread_mutex_lock(&g_mu);
        if (g_ring) atomic_fetch_add_explicit(&g_ring->textures_created, 1, memory_order_relaxed);
        pthread_mutex_unlock(&g_mu);
    }
    return t;
}

EXPORT int SDL_UpdateTexture(SDL_Texture *t, const SDL_Rect *rect, const void *pixels, int pitch) {
    pthread_once(&g_once, resolve);
    if (!real_update) {
        if (diag_once(DIAG_NO_UPDATE)) diag("update: no SDL_UpdateTexture to call");
        return -1;
    }
    int rc = real_update(t, rect, pixels, pitch);
    if (diag_once(DIAG_FIRST_UPDATE))
        diag("update: first rc=%d texture=%d rect=%d pixels=%d pitch=%d capture=%s", rc, t != NULL, rect != NULL,
             pixels != NULL, pitch, g_ring_off ? "off" : "on");
    if (rc != 0 && diag_once(DIAG_UPDATE_FAILED)) diag("update: SDL_UpdateTexture rc=%d, not captured", rc);
    if (rc == 0 && t && pixels && pitch > 0 && !g_ring_off) {
        pthread_mutex_lock(&g_mu);
        capture(t, rect, pixels, pitch);
        pthread_mutex_unlock(&g_mu);
    }
    return rc;
}

EXPORT void SDL_DestroyTexture(SDL_Texture *t) {
    pthread_once(&g_once, resolve);
    pthread_mutex_lock(&g_mu);
    if (t && t == g_tex) {
        g_tex = NULL;
        g_area = 0;
        free(g_shadow);
        g_shadow = NULL;
        g_shadow_size = 0;
    }
    pthread_mutex_unlock(&g_mu);
    if (real_destroy) real_destroy(t);
}
