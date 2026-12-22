// idle.c: ends a started daemon once no app has used it for SIMSLIM_AUTO_IDLE seconds.
#include <pthread.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>
#include <xpc/xpc.h>
#include "auto.h"

// The iOS SDK marks this unavailable; the simulator's libxpc exports it.
extern pid_t peer_pid(xpc_connection_t) __asm("_xpc_connection_get_pid");

enum { startupLimit = 120, restAfter = 120, maxUsers = 64, stopLimit = 5 };

static _Atomic int appConns, serving;
static int restReplies, lastReplies = -1;
static long repliesSince;
static pid_t users[maxUsers];
static int nusers;
static pthread_mutex_t usersLock = PTHREAD_MUTEX_INITIALIZER;

// noteUse logs the first request each app sends, so `simslim auto report` can tell which apps used the daemon.
// The last maxUsers apps are remembered, so a busy daemon logs each app once, not every request.
static void noteUse(pid_t pid) {
    int seen = 0;
    pthread_mutex_lock(&usersLock);
    for (int i = 0; i < (nusers < maxUsers ? nusers : maxUsers); i++) seen |= users[i] == pid;
    if (!seen) users[nusers++ % maxUsers] = pid;
    pthread_mutex_unlock(&usersLock);
    char path[4096] = "";
    if (!seen && proc_pidpath(pid, path, sizeof path) > 0) logf_("used by %s%s", path, "");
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
        if (xpc_get_type(e) == XPC_TYPE_DICTIONARY) {
            pid_t p = peer_pid(c);
            int app = isAppPid(p);
            if (open_ || app || isToolPid(p)) lastUse = time(0);
            if (app) noteUse(p);
            if (p == starterPid) starterServed = 1;
        }
        if (e == XPC_ERROR_CONNECTION_INVALID && appConn) appConn = 0, appConns--, lastUse = time(0);
        h(e);
    });
}

__attribute__((used)) static struct { const void *replacement, *original; } interposers[]
    __attribute__((section("__DATA,__interpose"))) = {{(const void *)auto_set_event_handler, (const void *)xpc_connection_set_event_handler}};

// awaited: the app that started the daemon is still waiting for it to read its request, for up to startupLimit.
static int awaited(void) {
    char path[4096] = "";
    return starterPid > 0 && !starterServed && time(0) - handedAt < startupLimit &&
        proc_pidpath(starterPid, path, sizeof path) > 0 && !strcmp(path, starterPath);
}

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

// stop asks the daemon to end, as launchd does, so it saves first: swcd writes an app's links 23 s late, or on SIGTERM.
// Some daemons ignore the signal; those are ended after stopLimit seconds, unless an app has come back.
static void stop(void) {
    long asked = time(0);
    kill(getpid(), SIGTERM);
    for (;;) {
        sleep(1);
        if (time(0) - asked >= stopLimit && appConns <= 0 && !awaited() && !busy()) _exit(0);
    }
}

void *idleWatch(void *arg) {
    int step = idleLimit < 2 ? idleLimit : 2;
    for (;;) {
        sleep(step);
        if (appConns > 0 || parentAlive() || awaited() || busy()) lastUse = time(0);
        if (time(0) - lastUse >= idleLimit) {
            // A proxied daemon stays up while what its proxy asks for is still there: an app that uses it, or a placed widget.
            pid_t p = *proxies ? wantedApp(parentPath, sizeof parentPath) : 0;
            if (p != 0) {
                if (p > 0 && p != parentPid) logf_("kept for %s%s", parentPath, "");
                parentPid = p > 0 ? p : 0, lastUse = time(0);
                continue;
            }
            logf_("idle for %s s, exiting%s", getenv("SIMSLIM_AUTO_IDLE"), "");
            stop();
        }
    }
    return NULL;
}
