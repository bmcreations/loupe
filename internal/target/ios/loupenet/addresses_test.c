#include "addresses.h"
#include <assert.h>
#include <sys/un.h>

int main(void) {
    struct sockaddr_un local = {.sun_family = AF_UNIX};
    assert(!remoteAddress((struct sockaddr *)&local, sizeof local));
    const char *cases[] = {"127.0.0.1", "127.42.3.4", "::1", "::ffff:127.8.9.1",
                           "0.0.0.0", "128.0.0.1", "192.168.1.1", "::ffff:10.0.0.2", "2001:db8::1"};
    for (unsigned i = 0; i < sizeof cases / sizeof *cases; ++i) {
        struct sockaddr_storage addr = {0};
        struct sockaddr_in *v4 = (struct sockaddr_in *)&addr;
        struct sockaddr_in6 *v6 = (struct sockaddr_in6 *)&addr;
        if (inet_pton(AF_INET, cases[i], &v4->sin_addr)) v4->sin_family = AF_INET;
        else {
            v6->sin6_family = AF_INET6;
            assert(inet_pton(AF_INET6, cases[i], &v6->sin6_addr));
        }
        assert(remoteAddress((struct sockaddr *)&addr, sizeof addr) == (i >= 4));
    }
}
