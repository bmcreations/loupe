// The synthetic picture the fake engine and the tests agree on: frame i's
// pixel at (x, y) as a little-endian uint32, BGRA in memory.
#include <stdint.h>

static inline uint32_t lapk_pattern(int i, int x, int y) {
    uint32_t b = (uint32_t)(x + i) & 0xff, g = (uint32_t)y & 0xff, r = (uint32_t)(i * 7) & 0xff;
    return 0xff000000u | r << 16 | g << 8 | b;
}
