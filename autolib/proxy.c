// proxy.c: a proxy is a system process that asks a daemon on an app's behalf (SpringBoard registering an app
// for push with apsd; SpringBoard and the widget renderer asking chronod for widgets).
#include <CoreFoundation/CoreFoundation.h>
#include <dirent.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>
#include "auto.h"

char proxies[1024];
int widgets; // a proxy asks for widgets (chronod); otherwise for push (apsd)

// A proxy's path ends in one of proxies.
int isProxy(const char *path) {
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

// hasWidget reports whether the app bundle at appDir (…/X.app) carries a WidgetKit extension.
static int hasWidget(const char *appDir) {
    static const char key[] = "com.apple.widgetkit-extension";
    int found = 0;
    for (int s = 0; s < 2 && !found; s++) {
        char sub[4200];
        snprintf(sub, sizeof sub, "%s/%s", appDir, s ? "Extensions" : "PlugIns");
        DIR *d = opendir(sub);
        for (struct dirent *e; d && !found && (e = readdir(d));) {
            char info[4500], buf[65536];
            snprintf(info, sizeof info, "%s/%s/Info.plist", sub, e->d_name);
            int fd = open(info, O_RDONLY);
            if (fd < 0) continue;
            ssize_t r = read(fd, buf, sizeof buf);
            close(fd);
            found = r > 0 && memmem(buf, (size_t)r, key, sizeof key - 1) != NULL;
        }
        if (d) closedir(d);
    }
    return found;
}

// usesProxied reports whether an app binary uses what a proxy asks this daemon for: push, or widgets.
static int usesProxied(const char *path) {
    if (!widgets) return hasPush(path);
    char appDir[4096];
    snprintf(appDir, sizeof appDir, "%s", path);
    char *slash = strrchr(appDir, '/');
    if (slash) *slash = 0;
    return hasWidget(appDir);
}

static CFPropertyListRef readPlist(const char *path) {
    CFURLRef url = CFURLCreateFromFileSystemRepresentation(NULL, (const UInt8 *)path, (CFIndex)strlen(path), false);
    CFReadStreamRef st = url ? CFReadStreamCreateWithFile(NULL, url) : NULL;
    CFPropertyListRef pl = NULL;
    if (st && CFReadStreamOpen(st)) {
        pl = CFPropertyListCreateWithStream(NULL, st, 0, kCFPropertyListImmutable, NULL, NULL);
        CFReadStreamClose(st);
    }
    if (st) CFRelease(st);
    if (url) CFRelease(url);
    return pl;
}

// widgetPlaced walks SpringBoard's icon state for a widget whose app is in apps.
static int widgetPlaced(CFTypeRef v, CFSetRef apps) {
    if (!v) return 0;
    if (CFGetTypeID(v) == CFArrayGetTypeID()) {
        for (CFIndex i = 0; i < CFArrayGetCount(v); i++)
            if (widgetPlaced(CFArrayGetValueAtIndex(v, i), apps)) return 1;
    } else if (CFGetTypeID(v) == CFDictionaryGetTypeID()) {
        CFTypeRef kind = CFDictionaryGetValue(v, CFSTR("elementType")), app = CFDictionaryGetValue(v, CFSTR("containerBundleIdentifier"));
        if (kind && app && CFEqual(kind, CFSTR("widget")) && CFSetContainsValue(apps, app)) return 1;
        CFIndex n = CFDictionaryGetCount(v);
        const void **vals = malloc(sizeof *vals * (size_t)(n ? n : 1));
        CFDictionaryGetKeysAndValues(v, NULL, vals);
        int found = 0;
        for (CFIndex i = 0; i < n && !found; i++) found = widgetPlaced(vals[i], apps);
        free(vals);
        return found;
    }
    return 0;
}

// placedWidget reports whether an installed app's widget is on the Home Screen, read at most every 2 s.
static int placedWidget(void) {
    static long checkedAt;
    static int placed;
    if (time(0) - checkedAt < 2) return placed;
    checkedAt = time(0);
    CFMutableSetRef apps = CFSetCreateMutable(NULL, 0, &kCFTypeSetCallBacks);
    DIR *d = opendir(appsDir);
    for (struct dirent *e; d && (e = readdir(d));) {
        char container[1400];
        snprintf(container, sizeof container, "%s%s", appsDir, e->d_name);
        DIR *c = e->d_name[0] != '.' ? opendir(container) : NULL;
        for (struct dirent *a; c && (a = readdir(c));) {
            size_t k = strlen(a->d_name);
            if (k < 5 || strcmp(a->d_name + k - 4, ".app")) continue;
            char app[2800], info[2900];
            snprintf(app, sizeof app, "%s/%s", container, a->d_name);
            snprintf(info, sizeof info, "%s/Info.plist", app);
            CFPropertyListRef pl = hasWidget(app) ? readPlist(info) : NULL;
            CFTypeRef id = pl && CFGetTypeID(pl) == CFDictionaryGetTypeID() ? CFDictionaryGetValue(pl, CFSTR("CFBundleIdentifier")) : NULL;
            if (id) CFSetAddValue(apps, id);
            if (pl) CFRelease(pl);
        }
        if (c) closedir(c);
    }
    if (d) closedir(d);
    CFPropertyListRef icons = CFSetGetCount(apps) ? readPlist(iconState) : NULL;
    placed = widgetPlaced(icons, apps);
    if (icons) CFRelease(icons);
    CFRelease(apps);
    return placed;
}

// wantedApp finds what a proxy may be asking this daemon for: a running installed app that uses it (its pid),
// or, for widgets, an installed app's widget on the Home Screen (-1). 0 when there is neither.
pid_t wantedApp(char *path, size_t n) {
    static pid_t pids[maxPids];
    static struct { pid_t pid; unsigned long hash; char push; } seen[maxPids];
    static int nseen;
    int count = proc_listallpids(pids, sizeof pids);
    for (int i = 0; i < count; i++) {
        if (pids[i] <= 0 || proc_pidpath(pids[i], path, (uint32_t)n) <= 0 || strncmp(path, appsDir, strlen(appsDir)) || strstr(path, ".appex/")) continue;
        unsigned long h = 5381;
        for (const char *c = path; *c; c++) h = h * 33 + (unsigned char)*c;
        int k = 0;
        while (k < nseen && (seen[k].pid != pids[i] || seen[k].hash != h)) k++;
        // A full cache still answers, uncached, for apps it has no room for.
        int push = k < nseen ? seen[k].push : usesProxied(path);
        if (k == nseen && nseen < maxPids) seen[nseen].pid = pids[i], seen[nseen].hash = h, seen[nseen++].push = (char)push;
        if (push) return pids[i];
    }
    return widgets && placedWidget() ? -1 : 0;
}
