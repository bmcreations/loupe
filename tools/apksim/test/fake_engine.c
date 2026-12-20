// fake_engine stands in for apksim_engine in tests: it loads a capture dylib
// by path with dlopen and looks up SDL by name with dlsym, as the engine does
// with DROIDSIM_SDL2_LIB, then drives textures with synthetic frames. Build it
// with an rpath to the directory holding libSDL2-2.0.0.dylib (the fake one, or
// Google's for the optional real-SDL test). It never runs apksim.
//
//   fake_engine <capture.dylib> resolve
//       Prints one JSON line: whether every SDL function the engine and
//       libandroid_runtime look up resolves, and where the wrapped ones land.
//   fake_engine <capture.dylib> frames <w> <h> <n> <fps> [extras] [hold-ms] [format]
//       Updates one streaming ARGB8888 texture n times at fps (0 = flat out),
//       each frame lapk_pattern(i), with a padded source pitch. extras adds a
//       smaller ARGB8888 texture, an ABGR8888 texture and a partial update.
//       Then checks the ring from the outside and prints one JSON line. It
//       holds the process for hold-ms before exiting, so an encoder can read.
//       format, in hex, gives the texture another pixel format.
//   fake_engine <ring-dir> interrupt-reader
//       Plays a consumer killed mid-acquire: takes the consumer lock, swaps
//       the slot the last consumer left (its front) for the fresh middle, as
//       lapk_acquire's exchange does, and exits without doing anything after
//       the exchange. Prints one JSON line. Loads no dylib.

#include <dlfcn.h>
#include <fcntl.h>
#include <libgen.h>
#include <limits.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/file.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

#include "../ring.h"
#include "pattern.h"

typedef struct {
    int x, y, w, h;
} SDL_Rect;

static const char *engine_syms[] = {
    "SDL_Init", "SDL_GetError", "SDL_SetHint", "SDL_GetCurrentVideoDriver", "SDL_GetDisplayUsableBounds",
    "SDL_GetWindowDisplayIndex", "SDL_GetDesktopDisplayMode", "SDL_CreateWindow", "SDL_SetWindowTitle",
    "SDL_SetWindowSize", "SDL_GetModState", "SDL_ShowWindow", "SDL_HideWindow", "SDL_GetWindowID",
    "SDL_GetWindowWMInfo", "SDL_CreateRenderer", "SDL_GetRendererInfo", "SDL_RenderSetLogicalSize",
    "SDL_SetRenderDrawColor", "SDL_RenderClear", "SDL_RenderCopy", "SDL_RenderPresent", "SDL_CreateTexture",
    "SDL_DestroyTexture", "SDL_UpdateTexture", "SDL_WaitEvent", "SDL_PollEvent", "SDL_PushEvent",
    "SDL_RegisterEvents", "SDL_EventState", "SDL_free", "SDL_RaiseWindow", "SDL_StartTextInput",
    "SDL_SetClipboardText", "SDL_GetClipboardText", "SDL_GetRendererOutputSize",
    // libandroid_runtime's audio
    "SDL_InitSubSystem", "SDL_OpenAudioDevice", "SDL_PauseAudioDevice", "SDL_CloseAudioDevice",
    "SDL_GetCurrentAudioDriver",
};

static const char *image_of(void *addr) {
    Dl_info info;
    if (!addr || !dladdr(addr, &info) || !info.dli_fname) return "?";
    const char *slash = strrchr(info.dli_fname, '/');
    return slash ? slash + 1 : info.dli_fname;
}

static int resolve(void *h) {
    int missing = 0;
    printf("{\"missing\":[");
    for (size_t i = 0; i < sizeof engine_syms / sizeof *engine_syms; i++) {
        if (!dlsym(h, engine_syms[i])) printf("%s\"%s\"", missing++ ? "," : "", engine_syms[i]);
    }
    printf("],\"SDL_UpdateTexture\":\"%s\",\"SDL_CreateTexture\":\"%s\",\"SDL_DestroyTexture\":\"%s\","
           "\"SDL_QueryTexture\":\"%s\",\"SDL_GetError\":\"%s\"}\n",
           image_of(dlsym(h, "SDL_UpdateTexture")), image_of(dlsym(h, "SDL_CreateTexture")),
           image_of(dlsym(h, "SDL_DestroyTexture")), image_of(dlsym(h, "SDL_QueryTexture")),
           image_of(dlsym(h, "SDL_GetError")));
    return 0;
}

typedef void *(*create_fn)(void *, uint32_t, int, int, int);
typedef int (*update_fn)(void *, const SDL_Rect *, const void *, int);
typedef void (*destroy_fn)(void *);
typedef int (*init_fn)(uint32_t);
typedef void *(*window_fn)(const char *, int, int, int, int, uint32_t);
typedef void *(*renderer_fn)(void *, int, uint32_t);
typedef int (*count_fn)(void);

#define SDL_INIT_VIDEO 0x20u
#define SDL_WINDOW_HIDDEN 0x8u
#define SDL_RENDERER_SOFTWARE 0x1u
#define SDL_TEXTUREACCESS_STREAMING 1
#define FMT_ABGR8888 0x16762004u

