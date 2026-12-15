// A stand-in for Google's libSDL2-2.0.0.dylib with the same install name, so
// the capture dylib's pass-through and ring can be tested without the apksim
// pack. It implements only the texture calls the capture dylib wraps, plus
// counters the fake engine reads back through the re-export.

#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#define EXPORT __attribute__((visibility("default")))

typedef struct {
    uint32_t format;
    int access, w, h;
    uint64_t sum;  // a checksum of what the last update wrote
} SDL_Texture;
typedef struct {
    int x, y, w, h;
} SDL_Rect;

static int updates, creates, destroys;

EXPORT const char *SDL_GetError(void) { return "fake"; }
EXPORT int SDL_Init(uint32_t flags) { (void)flags; return 0; }

EXPORT SDL_Texture *SDL_CreateTexture(void *renderer, uint32_t format, int access, int w, int h) {
    (void)renderer;
    SDL_Texture *t = calloc(1, sizeof *t);
    t->format = format;
    t->access = access;
    t->w = w;
    t->h = h;
    creates++;
    return t;
}

EXPORT int SDL_QueryTexture(SDL_Texture *t, uint32_t *format, int *access, int *w, int *h) {
    if (!t) return -1;
    if (format) *format = t->format;
    if (access) *access = t->access;
    if (w) *w = t->w;
    if (h) *h = t->h;
    return 0;
}

EXPORT int SDL_UpdateTexture(SDL_Texture *t, const SDL_Rect *rect, const void *pixels, int pitch) {
    if (!t || !pixels) return -1;
    int rh = rect ? rect->h : t->h;
    int rw = rect ? rect->w : t->w;
    const uint8_t *p = pixels;
    uint64_t sum = 0;
    for (int y = 0; y < rh; y++)
        for (int x = 0; x < rw * 4; x++) sum += p[(size_t)y * (size_t)pitch + (size_t)x];
    t->sum = sum;
    updates++;
    return 0;
}

EXPORT void SDL_DestroyTexture(SDL_Texture *t) {
    destroys++;
    free(t);
}

EXPORT int fake_sdl_updates(void) { return updates; }
EXPORT int fake_sdl_creates(void) { return creates; }
EXPORT int fake_sdl_destroys(void) { return destroys; }
EXPORT uint64_t fake_sdl_sum(SDL_Texture *t) { return t ? t->sum : 0; }
