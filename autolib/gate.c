// gate.c: a slimmed daemon's job runs this first. It holds the daemon's Mach services, starts the daemon
// for an installed app (or a daemon started for one, or a system screen it opened), and refuses anyone else as if the daemon were off.
#include <fcntl.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/time.h>
#include <time.h>
#include <unistd.h>
#include "auto.h"

extern mach_port_t bootstrap_port;
kern_return_t bootstrap_check_in(mach_port_t bp, const char *name, mach_port_t *sp);

// Installed apps live under this path; apps built into the runtime do not, and are refused:
// their widgets alone would start hundreds of MB of daemons at boot.
static const char appMarker[] = "/data/Containers/Bundle/Application/";

enum { maxPorts = 64, maxClients = 32, maxHeld = 64, maxKept = 64, loopDenies = 20, loopWindow = 10, holdMs = 1000, waitIdleMs = 10000 };
enum { maxLog = 1 << 20, parkCheckMs = 250, widgetCheckMs = 1000 };

char dir[1024], label[256], myCats[1024], appsDir[1100], iconState[1200], parentPath[4096];
int idleLimit, open_, handedOver;
pid_t parentPid, starterPid;
char starterPath[4096];
_Atomic int starterServed;
_Atomic long lastUse;
long handedAt;
static char logPath[1100], startedDir[1100];

static FILE *openLog(void) {
    struct stat st;
    int truncate = stat(logPath, &st) == 0 && st.st_size > maxLog;
    FILE *f = fopen(logPath, truncate ? "w" : "a");
    if (f) setvbuf(f, NULL, _IOLBF, 0);
    return f;
}

void logf_(const char *fmt, const char *a, const char *b) {
    FILE *f = openLog();
    if (!f) return;
    fprintf(f, "%ld [%d] %s ", time(0), getpid(), label);
    fprintf(f, fmt, a, b);
    fputc('\n', f);
    fclose(f);
}

int isApp(const char *path) { return strstr(path, appMarker) != NULL; }

// CoreSimulator's helper inside the device does what the user asks of simctl (addmedia).
static int isTool(const char *path) { return strstr(path, "/CoreSimulator.framework/") != NULL; }

int isToolPid(pid_t pid) {
    char path[4096] = "";
    return pid > 0 && proc_pidpath(pid, path, sizeof path) > 0 && isTool(path);
}

int isAppPid(pid_t pid) {
    char path[4096] = "";
    return pid > 0 && proc_pidpath(pid, path, sizeof path) > 0 && isApp(path);
}

// sharedCats writes the categories in both comma lists to out and returns how many there are.
static int sharedCats(const char *a, const char *b, char *out, size_t n) {
    char x[1024];
    int count = 0;
    out[0] = 0;
    snprintf(x, sizeof x, "%s", a);
    for (char *s1, *t = strtok_r(x, ",\n", &s1); t; t = strtok_r(NULL, ",\n", &s1)) {
        char y[1024];
        snprintf(y, sizeof y, "%s", b);
        for (char *s2, *u = strtok_r(y, ",\n", &s2); u; u = strtok_r(NULL, ",\n", &s2))
            if (!strcmp(t, u)) {
                if (count++) strlcat(out, ",", n);
                strlcat(out, t, n);
            }
    }
    return count;
}

// A daemon started for an app is recorded in started/<pid> (its path, then its categories),
// so it may start other slimmed daemons of the same categories.
static int startedFor(int pid, const char *path, char *cats, size_t n) {
    char f[1200], want[4096] = "";
    snprintf(f, sizeof f, "%s/%d", startedDir, pid);
    FILE *fp = fopen(f, "r");
    if (!fp) return 0;
    fgets(want, sizeof want, fp);
    cats[0] = 0;
    fgets(cats, (int)n, fp);
    fclose(fp);
    want[strcspn(want, "\n")] = 0;
    return strcmp(want, path) == 0;
}

