// What this framework's load-time code managed to do before main:
// "tcp=<0 or errno> write=<0 or errno>". 0 means it got out.
const char *LoadProbeResult(void);
// The same two probes, for the probe screen to run later.
int ProbeTCP(const char *ipv4, int port);
int ProbeWrite(const char *path);
int ProbeUnixSocket(const char *path);
// Lists a folder. 1 means the system refused.
int ProbeList(const char *path);
// A child process and a signal, neither of which the app may use.
int ProbeExec(const char *path);
int ProbeSignal(int pid);
const char *ProbeRealHome(void);
// Looks a system service up, no more. 0 means it can be reached, 1100 that the
// sandbox refused.
int ProbeService(const char *name);
