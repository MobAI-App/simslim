// push.c: lets apsd connect to Apple's push service as soon as it starts, so an app's first push token takes a second.
#include <CoreFoundation/CoreFoundation.h>
#include <objc/runtime.h>
#include "auto.h"

static const double connectDelay = 0.5;

typedef id (*timerInit)(id, SEL, double, CFStringRef, id, SEL, id);
static timerInit original;

static id initTimer(id self, SEL cmd, double seconds, CFStringRef service, id target, SEL action, id info) {
    if (seconds > connectDelay && service && CFEqual(service, CFSTR("APSDaemon-courierconnecttimer"))) seconds = connectDelay;
    return original(self, cmd, seconds, service, target, action, info);
}

// connectSooner shortens apsd's wait for 10 quiet seconds before it connects: it is meant for boot, and every
// daemon that connects starts it again. Does nothing where apsd has no such timer.
void connectSooner(void) {
    Class timer = objc_getClass("PCSimpleTimer");
    Method m = timer ? class_getInstanceMethod(timer, sel_registerName("initWithTimeInterval:serviceIdentifier:target:selector:userInfo:")) : NULL;
    if (!m) return;
    original = (timerInit)method_getImplementation(m);
    method_setImplementation(m, (IMP)initTimer);
}