static void sleep_ns(uint64_t ns) {
    struct timespec ts = {(time_t)(ns / 1000000000ull), (long)(ns % 1000000000ull)};
    nanosleep(&ts, NULL);
}

// check_ring opens the ring the way the encoder does and compares the newest
// slot with the pattern of the last frame published.
static void check_ring(const char *dylib, int w, int h, int n, int expect_partial) {
    char path[PATH_MAX], name[32];
    if (!realpath(dylib, path)) {
        printf("\"ring\":\"no realpath\"");
        return;
    }
    lapk_shm_name(dirname(path), name);
    int fd = shm_open(name, O_RDONLY);
    if (fd < 0) {
        printf("\"ring\":\"absent\"");
        return;
    }
    struct stat st;
    fstat(fd, &st);
    lapk_header *r = mmap(NULL, (size_t)st.st_size, PROT_READ, MAP_SHARED, fd, 0);
    close(fd);
    if (r == MAP_FAILED) {
        printf("\"ring\":\"mmap failed\"");
        return;
    }
    uint32_t state = atomic_load(&r->state);
    uint32_t mid = state & 3;
    lapk_slot *s = &r->slots[mid];
    const uint8_t *px = lapk_slot_data(r, mid);
    long bad = 0;
    for (int y = 0; y < (int)s->height && y < h; y++)
        for (int x = 0; x < (int)s->width && x < w; x++) {
            uint32_t v;
            memcpy(&v, px + (size_t)y * s->pitch + (size_t)x * 4, 4);
            uint32_t want = lapk_pattern(expect_partial ? n : (int)s->frame_no, x, y);
            if (expect_partial && x >= 8 && x < 24 && y >= 4 && y < 12) want = 0xff00ff00u;
            if (v != want) bad++;
        }
    printf("\"ring\":\"ok\",\"name\":\"%s\",\"mode\":\"%o\",\"magic\":%u,\"version\":%u,\"pid_match\":%s,"
           "\"fresh\":%s,\"frames_published\":%llu,\"frame_no\":%llu,\"width\":%u,\"height\":%u,\"pitch\":%u,"
           "\"format\":%u,\"seq\":%u,\"bad_pixels\":%ld,\"textures_created\":%llu,\"ignored_format\":%llu,"
           "\"ignored_small\":%llu,\"partial_updates\":%llu,\"capture_ns_set\":%s,\"slot_capacity\":%llu",
           name, (unsigned)(st.st_mode & 0777), r->magic, r->version, r->producer_pid == getpid() ? "true" : "false",
           (state & LAPK_FRESH) ? "true" : "false", (unsigned long long)atomic_load(&r->frames_published),
           (unsigned long long)s->frame_no, s->width, s->height, s->pitch, s->format,
           (unsigned)atomic_load(&s->seq), bad, (unsigned long long)atomic_load(&r->textures_created),
           (unsigned long long)atomic_load(&r->ignored_format), (unsigned long long)atomic_load(&r->ignored_small),
           (unsigned long long)atomic_load(&r->partial_updates), s->capture_ns ? "true" : "false",
           (unsigned long long)r->slot_capacity);
    munmap(r, (size_t)st.st_size);
}

