#include <arpa/inet.h>
#include <stdbool.h>
#include <sys/socket.h>

static bool remoteAddress(const struct sockaddr *addr, socklen_t len) {
    if (!addr || len < sizeof(addr->sa_family) + sizeof(addr->sa_len)) return false;
    if (addr->sa_family == AF_INET && len >= sizeof(struct sockaddr_in)) {
        const struct sockaddr_in *v4 = (const void *)addr;
        return (ntohl(v4->sin_addr.s_addr) >> 24) != 127;
    }
    if (addr->sa_family == AF_INET6 && len >= sizeof(struct sockaddr_in6)) {
        const struct in6_addr *ip = &((const struct sockaddr_in6 *)addr)->sin6_addr;
        return !IN6_IS_ADDR_LOOPBACK(ip) && !(IN6_IS_ADDR_V4MAPPED(ip) && ip->s6_addr[12] == 127);
    }
    return false;
}
