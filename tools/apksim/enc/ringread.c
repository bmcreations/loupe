#include "ringread.h"

#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/file.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

#include "../ring.h"

struct lapk_reader {
    lapk_header *h;
    size_t size;
    int consumer;
    int lock_fd;
    uint32_t front;
    int have;     // front holds a frame acquired by this reader
    int started;  // lapk_acquire has run once
    lapk_frame cur;
    uint64_t nonce;
    char name[32];
};

uint64_t lapk_now_ns(void) { return clock_gettime_nsec_np(CLOCK_UPTIME_RAW); }

static int real_dir(const char *dir, char out[PATH_MAX]) {
    struct stat st;
    if (!realpath(dir, out) || stat(out, &st) != 0 || !S_ISDIR(st.st_mode) || st.st_uid != geteuid() ||
        (st.st_mode & 077) != 0)
        return LAPK_ERR_DIR;
    return LAPK_OK;
}

int lapk_name(const char *dir, char out[32]) {
    char path[PATH_MAX];
    int rc = real_dir(dir, path);
    if (rc != LAPK_OK) return rc;
    lapk_shm_name(path, out);
    return LAPK_OK;
}

// find_front works out the slot the last consumer left, with the consumer lock
// held. h->front cannot be trusted for it: a consumer killed between its swap
// of state and its store to h->front leaves the slot it gave back there. The
// producer moves middle and back only between the two slots that are not the
// front, so whenever back is a slot index other than middle, the front is the
// remaining one, however the two loads interleave with publishes. back equals
// middle, or reads 3, only while the producer is inside a swap; wait that out.
// A producer that died inside one leaves it that way: fall back to h->front.
static uint32_t find_front(lapk_header *h) {
    for (int tries = 0; tries < 200; tries++) {
        uint32_t back = atomic_load_explicit(&h->back, memory_order_acquire);
        uint32_t mid = atomic_load_explicit(&h->state, memory_order_acquire) & 3;
        if (back < 3 && mid < 3 && back != mid) return 3 - mid - back;
        usleep(100);
    }
    return atomic_load_explicit(&h->front, memory_order_relaxed) & 3;
}

lapk_reader *lapk_open(const char *dir, int consumer, int *err) {
    char path[PATH_MAX];
    *err = real_dir(dir, path);
    if (*err != LAPK_OK) return NULL;
    lapk_reader *r = calloc(1, sizeof *r);
    if (!r) {
        *err = LAPK_ERR_SYS;
        return NULL;
    }
    r->lock_fd = -1;
    lapk_shm_name(path, r->name);
    if (consumer) {
        char lock[PATH_MAX + 16];
        snprintf(lock, sizeof lock, "%s/consumer.lock", path);
        r->lock_fd = open(lock, O_RDWR | O_CREAT | O_NOFOLLOW | O_CLOEXEC, 0600);
        if (r->lock_fd < 0) {
            *err = LAPK_ERR_SYS;
            goto fail;
        }
        if (flock(r->lock_fd, LOCK_EX | LOCK_NB) != 0) {
            *err = LAPK_ERR_LOCKED;
            goto fail;
        }
    }
    int fd = shm_open(r->name, consumer ? O_RDWR : O_RDONLY);
    if (fd < 0) {
        *err = errno == ENOENT ? LAPK_ERR_ABSENT : LAPK_ERR_SYS;
        goto fail;
    }
    struct stat st;
    if (fstat(fd, &st) != 0 || st.st_uid != geteuid() || (st.st_mode & 077) != 0 ||
        (size_t)st.st_size < LAPK_HEADER_SIZE) {
        close(fd);
        *err = LAPK_ERR_BAD;
        goto fail;
    }
    r->size = (size_t)st.st_size;
    void *p = mmap(NULL, r->size, consumer ? PROT_READ | PROT_WRITE : PROT_READ, MAP_SHARED, fd, 0);
    close(fd);
    if (p == MAP_FAILED) {
        *err = LAPK_ERR_SYS;
        goto fail;
    }
    r->h = p;
    lapk_header *h = r->h;
    uint32_t magic = atomic_load_explicit((_Atomic uint32_t *)&h->magic, memory_order_acquire);
    if (magic != LAPK_MAGIC || h->version != LAPK_VERSION || h->slot_count != LAPK_SLOTS ||
        h->header_size != LAPK_HEADER_SIZE || lapk_total_size(h->slot_stride) > r->size ||
        h->slot_capacity > h->slot_stride) {
        *err = LAPK_ERR_BAD;
        goto fail;
    }
    r->consumer = consumer;
    r->nonce = h->nonce;
    r->front = consumer ? find_front(h) : 0;
    *err = LAPK_OK;
    return r;
fail:
    lapk_close(r);
    return NULL;
}

void lapk_close(lapk_reader *r) {
    if (!r) return;
    if (r->h) munmap(r->h, r->size);
    if (r->lock_fd >= 0) close(r->lock_fd);  // releases the flock
    free(r);
}