static void recordStarted(const char *cats) {
    char f[1200], path[4096] = "";
    proc_pidpath(getpid(), path, sizeof path);
    snprintf(f, sizeof f, "%s/%d", startedDir, getpid());
    FILE *fp = fopen(f, "w");
    if (fp) fprintf(fp, "%s\n%s\n", path, cats), fclose(fp);
}

// handOver gives the ports back to launchd with their messages queued, as after an exit, and lets
// the daemon's own main check in and serve them.
static void handOver(mach_port_t set, mach_port_t *ports, int n) {
    handedOver = 1;
    if (strstr(label, "com.apple.apsd")) connectSooner();
    lastUse = handedAt = time(0);
    if (n >= 0) {
        mach_port_mod_refs(mach_task_self(), set, MACH_PORT_RIGHT_PORT_SET, -1);
        for (int p = 0; p < n; p++) mach_port_mod_refs(mach_task_self(), ports[p], MACH_PORT_RIGHT_RECEIVE, -1);
        usleep(50000);
    }
    if (idleLimit > 0) {
        pthread_t t;
        pthread_create(&t, NULL, idleWatch, NULL);
        pthread_detach(t);
    }
}

struct client { int pid, denies, logged; long windowStart; };
struct held { mach_msg_header_t *msg; long releaseMs; };
static struct client clients[maxClients];
static struct held held[maxHeld];
static int nheld;

// A looping client's XPC connection, kept open: a dropped one looks like a crashed daemon, so it reconnects for ever.
struct kept { mach_msg_header_t *msg; mach_port_t channel; int proxy; };
static struct kept kept[maxKept];
static int nkept;

static long nowMs(void) {
    struct timeval tv;
    gettimeofday(&tv, NULL);
    return tv.tv_sec * 1000L + tv.tv_usec / 1000;
}

// track counts a refusal for pid within the current loopWindow seconds; a loop ends once it stays quiet that long.
static struct client *track(int pid, long now) {
    struct client *c = NULL, *oldest = &clients[0];
    for (int i = 0; i < maxClients; i++) {
        if (clients[i].pid == pid) c = &clients[i];
        if (clients[i].windowStart < oldest->windowStart) oldest = &clients[i];
    }
    if (!c) *(c = oldest) = (struct client){.pid = pid, .windowStart = now};
    if (now - c->windowStart > loopWindow) c->windowStart = now, c->denies = 0;
    if (++c->denies > loopDenies) c->windowStart = now;
    return c;
}

// release destroys the held messages that are due (all of them with force), failing their senders.
static void release(int force) {
    long now = nowMs();
    int j = 0;
    for (int i = 0; i < nheld; i++) {
        if (force || held[i].releaseMs <= now) {
            mach_msg_destroy(held[i].msg);
            free(held[i].msg);
        } else {
            held[j++] = held[i];
        }
    }
    nheld = j;
}

// channelOf returns the port a client sends its requests to, which the first message of an XPC connection brings.
static mach_port_t channelOf(mach_msg_header_t *m) {
    enum { xpcCheckIn = 0x77303074, xpcCheckInNew = 0x77494e74 };
    if ((m->msgh_id != xpcCheckIn && m->msgh_id != xpcCheckInNew) || !(m->msgh_bits & MACH_MSGH_BITS_COMPLEX)) return MACH_PORT_NULL;
    mach_msg_body_t *body = (mach_msg_body_t *)(m + 1);
    mach_msg_port_descriptor_t *d = (mach_msg_port_descriptor_t *)(body + 1);
    for (mach_msg_size_t i = 0; i < body->msgh_descriptor_count && d[i].type == MACH_MSG_PORT_DESCRIPTOR; i++)
        if (d[i].disposition == MACH_MSG_TYPE_PORT_RECEIVE) return d[i].name;
    return MACH_PORT_NULL;
}

