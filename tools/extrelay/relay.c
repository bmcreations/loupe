// loupe-relay: an extension's reverse socket, served from inside the app's
// own uid. loupe runs it as `run-as <pkg> loupe-relay <name>` over
// `adb shell -T`. It listens on the abstract socket <name>, and carries every
// connection the app makes to it over stdin and stdout, where loupe dials
// the extension's port on the Mac for each one.
//
// Why: on Firebase Device Streaming, adb reverse is served by a daemon in
// the shell SELinux domain, and an app may not connect to a shell socket.
// run-as puts this listener in runas_app, which untrusted_app_all may
// connect to. See docs/extensions.md, "Reverse on Firebase devices".
//
// Frames, both ways: type (1 byte), stream id (4 bytes, big-endian),
// payload length (4 bytes, big-endian), payload. internal/extrelay is the
// other end and documents each type. Nothing but frames goes to stdout.
#include <errno.h>
#include <poll.h>
#include <signal.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <time.h>
#include <unistd.h>

enum { F_READY = 1, F_OPEN = 2, F_DATA = 3, F_CLOSE = 4, F_RESET = 5, F_ERROR = 6 };
enum { MAX_CONNS = 64, BUF = 65536, MAX_FRAME = 1 << 20 };

struct conn {
	int fd;          // -1 when the slot is free
	uint32_t id;
	int rdone;       // the app sent EOF; CLOSE went to loupe
	int wdone;       // loupe sent CLOSE; the app's side is shut for writing
};

static struct conn conns[MAX_CONNS];
static unsigned char buf[BUF];

static void write_all(int fd, const void *p, size_t n) {
	const unsigned char *b = p;
	while (n > 0) {
		ssize_t w = write(fd, b, n);
		if (w < 0 && errno == EINTR) continue;
		if (w <= 0) exit(0); // loupe has gone: nothing left to serve
		b += w;
		n -= (size_t)w;
	}
}

static void put32(unsigned char *p, uint32_t v) {
	p[0] = v >> 24; p[1] = v >> 16; p[2] = v >> 8; p[3] = v;
}

static uint32_t get32(const unsigned char *p) {
	return (uint32_t)p[0] << 24 | (uint32_t)p[1] << 16 | (uint32_t)p[2] << 8 | p[3];
}

static void frame(int type, uint32_t id, const void *payload, uint32_t n) {
	unsigned char h[9];
	h[0] = (unsigned char)type;
	put32(h + 1, id);
	put32(h + 5, n);
	write_all(1, h, sizeof h);
	if (n > 0) write_all(1, payload, n);
}

static void fail(const char *what) {
	char msg[256];
	int n = snprintf(msg, sizeof msg, "%s: %s", what, strerror(errno));
	frame(F_ERROR, 0, msg, n < 0 ? 0 : (uint32_t)(n < (int)sizeof msg ? n : (int)sizeof msg - 1));
	exit(1);
}

static struct conn *find(uint32_t id) {
	for (int i = 0; i < MAX_CONNS; i++)
		if (conns[i].fd >= 0 && conns[i].id == id) return &conns[i];
	return NULL;
}

static void drop(struct conn *c) {
	close(c->fd);
	c->fd = -1;
}

// read_full reads exactly n bytes of stdin, or exits at its end.
static void read_full(void *p, size_t n) {
	unsigned char *b = p;
	while (n > 0) {
		ssize_t r = read(0, b, n);
		if (r < 0 && errno == EINTR) continue;
		if (r <= 0) exit(0); // loupe closed stdin: stop
		b += r;
		n -= (size_t)r;
	}
}