void lapk_stats_read(lapk_reader *r, lapk_stats *st) {
    lapk_header *h = r->h;
    memset(st, 0, sizeof *st);
    st->producer_pid = h->producer_pid;
    st->producer_alive = h->producer_pid > 0 && (kill(h->producer_pid, 0) == 0 || errno == EPERM);
    st->retired = (atomic_load(&h->flags) & LAPK_RETIRED) != 0;
    st->created_ns = h->created_ns;
    st->now_ns = lapk_now_ns();
    st->frames_published = atomic_load(&h->frames_published);
    st->textures_created = atomic_load(&h->textures_created);
    st->ignored_format = atomic_load(&h->ignored_format);
    st->ignored_small = atomic_load(&h->ignored_small);
    st->partial_updates = atomic_load(&h->partial_updates);
    st->rings_replaced = atomic_load(&h->rings_replaced);
    st->last_publish_ns = atomic_load(&h->last_publish_ns);
    st->last_width = atomic_load(&h->last_width);
    st->last_height = atomic_load(&h->last_height);
    st->slot_capacity = h->slot_capacity;
    memcpy(st->name, r->name, sizeof st->name);
}

int lapk_retired(lapk_reader *r) { return (atomic_load(&r->h->flags) & LAPK_RETIRED) != 0; }

int lapk_replaced(lapk_reader *r) {
    if (lapk_retired(r)) return 1;
    // A producer that exits without retiring its ring (a crash, or an engine
    // restarted in the same directory) leaves a name that a new ring takes
    // over; compare that ring's nonce with ours.
    int fd = shm_open(r->name, O_RDONLY);
    if (fd < 0) return errno == ENOENT;
    struct stat st;
    int replaced = 0;
    if (fstat(fd, &st) == 0 && (size_t)st.st_size >= LAPK_HEADER_SIZE) {
        lapk_header *h = mmap(NULL, LAPK_HEADER_SIZE, PROT_READ, MAP_SHARED, fd, 0);
        if (h != MAP_FAILED) {
            replaced = atomic_load_explicit((_Atomic uint32_t *)&h->magic, memory_order_acquire) == LAPK_MAGIC &&
                       h->nonce != r->nonce;
            munmap(h, LAPK_HEADER_SIZE);
        }
    }
    close(fd);
    return replaced;
}

// read_slot copies a consistent view of slot i's fields, or returns 0.
static int read_slot(lapk_header *h, uint32_t i, lapk_frame *f, uint32_t *seq_out) {
    lapk_slot *s = &h->slots[i];
    for (int tries = 0; tries < 4; tries++) {
        uint32_t s1 = atomic_load_explicit(&s->seq, memory_order_acquire);
        if (s1 & 1) continue;
        lapk_frame tmp = {s->width, s->height, s->pitch, s->capture_ns, s->frame_no};
        atomic_thread_fence(memory_order_acquire);
        uint32_t s2 = atomic_load_explicit(&s->seq, memory_order_relaxed);
        if (s1 != s2 || s1 == 0) continue;
        if (tmp.width == 0 || tmp.height == 0 || tmp.pitch != tmp.width * 4 ||
            (uint64_t)tmp.pitch * tmp.height > h->slot_capacity)
            return 0;
        *f = tmp;
        *seq_out = s1;
        return 1;
    }
    return 0;
}

int lapk_acquire(lapk_reader *r, lapk_frame *f) {
    if (!r->consumer) return 0;
    lapk_header *h = r->h;
    int first = !r->started;
    r->started = 1;
    if (!(atomic_load_explicit(&h->state, memory_order_acquire) & LAPK_FRESH)) {
        // Nothing new since the last consumer swapped. On this reader's first
        // call, its front (find_front) is the slot that consumer left, holding
        // the newest frame it took: a still screen publishes nothing more, so
        // read that one once. The producer never writes the front slot.
        if (!first) return 0;
        uint32_t seq;
        if (!read_slot(h, r->front, &r->cur, &seq)) return 0;
        r->have = 1;
        *f = r->cur;
        return 1;
    }
    uint32_t old = atomic_exchange_explicit(&h->state, r->front, memory_order_acq_rel);
    r->front = old & 3;
    atomic_store_explicit(&h->front, r->front, memory_order_relaxed);  // diagnostic: see find_front
    uint32_t seq;
    if (!read_slot(h, r->front, &r->cur, &seq)) {
        r->have = 0;
        return 0;
    }
    r->have = 1;
    *f = r->cur;
    return 1;
}

int lapk_current(lapk_reader *r, lapk_frame *f) {
    if (!r->have) return 0;
    *f = r->cur;
    return 1;
}

int lapk_copy(lapk_reader *r, void *dst, size_t dst_pitch) {
    if (!r->have) return 0;
    lapk_header *h = r->h;
    lapk_slot *s = &h->slots[r->front];
    uint32_t s1 = atomic_load_explicit(&s->seq, memory_order_acquire);
    if (s1 & 1 || s->frame_no != r->cur.frame_no) return 0;
    const uint8_t *src = lapk_slot_data(h, r->front);
    size_t row = (size_t)r->cur.width * 4;
    if (dst_pitch == row) {
        memcpy(dst, src, row * r->cur.height);
    } else {
        for (uint32_t y = 0; y < r->cur.height; y++) memcpy((uint8_t *)dst + y * dst_pitch, src + y * row, row);
    }
    atomic_thread_fence(memory_order_acquire);
    return atomic_load_explicit(&s->seq, memory_order_relaxed) == s1;
}

int lapk_unlink(const char *dir) {
    char name[32];
    int rc = lapk_name(dir, name);
    if (rc != LAPK_OK) return rc;
    if (shm_unlink(name) != 0 && errno != ENOENT) return LAPK_ERR_SYS;
    return LAPK_OK;
}
