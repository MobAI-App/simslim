// proxy.c: a proxy is a system process that asks a daemon on an app's behalf (SpringBoard registering an app
// for push with apsd; SpringBoard and the widget renderer asking chronod for widgets).
#include <CoreFoundation/CoreFoundation.h>
#include <dirent.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/sysctl.h>
#include <time.h>
#include <unistd.h>
#include "auto.h"

char proxies[1024], callers[1024];
int widgets; // a proxy asks for widgets (chronod); otherwise for push (apsd)

// endsInOne reports whether path ends in one of the comma-separated list.
static int endsInOne(const char *list, const char *path) {
    size_t n = strlen(path);
    for (const char *p = list; *p;) {
        const char *e = strchr(p, ',');
        size_t k = e ? (size_t)(e - p) : strlen(p);
        if (k && n >= k && strncmp(path + n - k, p, k) == 0) return 1;
        if (!e) break;
        p = e + 1;
    }
    return 0;
}

int isProxy(const char *path) { return endsInOne(proxies, path); }

// A caller is a system process the daemon starts for, as for an app.
int isCaller(const char *path) { return endsInOne(callers, path); }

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

// widgetApps returns the bundle ids of the installed apps that have a widget.
static CFMutableSetRef widgetApps(void) {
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
    return apps;
}

// placedWidget reports whether a widget of one of apps is on the Home Screen, read at most every 2 s.
static int placedWidget(CFSetRef apps) {
    static long checkedAt;
    static int placed;
    if (time(0) - checkedAt < 2) return placed;
    checkedAt = time(0);
    CFPropertyListRef icons = readPlist(iconState);
    placed = widgetPlaced(icons, apps);
    if (icons) CFRelease(icons);
    return placed;
}

static long startedAt(pid_t pid) {
    struct kinfo_proc k = {0};
    size_t n = sizeof k;
    int mib[] = {CTL_KERN, KERN_PROC, KERN_PROC_PID, pid};
    return sysctl(mib, 4, &k, &n, NULL, 0) == 0 && n ? k.kp_proc.p_starttime.tv_sec : 0;
}

// Extension points (a prefix is enough) that work in the background: the system starts them while an app runs, not for it.
static const char *const backgroundPoints[] = {
    "com.apple.widgetkit-extension", "com.apple.appintents-extension", "com.apple.intents-service", "com.apple.AudioUnit-Speech",
    "com.apple.amsengagementd-extension", "com.apple.diagnosticextensions-service", "com.apple.posterkit.provider",
    "com.apple.followup-extension", "com.apple.mlhost.worker", "com.apple.mlruntime.", "com.apple.spotlight.",
};

// isAppScreen reports whether a system process is a screen an installed app opened (the photo picker, a payment sheet):
// an extension that shows UI, or a hidden system app, that started after an app that still runs.
int isAppScreen(pid_t pid, const char *path) {
    static char buf[65536];
    char info[4200];
    snprintf(info, sizeof info, "%s", path);
    char *slash = strrchr(info, '/');
    // These hidden apps are the system's own: it starts them again at any time.
    if (!slash || strstr(path, "/WidgetRenderer_") || strstr(path, "/InputUI.app/") || strstr(path, "/Spotlight.app/")) return 0;
    *slash = 0;
    size_t n = strlen(info);
    int ext = n > 6 && !strcmp(info + n - 6, ".appex");
    int hidden = n > 4 && !strcmp(info + n - 4, ".app") && strstr(info, "/Applications/");
    if (!ext && !hidden) return 0;
    strlcat(info, "/Info.plist", sizeof info);
    int fd = open(info, O_RDONLY);
    if (fd < 0) return 0;
    ssize_t r = read(fd, buf, sizeof buf);
    close(fd);
    static const char tags[] = "SBAppTags", tag[] = "hidden";
    if (r <= 0) return 0;
    for (size_t i = 0; ext && i < sizeof backgroundPoints / sizeof *backgroundPoints; i++)
        if (memmem(buf, (size_t)r, backgroundPoints[i], strlen(backgroundPoints[i]))) return 0;
    if (hidden && !(memmem(buf, (size_t)r, tags, sizeof tags - 1) && memmem(buf, (size_t)r, tag, sizeof tag - 1))) return 0;
    static pid_t pids[maxPids];
    char app[4096];
    long screen = startedAt(pid);
    int count = proc_listallpids(pids, sizeof pids);
    for (int i = 0; i < count; i++)
        if (pids[i] > 0 && proc_pidpath(pids[i], app, sizeof app) > 0 && !strncmp(app, appsDir, strlen(appsDir)) && !strstr(app, ".appex/") && startedAt(pids[i]) <= screen) return 1;
    return 0;
}

// runningApp finds a running installed app that uses this daemon, or 0.
static pid_t runningApp(char *path, size_t n) {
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
    return 0;
}

// wantedApp finds what a proxy may be asking this daemon for: a running installed app that uses it (its pid),
// or, for widgets, an installed app's widget on the Home Screen (-1). 0 when there is neither.
pid_t wantedApp(char *path, size_t n) {
    if (!widgets) return runningApp(path, n);
    // Looking through every process is the slow part, so it waits until an installed app has a widget.
    CFMutableSetRef apps = widgetApps();
    pid_t pid = CFSetGetCount(apps) ? runningApp(path, n) : 0;
    if (!pid && CFSetGetCount(apps) && placedWidget(apps)) pid = -1;
    CFRelease(apps);
    return pid;
}