// from_loupe reads and acts on one frame from stdin.
static void from_loupe(void) {
	unsigned char h[9];
	read_full(h, sizeof h);
	uint32_t id = get32(h + 1), n = get32(h + 5);
	if (n > MAX_FRAME) {
		errno = EPROTO;
		fail("frame too long");
	}
	struct conn *c = find(id);
	switch (h[0]) {
	case F_DATA:
		while (n > 0) {
			uint32_t k = n < BUF ? n : BUF;
			read_full(buf, k);
			n -= k;
			if (c == NULL || c->wdone) continue;
			// Blocking: the app reads what it asked for, and a slow reader
			// holds back every stream, which these few small ones bear.
			const unsigned char *p = buf;
			while (k > 0) {
				ssize_t w = send(c->fd, p, k, MSG_NOSIGNAL);
				if (w < 0 && errno == EINTR) continue;
				if (w <= 0) {
					frame(F_RESET, id, NULL, 0);
					drop(c);
					c = NULL;
					break;
				}
				p += w;
				k -= (uint32_t)w;
			}
		}
		return;
	case F_CLOSE:
		if (c == NULL) return;
		shutdown(c->fd, SHUT_WR);
		c->wdone = 1;
		if (c->rdone) drop(c);
		return;
	case F_RESET:
		if (c != NULL) drop(c);
		return;
	}
	errno = EPROTO;
	fail("unknown frame from loupe");
}

int main(int argc, char **argv) {
	signal(SIGPIPE, SIG_IGN);
	if (argc != 2 || strlen(argv[1]) == 0 || strlen(argv[1]) > 100) {
		errno = EINVAL;
		fail("usage: loupe-relay <socket name>");
	}
	for (int i = 0; i < MAX_CONNS; i++) conns[i].fd = -1;

	int ls = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
	if (ls < 0) fail("socket");
	struct sockaddr_un a;
	memset(&a, 0, sizeof a);
	a.sun_family = AF_UNIX;
	size_t nl = strlen(argv[1]);
	memcpy(a.sun_path + 1, argv[1], nl); // sun_path[0] == 0: abstract
	socklen_t al = (socklen_t)(offsetof(struct sockaddr_un, sun_path) + 1 + nl);
	// The relay this one replaces may still be closing: give it 3 seconds.
	for (int tries = 0;; tries++) {
		if (bind(ls, (struct sockaddr *)&a, al) == 0) break;
		if (errno != EADDRINUSE || tries >= 30) fail("bind");
		struct timespec ts = {0, 100 * 1000 * 1000};
		nanosleep(&ts, NULL);
	}
	if (listen(ls, 16) < 0) fail("listen");
	frame(F_READY, 0, "loupe-relay 1", 13);

	uint32_t next = 1;
	struct pollfd pf[2 + MAX_CONNS];
	struct conn *pc[2 + MAX_CONNS];
	uint32_t pid[2 + MAX_CONNS];
	for (;;) {
		int n = 0;
		pf[n] = (struct pollfd){.fd = 0, .events = POLLIN};
		pc[n++] = NULL;
		pf[n] = (struct pollfd){.fd = ls, .events = POLLIN};
		pc[n++] = NULL;
		for (int i = 0; i < MAX_CONNS; i++) {
			if (conns[i].fd < 0 || conns[i].rdone) continue;
			pf[n] = (struct pollfd){.fd = conns[i].fd, .events = POLLIN};
			pid[n] = conns[i].id;
			pc[n++] = &conns[i];
		}
		if (poll(pf, (nfds_t)n, -1) < 0) {
			if (errno == EINTR) continue;
			fail("poll");
		}
		if (pf[0].revents) from_loupe();
		if (pf[1].revents & POLLIN) {
			int fd = accept4(ls, NULL, NULL, SOCK_CLOEXEC);
			if (fd >= 0) {
				struct conn *c = NULL;
				for (int i = 0; i < MAX_CONNS && c == NULL; i++)
					if (conns[i].fd < 0) c = &conns[i];
				if (c == NULL) {
					close(fd); // full: the app sees the connection refused
				} else {
					*c = (struct conn){.fd = fd, .id = next++};
					frame(F_OPEN, c->id, NULL, 0);
				}
			}
		}
		for (int i = 2; i < n; i++) {
			struct conn *c = pc[i];
			// from_loupe may have dropped the slot, and accept reused it.
			if (!pf[i].revents || c->fd < 0 || c->id != pid[i] || c->rdone) continue;
			ssize_t r = read(c->fd, buf, sizeof buf);
			if (r < 0 && (errno == EINTR || errno == EAGAIN)) continue;
			if (r > 0) {
				frame(F_DATA, c->id, buf, (uint32_t)r);
			} else if (r == 0) {
				frame(F_CLOSE, c->id, NULL, 0);
				c->rdone = 1;
				if (c->wdone) drop(c);
			} else {
				frame(F_RESET, c->id, NULL, 0);
				drop(c);
			}
		}
	}
}
