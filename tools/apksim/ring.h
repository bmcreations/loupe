// The frame ring between loupe-apksim-capture.dylib, which runs inside
// apksim_engine, and loupe-apksim-enc, which encodes it. One layout, shared by
// the dylib, the encoder's reader (enc/ringread.c) and the tests.
//
// The ring is a POSIX shared memory object, not a file, so 60 frames a second
// of pixels never reach the disk. Its name comes from the directory the
// dylib copy sits in: lapk_shm_name hashes that directory's realpath, so the
// producer and the encoder (given -ring <dir>) agree without an environment
// variable. The producer creates it O_EXCL with mode 0600, and only when the
// directory is owned by the producer's uid with no group or other bits.
//
// Three slots, each a full frame of BGRA bytes (SDL_PIXELFORMAT_ARGB8888 in
// little-endian memory), tightly packed: pitch is width * 4. The producer never
// waits. Slot ownership is a triple buffer: `state` holds the middle slot's
// index and a fresh bit; the producer swaps its finished slot into the middle,
// and the consumer swaps its slot for a fresh middle. Each slot also carries a
// seqlock count (odd while being written) so a reader can tell a torn copy.
//
// A ring is replaced, never resized: a larger frame makes the producer set
// LAPK_RETIRED on the old one, unlink the name and create a new object under
// it. A reader that sees LAPK_RETIRED reopens.

#ifndef LOUPE_APKSIM_RING_H
#define LOUPE_APKSIM_RING_H

#include <stdatomic.h>
#include <stdint.h>
#include <string.h>

#define LAPK_MAGIC 0x4b50414cu  // "LAPK" in little-endian memory
#define LAPK_VERSION 1u
#define LAPK_SLOTS 3u
#define LAPK_HEADER_SIZE 16384u  // one arm64 page; slot data starts here
#define LAPK_FMT_ARGB8888 0x16362004u
#define LAPK_FRESH 4u    // in state: the middle slot holds an unread frame
#define LAPK_RETIRED 1u  // in flags: reopen by name

typedef struct {
    _Atomic uint32_t seq;  // odd while the producer writes the slot
    uint32_t width;
    uint32_t height;
    uint32_t pitch;   // bytes per row, always width * 4
    uint32_t format;  // LAPK_FMT_ARGB8888
    uint32_t bytes;   // pitch * height
    uint64_t capture_ns;  // CLOCK_UPTIME_RAW when the engine updated the texture
    uint64_t frame_no;    // 1 for the first frame the producer published
    uint8_t reserved[24];
} lapk_slot;  // 64 bytes

typedef struct {
    uint32_t magic;  // written last, with release order, once the rest is set
    uint32_t version;
    uint32_t slot_count;
    uint32_t header_size;
    uint64_t slot_capacity;  // bytes of pixel data each slot holds
    uint64_t slot_stride;    // distance between slots' data, page aligned
    int32_t producer_pid;
    _Atomic uint32_t flags;  // LAPK_RETIRED
    uint64_t created_ns;     // CLOCK_UPTIME_RAW
    uint64_t nonce;          // changes with every ring the producer creates

    // Counters, for the encoder's -health report.
    _Atomic uint64_t frames_published;
    _Atomic uint64_t textures_created;  // SDL_CreateTexture calls, any format
    _Atomic uint64_t ignored_format;    // updates to a texture not ARGB8888
    _Atomic uint64_t ignored_small;     // updates to a smaller texture than the one followed
    _Atomic uint64_t partial_updates;   // updates with a rect short of the whole texture
    _Atomic uint64_t rings_replaced;    // earlier rings this producer retired for a larger frame
    _Atomic uint64_t last_publish_ns;
    _Atomic uint32_t last_width;
    _Atomic uint32_t last_height;

    // The three slot indexes are always 0, 1 and 2 in some order. Only the
    // producer moves middle and back, and only the consumer moves front, so a
    // new consumer works its front out as 3 - middle - back (ringread.c).
    _Atomic uint32_t state;  // middle slot index | LAPK_FRESH
    _Atomic uint32_t front;  // the consumer's slot; a diagnostic, stale if a consumer dies mid-swap
    _Atomic uint32_t back;   // the producer's slot, or 3 while it swaps

    uint8_t reserved[60];
    lapk_slot slots[LAPK_SLOTS];
} lapk_header;

_Static_assert(sizeof(lapk_slot) == 64, "lapk_slot layout");
_Static_assert(sizeof(lapk_header) <= LAPK_HEADER_SIZE, "lapk_header fits its page");

static inline uint8_t *lapk_slot_data(lapk_header *h, uint32_t i) {
    return (uint8_t *)h + h->header_size + (uint64_t)i * h->slot_stride;
}

static inline uint64_t lapk_round_page(uint64_t n) {
    return (n + LAPK_HEADER_SIZE - 1) / LAPK_HEADER_SIZE * LAPK_HEADER_SIZE;
}

static inline uint64_t lapk_total_size(uint64_t slot_stride) {
    return LAPK_HEADER_SIZE + LAPK_SLOTS * slot_stride;
}

// lapk_shm_name writes the shared memory name for a ring directory's realpath:
// "/lapk-" and 16 hex digits of its 64-bit FNV-1a hash, 22 characters, under
// macOS's 31-character limit.
static inline void lapk_shm_name(const char *realdir, char out[32]) {
    uint64_t h = 0xcbf29ce484222325ull;
    for (const unsigned char *p = (const unsigned char *)realdir; *p; p++) {
        h ^= *p;
        h *= 0x100000001b3ull;
    }
    static const char hex[] = "0123456789abcdef";
    memcpy(out, "/lapk-", 6);
    for (int i = 0; i < 16; i++) out[6 + i] = hex[(h >> (60 - 4 * i)) & 0xf];
    out[22] = 0;
}

#endif