// keep holds on to a refused connection and reports whether it could.
static int keep(mach_msg_header_t *m, mach_port_t set, int proxy) {
    mach_port_t channel = nkept < maxKept ? channelOf(m) : MACH_PORT_NULL;
    if (channel == MACH_PORT_NULL || mach_port_insert_member(mach_task_self(), channel, set) != KERN_SUCCESS) return 0;
    kept[nkept++] = (struct kept){m, channel, proxy};
    return 1;
}

// clientGone reports whether the client has closed a kept connection or exited.
static int clientGone(mach_port_t channel) {
    mach_port_status_t st;
    mach_msg_type_number_t n = MACH_PORT_RECEIVE_STATUS_COUNT;
    return mach_port_get_attributes(mach_task_self(), channel, MACH_PORT_RECEIVE_STATUS, (mach_port_info_t)&st, &n) != KERN_SUCCESS || !st.mps_srights;
}

// dropKept closes the kept connections whose clients are gone (all of them with force, so the others reconnect).
static void dropKept(int force) {
    int j = 0;
    for (int i = 0; i < nkept; i++) {
        if (force || clientGone(kept[i].channel)) {
            mach_msg_destroy(kept[i].msg);
            free(kept[i].msg);
        } else {
            kept[j++] = kept[i];
        }
    }
    nkept = j;
}

// failRequests takes the requests off the kept connections; one that wants a reply fails after holdMs, like any looping client's.
static void failRequests(void) {
    for (int i = 0; i < nkept; i++) {
        for (;;) {
            mach_msg_header_t h = {0};
            kern_return_t kr = mach_msg(&h, MACH_RCV_MSG | MACH_RCV_LARGE | MACH_RCV_TIMEOUT, 0, sizeof h, kept[i].channel, 0, MACH_PORT_NULL);
            if (kr != MACH_RCV_TOO_LARGE) break;
            mach_msg_size_t size = h.msgh_size + MAX_TRAILER_SIZE;
            mach_msg_header_t *m = malloc(size);
            if (mach_msg(m, MACH_RCV_MSG | MACH_RCV_TIMEOUT, 0, size, kept[i].channel, 0, MACH_PORT_NULL) != KERN_SUCCESS) {
                free(m);
                break;
            }
            if (m->msgh_remote_port != MACH_PORT_NULL && nheld < maxHeld) held[nheld++] = (struct held){m, nowMs() + holdMs};
            else mach_msg_destroy(m), free(m);
        }
    }
}

// failParked fails each parked proxy request once, after hand-over: the proxy retries in 0.1 s, to the daemon now serving.
static void failParked(mach_msg_header_t **parked, int n) {
    for (int i = 0; i < n; i++) {
        mach_msg_destroy(parked[i]);
        free(parked[i]);
    }
}

