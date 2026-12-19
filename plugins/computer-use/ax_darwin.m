//go:build darwin && cgo

#import <AppKit/AppKit.h>
#import <ApplicationServices/ApplicationServices.h>
#import "ax_darwin.h"

bool uc_trusted(void) { return AXIsProcessTrusted(); }

int uc_find_app(const char *bundle, UCRef *root, int *pid) {
    @autoreleasepool {
        NSString *identifier = [NSString stringWithUTF8String:bundle];
        NSArray<NSRunningApplication *> *matches = [NSRunningApplication runningApplicationsWithBundleIdentifier:identifier];
        size_t count = 0;
        for (NSRunningApplication *app in matches) {
            if (app.terminated || ![app.bundleIdentifier isEqualToString:identifier] || app.processIdentifier == getpid()) {
                continue;
            }
            *pid = app.processIdentifier;
            count++;
        }
        if (count != 1) {
            return count == 0 ? 1 : 2;
        }
        AXUIElementRef element = AXUIElementCreateApplication(*pid);
        AXUIElementSetMessagingTimeout(element, 0.20f);
        *root = (UCRef)element;
        return 0;
    }
}

static int uc_elements(UCRef element, CFStringRef attribute, UCRef *out) {
    CFTypeRef result = NULL;
    AXError err = AXUIElementCopyAttributeValue((AXUIElementRef)element, attribute, &result);
    if (err != kAXErrorSuccess) {
        return err;
    }
    if (!result || CFGetTypeID(result) != CFArrayGetTypeID()) {
        if (result) CFRelease(result);
        return kAXErrorNoValue;
    }
    *out = (UCRef)result;
    return kAXErrorSuccess;
}

int uc_windows(UCRef app, UCRef *windows) {
    return uc_elements(app, kAXWindowsAttribute, windows);
}

int uc_children(UCRef element, UCRef *children) {
    int status = uc_elements(element, kAXVisibleChildrenAttribute, children);
    if (status == kAXErrorAttributeUnsupported || status == kAXErrorNoValue) {
        status = uc_elements(element, kAXChildrenAttribute, children);
    }
    return status;
}

int uc_count(UCRef array) { return (int)CFArrayGetCount((CFArrayRef)array); }

UCRef uc_at(UCRef array, int index) {
    CFTypeRef item = CFArrayGetValueAtIndex((CFArrayRef)array, index);
    if (CFGetTypeID(item) != AXUIElementGetTypeID()) return 0;
    AXUIElementSetMessagingTimeout((AXUIElementRef)item, 0.20f);
    return (UCRef)CFRetain(item);
}

UCRef uc_retain(UCRef value) { return (UCRef)CFRetain((CFTypeRef)value); }

void uc_release(UCRef value) {
    if (value) CFRelease((CFTypeRef)value);
}

bool uc_owned_by(UCRef element, int pid) {
    pid_t actual = 0;
    return AXUIElementGetPid((AXUIElementRef)element, &actual) == kAXErrorSuccess && actual == pid;
}

char *uc_string(UCRef element, enum UCAttribute attribute, int *status) {
    CFStringRef keys[] = {kAXIdentifierAttribute, kAXRoleAttribute, kAXSubroleAttribute, kAXTitleAttribute, kAXDescriptionAttribute, kAXValueAttribute, CFSTR("AXDOMIdentifier")};
    CFTypeRef value = NULL;
    *status = AXUIElementCopyAttributeValue((AXUIElementRef)element, keys[attribute], &value);
    if (*status != kAXErrorSuccess || !value) return NULL;
    char *result = NULL;
    if (CFGetTypeID(value) == CFStringGetTypeID()) {
        char buffer[4097];
        if (CFStringGetCString((CFStringRef)value, buffer, sizeof buffer, kCFStringEncodingUTF8)) {
            result = strdup(buffer);
        }
    }
    CFRelease(value);
    return result;
}

int uc_click(UCRef element) {
    return AXUIElementPerformAction((AXUIElementRef)element, kAXPressAction);
}

int uc_type(UCRef element, const char *text) {
    Boolean settable = false;
    AXError status = AXUIElementIsAttributeSettable((AXUIElementRef)element, kAXValueAttribute, &settable);
    if (status != kAXErrorSuccess) return status;
    if (!settable) return kAXErrorAttributeUnsupported;
    CFStringRef value = CFStringCreateWithCString(kCFAllocatorDefault, text, kCFStringEncodingUTF8);
    status = AXUIElementSetAttributeValue((AXUIElementRef)element, kAXValueAttribute, value);
    CFRelease(value);
    return status;
}
