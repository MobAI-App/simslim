// libauto, loaded into simulator daemons by `simslim auto` (see auto.go): starts a slimmed daemon only
// for an installed app, and ends any daemon once no app has used it for SIMSLIM_AUTO_IDLE seconds.
#include <fcntl.h>
#include <mach/mach.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/time.h>
#include <time.h>
#include <unistd.h>
#include <xpc/xpc.h>

// The iOS SDK marks this unavailable; the simulator's libxpc exports it.
extern pid_t peer_pid(xpc_connection_t) __asm("_xpc_connection_get_pid");
extern mach_port_t bootstrap_port;
kern_return_t bootstrap_check_in(mach_port_t bp, const char *name, mach_port_t *sp);
int proc_pidpath(int pid, void *buf, uint32_t size);
int proc_listallpids(void *buf, int size);

// Installed apps live under this path; apps built into the runtime do not, and are refused:
// their widgets alone would start hundreds of MB of daemons at boot.
static const char appMarker[] = "/data/Containers/Bundle/Application/";

enum { maxPorts = 64, maxClients = 32, maxHeld = 64, loopDenies = 20, loopWindow = 10, holdMs = 1000, waitIdleMs = 10000 };
enum { maxLog = 1 << 20, startupLimit = 120, restAfter = 120, parkCheckMs = 250, maxPids = 8192 };

static char dir[1024], logPath[1100], startedDir[1100], label[256], myCats[1024], proxies[1024], appsDir[1100];
static int idleLimit, open_, handedOver;
static _Atomic long lastUse;
static _Atomic int appConns;
static pid_t parentPid;
static char parentPath[4096];
static _Atomic int serving;
static int restReplies, lastReplies = -1;
static long handedAt, repliesSince;

static FILE *openLog(void) {
    struct stat st;
    int truncate = stat(logPath, &st) == 0 && st.st_size > maxLog;
    FILE *f = fopen(logPath, truncate ? "w" : "a");
    if (f) setvbuf(f, NULL, _IOLBF, 0);
    return f;
}

static void logf_(const char *fmt, const char *a, const char *b) {
    FILE *f = openLog();
    if (!f) return;
    fprintf(f, "%ld [%d] %s ", time(0), getpid(), label);
    fprintf(f, fmt, a, b);
    fputc('\n', f);
    fclose(f);
}

static int isApp(const char *path) { return strstr(path, appMarker) != NULL; }

// A proxy asks this daemon on an app's behalf (SpringBoard registering one for push); its path ends in one of proxies.
static int isProxy(const char *path) {
    size_t n = strlen(path);
    for (const char *p = proxies; *p;) {
        const char *e = strchr(p, ',');
        size_t k = e ? (size_t)(e - p) : strlen(p);
        if (k && n >= k && strncmp(path + n - k, p, k) == 0) return 1;
        if (!e) break;
        p = e + 1;
    }
    return 0;
}

static int isAppPid(pid_t pid) {
    char path[4096] = "";
    return pid > 0 && proc_pidpath(pid, path, sizeof path) > 0 && isApp(path);
}

// hasPush reports whether an app binary carries the aps-environment entitlement.
static int hasPush(const char *path) {
    static char buf[(1 << 20) + 64];
    static const char key[] = "aps-environment";
    int fd = open(path, O_RDONLY), found = 0;
    size_t keep = 0;
    if (fd < 0) return 0;
    for (ssize_t r; !found && (r = read(fd, buf + keep, sizeof buf - keep)) > 0;) {
        size_t n = keep + (size_t)r;
        found = memmem(buf, n, key, sizeof key - 1) != NULL;
        keep = sizeof key - 2;
        memmove(buf, buf + n - keep, keep);
    }
    close(fd);
    return found;
}