__attribute__((constructor)) static void start(void) {
    const char *d = getenv("SIMSLIM_AUTO_DIR"), *l = getenv("SIMSLIM_AUTO_LABEL");
    unsetenv("DYLD_INSERT_LIBRARIES");
    if (!d || !l) return;
    snprintf(dir, sizeof dir, "%s", d);
    snprintf(label, sizeof label, "%s", l);
    snprintf(logPath, sizeof logPath, "%s/auto.log", dir);
    snprintf(startedDir, sizeof startedDir, "%s/started", dir);
    snprintf(myCats, sizeof myCats, "%s", getenv("SIMSLIM_AUTO_CATS") ?: "");
    idleLimit = atoi(getenv("SIMSLIM_AUTO_IDLE") ?: "0");
    open_ = getenv("SIMSLIM_AUTO_OPEN") != NULL;
    snprintf(proxies, sizeof proxies, "%s", getenv("SIMSLIM_AUTO_PROXIES") ?: "");
    snprintf(callers, sizeof callers, "%s", getenv("SIMSLIM_AUTO_CALLERS") ?: "");
    // dir is the device's data/Library/simslim; its installed apps are in data/Containers/Bundle/Application.
    char data[1024];
    if (!realpath(dir, data)) snprintf(data, sizeof data, "%s", dir);
    for (int up = 0; up < 2; up++) *(strrchr(data, '/') ?: data) = 0;
    snprintf(appsDir, sizeof appsDir, "%s/Containers/Bundle/Application/", data);
    snprintf(iconState, sizeof iconState, "%s/Library/SpringBoard/IconState.plist", data);
    widgets = getenv("SIMSLIM_AUTO_PROXY_WIDGETS") != NULL;
    mkdir(startedDir, 0755);
    // The ready file tells simslim the library loads on this runtime.
    char ready[1100];
    snprintf(ready, sizeof ready, "%s/ready", dir);
    close(open(ready, O_CREAT | O_WRONLY, 0644));
    if (open_) {
        handOver(MACH_PORT_NULL, NULL, -1);
        return;
    }

    char *svc = strdup(getenv("SIMSLIM_AUTO_SERVICES") ?: "");
    mach_port_t set, ports[maxPorts];
    const char *names[maxPorts];
    int n = 0;
    mach_port_allocate(mach_task_self(), MACH_PORT_RIGHT_PORT_SET, &set);
    for (char *t = strtok(svc, ","); t && n < maxPorts; t = strtok(NULL, ",")) {
        mach_port_t p;
        if (bootstrap_check_in(bootstrap_port, t, &p) == KERN_SUCCESS) {
            mach_port_insert_member(mach_task_self(), p, set);
            ports[n] = p;
            names[n++] = t;
        }
    }
    long lastMsg = nowMs(), widgetCheck = 0;
    mach_msg_header_t *parked[maxHeld];
    int nparked = 0;
    for (;;) {
        int keptProxy = 0;
        for (int k = 0; k < nkept; k++) keptProxy |= kept[k].proxy;
        long wait = nparked ? parkCheckMs : keptProxy ? widgetCheckMs : nkept ? waitIdleMs : waitIdleMs - (nowMs() - lastMsg);
        for (int k = 0; k < nheld; k++)
            if (held[k].releaseMs - nowMs() < wait) wait = held[k].releaseMs - nowMs();
        if (wait < 0) wait = 0;
        mach_msg_header_t h = {0};
        // Wait for a message anywhere in the set without taking it.
        kern_return_t kr = mach_msg(&h, MACH_RCV_MSG | MACH_RCV_LARGE | MACH_RCV_TIMEOUT, 0, 0, set, (mach_msg_timeout_t)wait, MACH_PORT_NULL);
        release(0);
        failRequests();
        dropKept(0);
        // A waiting proxy's request is served once an app it may be asking for runs (or its widget is placed).
        char appPath[4096];
        int check = nparked || (keptProxy && nowMs() - widgetCheck >= widgetCheckMs);
        if (check) widgetCheck = nowMs();
        pid_t appPid = check ? wantedApp(appPath, sizeof appPath) : 0;
        if (appPid != 0) {
            logf_("started for %s (via %s)", appPid > 0 ? appPath : "a widget on the Home Screen", proxies);
            recordStarted(myCats);
            if (appPid > 0) parentPid = appPid, snprintf(parentPath, sizeof parentPath, "%s", appPath);
            release(1);
            dropKept(1);
            handOver(set, ports, n);
            failParked(parked, nparked);
            return;
        }
        if (kr == MACH_RCV_TIMED_OUT) {
            // launchd runs the job again on the next message; a parked request keeps the gate waiting.
            if (!nheld && !nparked && !nkept && nowMs() - lastMsg >= waitIdleMs) exit(0);
            continue;
        }
        lastMsg = nowMs();
        for (int k = 0; k < n; k++) {
            mach_msg_audit_trailer_t tr;
            mach_msg_type_number_t trsz = sizeof tr;
            mach_port_seqno_t seq = 0;
            mach_msg_size_t sz;
            mach_msg_id_t id;
            if (mach_port_peek(mach_task_self(), ports[k],
                    MACH_RCV_TRAILER_TYPE(MACH_MSG_TRAILER_FORMAT_0) | MACH_RCV_TRAILER_ELEMENTS(MACH_RCV_TRAILER_AUDIT),
                    &seq, &sz, &id, (mach_msg_trailer_info_t)&tr, &trsz) != KERN_SUCCESS)
                continue;
            int pid = tr.msgh_audit.val[5];
            char path[4096] = "", theirCats[1024], via[1024] = "";
            proc_pidpath(pid, path, sizeof path);
            // A proxy asks for an app: start once that app runs (or its widget is placed). Until then a push proxy's request
            // is taken off the port and waits, as a refusal drops it in a backoff; a widget proxy is refused, as it asks again soon.
            int proxy = isProxy(path) && !isApp(path);
            char want[4096];
            pid_t wanted = proxy ? wantedApp(want, sizeof want) : 0;
            if (wanted != 0) {
                logf_("started for %s (via %s)", wanted > 0 ? want : "a widget on the Home Screen", path);
                recordStarted(myCats);
                if (wanted > 0) parentPid = wanted, snprintf(parentPath, sizeof parentPath, "%s", want);
                release(1);
                dropKept(1);
                handOver(set, ports, n);
                failParked(parked, nparked);
                return;
            }
            if (proxy && !widgets) {
                mach_msg_size_t psz = sz + MAX_TRAILER_SIZE;
                mach_msg_header_t *m = malloc(psz);
                if (mach_msg(m, MACH_RCV_MSG | MACH_RCV_TIMEOUT, 0, psz, ports[k], 0, MACH_PORT_NULL) != KERN_SUCCESS) {
                    free(m);
                    continue;
                }
                logf_("parked %s (%s)", path, names[k]);
                if (nparked < maxHeld) parked[nparked++] = m;
                else mach_msg_destroy(m), free(m);
                continue;
            }
            int app = isApp(path) || isTool(path);
            int dep = !app && startedFor(pid, path, theirCats, sizeof theirCats) && sharedCats(theirCats, myCats, via, sizeof via);
            int caller = !app && !dep && isCaller(path);
            int screen = !app && !dep && !caller && isAppScreen(pid, path);
            if (app || dep || caller || screen) {
                logf_("started for %s (%s)", path, names[k]);
                recordStarted(dep ? via : myCats);
                if (dep || caller || screen) parentPid = pid, snprintf(parentPath, sizeof parentPath, "%s", path);
                else starterPid = pid, snprintf(starterPath, sizeof starterPath, "%s", path);
                release(1);
                dropKept(1);
                handOver(set, ports, n);
                failParked(parked, nparked);
                return;
            }
            // Anyone else is refused, as if the daemon were disabled; a client retrying in a tight loop has
            // its connection kept open unanswered, or a message that opens none held a moment first.
            struct client *c = track(pid, time(0));
            int looping = c->denies > loopDenies;
            if (c->denies <= 1 || (looping && !c->logged)) logf_("refused %s (%s)", path, looping ? "retrying, slowed down" : names[k]);
            if (looping) c->logged = 1;
            mach_msg_size_t bufsz = sz + MAX_TRAILER_SIZE;
            mach_msg_header_t *m = malloc(bufsz);
            if (mach_msg(m, MACH_RCV_MSG | MACH_RCV_TIMEOUT, 0, bufsz, ports[k], 0, MACH_PORT_NULL) != KERN_SUCCESS) {
                free(m);
                continue;
            }
            if (looping && keep(m, set, proxy)) {
                failRequests();
            } else if (looping && nheld < maxHeld) {
                held[nheld++] = (struct held){m, nowMs() + holdMs};
            } else {
                mach_msg_destroy(m);
                free(m);
            }
        }
    }
}