// interrupt_reader is the interrupt-reader mode. The front it gives back is
// the one the header says the last consumer holds, which is right when that
// consumer finished its acquire.
static int interrupt_reader(const char *dir) {
    char path[PATH_MAX], name[32], lock[PATH_MAX + 16];
    if (!realpath(dir, path)) {
        printf("{\"error\":\"no realpath\"}\n");
        return 1;
    }
    snprintf(lock, sizeof lock, "%s/consumer.lock", path);
    int lfd = open(lock, O_RDWR | O_CREAT | O_NOFOLLOW | O_CLOEXEC, 0600);
    if (lfd < 0 || flock(lfd, LOCK_EX | LOCK_NB) != 0) {
        printf("{\"error\":\"consumer lock\"}\n");
        return 1;
    }
    lapk_shm_name(path, name);
    int fd = shm_open(name, O_RDWR);
    struct stat st;
    if (fd < 0 || fstat(fd, &st) != 0) {
        printf("{\"error\":\"no ring\"}\n");
        return 1;
    }
    lapk_header *r = mmap(NULL, (size_t)st.st_size, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
    close(fd);
    if (r == MAP_FAILED) {
        printf("{\"error\":\"mmap failed\"}\n");
        return 1;
    }
    uint32_t state = atomic_load(&r->state);
    if (!(state & LAPK_FRESH)) {
        printf("{\"swapped\":false}\n");
        return 0;
    }
    uint32_t front = atomic_load(&r->front) & 3;
    uint32_t old = atomic_exchange_explicit(&r->state, front, memory_order_acq_rel);
    printf("{\"swapped\":true,\"gave\":%u,\"took\":%u}\n", front, old & 3);
    fflush(stdout);
    _exit(0);  // the lock goes with the process, as a killed reader's does
}

int main(int argc, char **argv) {
    if (argc < 3) {
        fprintf(stderr, "usage: fake_engine <capture.dylib> resolve|frames ... | <ring-dir> interrupt-reader\n");
        return 2;
    }
    if (strcmp(argv[2], "interrupt-reader") == 0) return interrupt_reader(argv[1]);
    void *h = dlopen(argv[1], RTLD_NOW | RTLD_LOCAL);
    if (!h) {
        fprintf(stderr, "dlopen: %s\n", dlerror());
        return 1;
    }
    if (strcmp(argv[2], "resolve") == 0) return resolve(h);
    if (strcmp(argv[2], "frames") != 0 || argc < 7) {
        fprintf(stderr, "usage: fake_engine <capture.dylib> frames <w> <h> <n> <fps> [extras] [hold-ms] [format]\n");
        return 2;
    }
    int w = atoi(argv[3]), hgt = atoi(argv[4]), n = atoi(argv[5]), fps = atoi(argv[6]);
    int extras = argc > 7 && atoi(argv[7]) != 0;
    int hold_ms = argc > 8 ? atoi(argv[8]) : 0;
    uint32_t format = argc > 9 ? (uint32_t)strtoul(argv[9], NULL, 16) : LAPK_FMT_ARGB8888;

    create_fn create = (create_fn)dlsym(h, "SDL_CreateTexture");
    update_fn update = (update_fn)dlsym(h, "SDL_UpdateTexture");
    destroy_fn destroy = (destroy_fn)dlsym(h, "SDL_DestroyTexture");
    init_fn init = (init_fn)dlsym(h, "SDL_Init");
    window_fn window = (window_fn)dlsym(h, "SDL_CreateWindow");
    renderer_fn renderer = (renderer_fn)dlsym(h, "SDL_CreateRenderer");
    if (!create || !update || !destroy) {
        fprintf(stderr, "missing texture functions\n");
        return 1;
    }
    void *ren = NULL;
    if (window && renderer && init) {
        // Google's SDL: the dummy video driver and the software renderer, as
        // the engine runs under SDL_VIDEODRIVER=dummy.
        if (init(SDL_INIT_VIDEO) != 0) {
            fprintf(stderr, "SDL_Init failed\n");
            return 1;
        }
        void *win = window("fake", 0, 0, w, hgt, SDL_WINDOW_HIDDEN);
        ren = win ? renderer(win, -1, SDL_RENDERER_SOFTWARE) : NULL;
        if (!ren) {
            fprintf(stderr, "no renderer\n");
            return 1;
        }
    }
    void *tex = create(ren, format, SDL_TEXTUREACCESS_STREAMING, w, hgt);
    if (!tex) {
        fprintf(stderr, "SDL_CreateTexture failed\n");
        return 1;
    }
    int pitch = w * 4 + 64;  // a padded source row, as SDL surfaces often have
    uint8_t *buf = calloc((size_t)hgt, (size_t)pitch);
    int failed = 0;
    uint64_t gap = fps > 0 ? 1000000000ull / (uint64_t)fps : 0;
    uint64_t next = clock_gettime_nsec_np(CLOCK_UPTIME_RAW);
    for (int i = 1; i <= n; i++) {
        for (int y = 0; y < hgt; y++)
            for (int x = 0; x < w; x++) {
                uint32_t v = lapk_pattern(i, x, y);
                memcpy(buf + (size_t)y * (size_t)pitch + (size_t)x * 4, &v, 4);
            }
        if (update(tex, NULL, buf, pitch) != 0) failed++;
        if (gap) {  // paced against a deadline, so the fill does not slow the rate
            next += gap;
            uint64_t now = clock_gettime_nsec_np(CLOCK_UPTIME_RAW);
            if (next > now) sleep_ns(next - now);
        }
    }
    int partial = 0;
    if (extras) {
        // Ignored: a smaller ARGB8888 texture and one in another format.
        void *small = create(ren, LAPK_FMT_ARGB8888, SDL_TEXTUREACCESS_STREAMING, 16, 16);
        void *other = create(ren, FMT_ABGR8888, SDL_TEXTUREACCESS_STREAMING, w, hgt);
        if (small && update(small, NULL, buf, pitch) != 0) failed++;
        if (other && update(other, NULL, buf, pitch) != 0) failed++;
        if (small) destroy(small);
        if (other) destroy(other);
        // A partial update: a 16x8 green rect at (8,4) over frame n.
        uint32_t green[16 * 8];
        for (int i = 0; i < 16 * 8; i++) green[i] = 0xff00ff00u;
        SDL_Rect rect = {8, 4, 16, 8};
        if (update(tex, &rect, green, 16 * 4) != 0) failed++;
        partial = 1;
    }
    count_fn updates = (count_fn)dlsym(h, "fake_sdl_updates");
    printf("{\"updates_failed\":%d,\"passthrough\":%d,", failed, updates ? updates() : -1);
    // After the partial update the newest slot is frame n's pattern with the
    // green rect over it: the producer starts its shadow from frame n.
    check_ring(argv[1], w, hgt, n, partial);
    printf("}\n");
    fflush(stdout);
    if (hold_ms > 0) sleep_ns((uint64_t)hold_ms * 1000000ull);
    destroy(tex);
    return 0;
}
