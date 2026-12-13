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
// captures only when that directory is owned by its uid with no group or
// other bits (loupe makes one 0700 directory per instance and copies the dylib
// into it), so a dylib loaded from a shared build directory passes through.

#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <libgen.h>
#include <limits.h>
#include <pthread.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/stat.h>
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

// resolve finds Google's functions. A direct call would bind to the
// definitions above, so it looks up a symbol this dylib only re-exports
// (SDL_GetError) to learn which image is Google's, then asks that image.
static void resolve(void) {
    Dl_info self;
    if (!dladdr((const void *)&SDL_UpdateTexture, &self) || !self.dli_fname) return;
    void *me = dlopen(self.dli_fname, RTLD_LAZY | RTLD_NOLOAD);
    if (!me) return;
    void *probe = dlsym(me, "SDL_GetError");
    Dl_info sdl;
    if (probe && dladdr(probe, &sdl) && sdl.dli_fname && sdl.dli_fbase != self.dli_fbase) {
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
    dlclose(me);

    char path[PATH_MAX];
    struct stat st;
    if (!realpath(self.dli_fname, path)) {
        g_ring_off = 1;
        return;
    }
    char *dir = dirname(path);
    if (!dir || stat(dir, &st) != 0 || st.st_uid != geteuid() || (st.st_mode & 077) != 0 ||
        strlen(dir) >= sizeof g_dir) {
        g_ring_off = 1;
        return;
    }
    strcpy(g_dir, dir);
    lapk_shm_name(g_dir, g_name);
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
    if (fd < 0) return -1;
    if (ftruncate(fd, (off_t)total) != 0) {
        close(fd);
        shm_unlink(g_name);
        return -1;
    }
    void *p = mmap(NULL, total, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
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
        return -1;
    }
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
    if (!real_query || real_query(t, &fmt, NULL, &w, &h) != 0 || w <= 0 || h <= 0) return;
    if (fmt != LAPK_FMT_ARGB8888) {
        if (g_ring) atomic_fetch_add_explicit(&g_ring->ignored_format, 1, memory_order_relaxed);
        return;
    }
    int64_t area = (int64_t)w * h;
    if (t != g_tex) {
        if (g_tex && area < g_area) {
            if (g_ring) atomic_fetch_add_explicit(&g_ring->ignored_small, 1, memory_order_relaxed);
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
}

EXPORT SDL_Texture *SDL_CreateTexture(SDL_Renderer *renderer, uint32_t format, int access, int w, int h) {
    pthread_once(&g_once, resolve);
    if (!real_create) return NULL;
    SDL_Texture *t = real_create(renderer, format, access, w, h);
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
    if (!real_update) return -1;
    int rc = real_update(t, rect, pixels, pitch);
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