// pushApp finds an installed app of this simulator that uses push and is running: what a proxy asks for.
static pid_t pushApp(char *path, size_t n) {
    static pid_t pids[maxPids];
    static struct { pid_t pid; unsigned long hash; char push; } seen[maxPids];
    static int nseen;
    int count = proc_listallpids(pids, sizeof pids);
    for (int i = 0; i < count; i++) {
        if (pids[i] <= 0 || proc_pidpath(pids[i], path, (uint32_t)n) <= 0 || strncmp(path, appsDir, strlen(appsDir))) continue;
        unsigned long h = 5381;
        for (const char *c = path; *c; c++) h = h * 33 + (unsigned char)*c;
        int k = 0;
        while (k < nseen && (seen[k].pid != pids[i] || seen[k].hash != h)) k++;
        if (k == nseen && nseen < maxPids) seen[nseen].pid = pids[i], seen[nseen].hash = h, seen[nseen++].push = (char)hasPush(path);
        if (k < nseen && seen[k].push) return pids[i];
    }
    return 0;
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

// A daemon started by another one lives as long as that one does.
static int parentAlive(void) {
    char path[4096] = "";
    return parentPid > 0 && proc_pidpath(parentPid, path, sizeof path) > 0 && !strcmp(path, parentPath);
}

// Wraps every XPC connection the daemon serves: a request from an app (anyone, for an open job) is use,
// and so is an app's open connection, so a slow reply is never cut off.
static void auto_set_event_handler(xpc_connection_t c, xpc_handler_t h) {
    if (!handedOver) {
        xpc_connection_set_event_handler(c, h);
        return;
    }
    serving = 1;
    __block int appConn = isAppPid(peer_pid(c));
    if (appConn) appConns++;
    xpc_connection_set_event_handler(c, ^(xpc_object_t e) {
        if (xpc_get_type(e) == XPC_TYPE_DICTIONARY && (open_ || isAppPid(peer_pid(c)))) lastUse = time(0);
        if (e == XPC_ERROR_CONNECTION_INVALID && appConn) appConn = 0, appConns--, lastUse = time(0);
        h(e);
    });
}

__attribute__((used)) static struct { const void *replacement, *original; } interposers[]
    __attribute__((section("__DATA,__interpose"))) = {{(const void *)auto_set_event_handler, (const void *)xpc_connection_set_event_handler}};

// busy: the daemon is still starting (it has set no XPC handler yet) or owes replies; a count of owed
// replies that holds for restAfter seconds is the daemon at rest, not a request.
static int busy(void) {
    if (!serving && time(0) - handedAt < startupLimit) return 1;
    mach_port_name_array_t names;
    mach_port_type_array_t types;
    mach_msg_type_number_t nn, nt;
    int replies = 0;
    if (mach_port_names(mach_task_self(), &names, &nn, &types, &nt) != KERN_SUCCESS) return 0;
    for (mach_msg_type_number_t i = 0; i < nt; i++)
        if (types[i] & MACH_PORT_TYPE_SEND_ONCE) replies++;
    vm_deallocate(mach_task_self(), (vm_address_t)names, nn * sizeof *names);
    vm_deallocate(mach_task_self(), (vm_address_t)types, nt * sizeof *types);
    long now = time(0);
    if (replies != lastReplies) lastReplies = replies, repliesSince = now;
    if (replies < restReplies || now - repliesSince >= restAfter) restReplies = replies;
    return replies > restReplies;
}

static void *idleWatch(void *arg) {
    int step = idleLimit < 2 ? idleLimit : 2;
    for (;;) {
        sleep(step);
        if (appConns > 0 || parentAlive() || busy()) lastUse = time(0);
        if (time(0) - lastUse >= idleLimit) {
            // A proxied daemon stays up for the next app that uses it, as it did for the first.
            pid_t p = *proxies ? pushApp(parentPath, sizeof parentPath) : 0;
            if (p > 0) {
                parentPid = p, lastUse = time(0);
                logf_("kept for %s%s", parentPath, "");
                continue;
            }
            logf_("idle for %s s, exiting%s", getenv("SIMSLIM_AUTO_IDLE"), "");
            _exit(0);
        }
    }
    return NULL;
}

// handOver gives the ports back to launchd with their messages queued, as after an exit, and lets
// the daemon's own main check in and serve them.
static void handOver(mach_port_t set, mach_port_t *ports, int n) {
    handedOver = 1;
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

static long nowMs(void) {
    struct timeval tv;
    gettimeofday(&tv, NULL);
    return tv.tv_sec * 1000L + tv.tv_usec / 1000;
}

// track counts a refusal for pid within the current loopWindow seconds.
static struct client *track(int pid, long now) {
    struct client *c = NULL, *oldest = &clients[0];
    for (int i = 0; i < maxClients; i++) {
        if (clients[i].pid == pid) c = &clients[i];
        if (clients[i].windowStart < oldest->windowStart) oldest = &clients[i];
    }
    if (!c) *(c = oldest) = (struct client){.pid = pid, .windowStart = now};
    if (now - c->windowStart > loopWindow) c->windowStart = now, c->denies = 0;
    c->denies++;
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
    // dir is the device's data/Library/simslim; its installed apps are in data/Containers/Bundle/Application.
    char data[1024];
    if (!realpath(dir, data)) snprintf(data, sizeof data, "%s", dir);
    for (int up = 0; up < 2; up++) *(strrchr(data, '/') ?: data) = 0;
    snprintf(appsDir, sizeof appsDir, "%s/Containers/Bundle/Application/", data);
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
    long lastMsg = nowMs();
    mach_msg_header_t *parked[maxHeld];
    int nparked = 0;
    for (;;) {
        long wait = nparked ? parkCheckMs : waitIdleMs - (nowMs() - lastMsg);
        for (int k = 0; k < nheld; k++)
            if (held[k].releaseMs - nowMs() < wait) wait = held[k].releaseMs - nowMs();
        if (wait < 0) wait = 0;
        mach_msg_header_t h = {0};
        // Wait for a message anywhere in the set without taking it.
        kern_return_t kr = mach_msg(&h, MACH_RCV_MSG | MACH_RCV_LARGE | MACH_RCV_TIMEOUT, 0, 0, set, (mach_msg_timeout_t)wait, MACH_PORT_NULL);
        release(0);
        // A parked proxy's request is served once an app it may be asking for runs.
        char appPath[4096];
        pid_t appPid = nparked ? pushApp(appPath, sizeof appPath) : 0;
        if (appPid > 0) {
            logf_("started for %s (via %s)", appPath, proxies);
            recordStarted(myCats);
            parentPid = appPid, snprintf(parentPath, sizeof parentPath, "%s", appPath);
            release(1);
            handOver(set, ports, n);
            failParked(parked, nparked);
            return;
        }
        if (kr == MACH_RCV_TIMED_OUT) {
            // launchd runs the job again on the next message; a parked request keeps the gate waiting.
            if (!nheld && !nparked && nowMs() - lastMsg >= waitIdleMs) exit(0);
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
            // A proxy is never refused: it would retry with a growing backoff and drop what an app asked it.
            // Its request is taken off the port, so those behind it are refused, and waits until an app that uses this daemon runs.
            if (isProxy(path) && !isApp(path)) {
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
            int app = isApp(path);
            int dep = !app && startedFor(pid, path, theirCats, sizeof theirCats) && sharedCats(theirCats, myCats, via, sizeof via);
            if (app || dep) {
                logf_("started for %s (%s)", path, names[k]);
                recordStarted(app ? myCats : via);
                if (dep) parentPid = pid, snprintf(parentPath, sizeof parentPath, "%s", path);
                release(1);
                handOver(set, ports, n);
                failParked(parked, nparked);
                return;
            }
            // Anyone else is refused, as if the daemon were disabled; a client retrying in a tight loop
            // has its messages held a moment first, so it cannot spin the CPU.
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
            if (looping && nheld < maxHeld) {
                held[nheld++] = (struct held){m, nowMs() + holdMs};
            } else {
                mach_msg_destroy(m);
                free(m);
            }
        }
    }
}
