// libauto (see auto.go): gate.c holds a slimmed daemon's services until an installed app asks, idle.c ends a
// daemon unused for SIMSLIM_AUTO_IDLE seconds, and proxy.c lets a system process ask on an app's behalf.
#include <mach/mach.h>
#include <stdatomic.h>
#include <sys/types.h>

// The iOS SDK marks these unavailable; the simulator's libSystem exports them.
int proc_pidpath(int pid, void *buf, uint32_t size);
int proc_listallpids(void *buf, int size);

int isToolPid(pid_t pid); // gate.c: CoreSimulator's helper, working for simctl

enum { maxPids = 8192 };

// Set once by the constructor in gate.c.
extern char dir[1024], label[256], myCats[1024], appsDir[1100], iconState[1200];
extern int idleLimit, open_;
// A daemon started for an app or another daemon lives as long as its parent.
extern pid_t parentPid;
extern char parentPath[4096];
// The app whose request started the daemon, kept waiting on until the daemon reads it (healthd first loads its plugins).
extern pid_t starterPid;
extern char starterPath[4096];
extern _Atomic int starterServed;
// Shared by the gate and the idle watch once the daemon is handed over.
extern int handedOver;
extern _Atomic long lastUse;
extern long handedAt;

void logf_(const char *fmt, const char *a, const char *b);
int isApp(const char *path);
int isAppPid(pid_t pid);

// idle.c
void *idleWatch(void *arg);

// proxy.c
extern char proxies[1024], callers[1024];
extern int widgets;
int isProxy(const char *path); // its path ends in one of proxies
int isCaller(const char *path);
pid_t wantedApp(char *path, size_t n);
int isAppScreen(pid_t pid, const char *path);

// push.c
void connectSooner(void);
