// The encoder's side of the frame ring (../ring.h), in C so the shared
// layout's atomics and seqlock are read the way the producer writes them.
// Swift imports this header through -import-objc-header.

#ifndef LOUPE_APKSIM_RINGREAD_H
#define LOUPE_APKSIM_RINGREAD_H

#include <stddef.h>
#include <stdint.h>

typedef struct lapk_reader lapk_reader;

enum {
    LAPK_OK = 0,
    LAPK_ERR_DIR = 1,      // the directory is missing, not ours, or open to others
    LAPK_ERR_ABSENT = 2,   // no ring: the dylib never made one
    LAPK_ERR_BAD = 3,      // the object is not a ring of this version, or not ours
    LAPK_ERR_LOCKED = 4,   // another consumer holds the ring
    LAPK_ERR_SYS = 5,      // mmap or similar failed
};

typedef struct {
    uint32_t width, height, pitch;
    uint64_t capture_ns;
    uint64_t frame_no;
} lapk_frame;

typedef struct {
    int32_t producer_pid;
    int producer_alive;
    int retired;
    uint64_t created_ns, now_ns;
    uint64_t frames_published, textures_created, ignored_format, ignored_small, partial_updates, rings_replaced;
    uint64_t last_publish_ns;
    uint32_t last_width, last_height;
    uint64_t slot_capacity;
    char name[32];
} lapk_stats;

// lapk_name writes the ring's shared memory name for a directory, or returns
// LAPK_ERR_DIR.
int lapk_name(const char *dir, char out[32]);

// lapk_open maps the ring for dir. consumer takes the directory's consumer
// lock (one encoder per ring) and may swap slots; without it the reader only
// reads counters (-health). On failure returns NULL and sets *err.
lapk_reader *lapk_open(const char *dir, int consumer, int *err);
void lapk_close(lapk_reader *r);

// lapk_stats_read fills st from the ring's header.
void lapk_stats_read(lapk_reader *r, lapk_stats *st);

// lapk_retired reports whether the producer replaced this ring.
int lapk_retired(lapk_reader *r);

// lapk_replaced reports whether the ring is retired, or its name was
// removed or now names a newer ring.
int lapk_replaced(lapk_reader *r);

// lapk_acquire takes a fresh frame if the producer published one since the
// last call, returning 1 and its size in f; 0 when nothing is new. A reader's
// first call with nothing fresh returns the frame the previous consumer took
// last, so a reader that starts on a still screen still gets a picture.
int lapk_acquire(lapk_reader *r, lapk_frame *f);

// lapk_current describes the frame last acquired, for a re-encode. Returns 0
// when none has been.
int lapk_current(lapk_reader *r, lapk_frame *f);

// lapk_copy copies the acquired frame's rows into dst (dst_pitch bytes a row)
// and returns 1, or 0 when the producer overwrote it mid-copy.
int lapk_copy(lapk_reader *r, void *dst, size_t dst_pitch);

// lapk_unlink removes dir's ring name, for cleanup after the engine stops.
// Returns 0 when it was removed or was not there.
int lapk_unlink(const char *dir);

uint64_t lapk_now_ns(void);

#endif
