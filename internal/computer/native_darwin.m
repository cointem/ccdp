//go:build darwin && cgo

#import <Cocoa/Cocoa.h>
#import <ApplicationServices/ApplicationServices.h>
#import <ScreenCaptureKit/ScreenCaptureKit.h>

static NSDictionary *failure(NSString *message) { return @{ @"error": message ?: @"Computer driver failed" }; }

static NSDictionary *displayInfoForID(CGDirectDisplayID display, CGDirectDisplayID mainID) {
    CGRect r = CGDisplayBounds(display);
    return @{
        @"id": @(display),
        @"x": @(r.origin.x),
        @"y": @(r.origin.y),
        @"width": @(r.size.width),
        @"height": @(r.size.height),
        @"main": (display == mainID) ? @YES : @NO,
    };
}

static NSArray *allDisplays(void) {
    CGDirectDisplayID mainID = CGMainDisplayID();
    CGDirectDisplayID ids[32];
    uint32_t count = 0;
    if (CGGetActiveDisplayList(32, ids, &count) != kCGErrorSuccess || count == 0) {
        return @[ displayInfoForID(mainID, mainID) ];
    }
    NSMutableArray *list = [NSMutableArray arrayWithCapacity:count];
    for (uint32_t i = 0; i < count; i++) {
        [list addObject:displayInfoForID(ids[i], mainID)];
    }
    return list;
}

static double displayBackingScale(CGDirectDisplayID displayID) {
    CGDisplayModeRef mode = CGDisplayCopyDisplayMode(displayID);
    if (!mode) { return 2.0; }
    size_t pw = CGDisplayModeGetPixelWidth(mode);
    size_t lw = CGDisplayModeGetWidth(mode);
    CGDisplayModeRelease(mode);
    if (lw == 0) { return 1.0; }
    double scale = (double)pw / (double)lw;
    return scale >= 1.0 ? scale : 1.0;
}

static NSDictionary *status(BOOL prompt) {
    BOOL supported = NO;
    if (@available(macOS 14.0, *)) { supported = YES; }
    BOOL screen = CGPreflightScreenCaptureAccess();
    if (prompt && supported && !screen) { screen = CGRequestScreenCaptureAccess(); }
    BOOL accessibility = AXIsProcessTrustedWithOptions((__bridge CFDictionaryRef)@{ (__bridge NSString *)kAXTrustedCheckOptionPrompt: @(prompt) });
    CGDirectDisplayID mainID = CGMainDisplayID();
    return @{
        @"status": @{
            @"supported": @(supported),
            @"screen_recording": @(screen),
            @"accessibility": @(accessibility),
            @"display": displayInfoForID(mainID, mainID),
            @"displays": allDisplays(),
        }
    };
}

static NSDictionary *screenshot(NSDictionary *request) {
    if (!CGPreflightScreenCaptureAccess()) { return failure(@"Screen Recording permission was revoked"); }
    if (@available(macOS 14.0, *)) {
        CGDirectDisplayID mainID = CGMainDisplayID();
        CGDirectDisplayID displayID = [request[@"display_id"] unsignedIntValue];
        if (displayID == 0) { displayID = mainID; }
        NSDictionary *bounds = displayInfoForID(displayID, mainID);
        double width = [bounds[@"width"] doubleValue], height = [bounds[@"height"] doubleValue];
        if (width <= 0 || height <= 0) { return failure(@"No active target display"); }

        NSDictionary *srcDict = request[@"source_rect"];
        BOOL hasSourceRect = [srcDict isKindOfClass:[NSDictionary class]];
        CGRect sourceRect = CGRectZero;
        NSInteger pixelWidth = 0, pixelHeight = 0;
        NSDictionary *regionInfo = nil;

        if (hasSourceRect) {
            double sx = [srcDict[@"x"] doubleValue];
            double sy = [srcDict[@"y"] doubleValue];
            double sw = [srcDict[@"width"] doubleValue];
            double sh = [srcDict[@"height"] doubleValue];
            if (sw <= 0 || sh <= 0 || sx < 0 || sy < 0 || sx + sw > width + 0.5 || sy + sh > height + 0.5) {
                return failure(@"Invalid screenshot source region");
            }
            if (sx + sw > width) { sw = width - sx; }
            if (sy + sh > height) { sh = height - sy; }
            sourceRect = CGRectMake(sx, sy, sw, sh);
            double backing = displayBackingScale(displayID);
            double scale = fmin(backing, 1280.0 / fmax(sw, sh));
            pixelWidth = MAX(1, MIN(1280, (NSInteger)lround(sw * scale)));
            pixelHeight = MAX(1, MIN(1280, (NSInteger)lround(sh * scale)));
            regionInfo = @{
                @"x": @([bounds[@"x"] doubleValue] + sx),
                @"y": @([bounds[@"y"] doubleValue] + sy),
                @"width": @(sw),
                @"height": @(sh),
            };
        } else {
            double scale = fmin(1.0, 1280.0 / fmax(width, height));
            pixelWidth = MAX(1, (NSInteger)lround(width * scale));
            pixelHeight = MAX(1, (NSInteger)lround(height * scale));
        }

        dispatch_semaphore_t done = dispatch_semaphore_create(0);
        __block NSDictionary *result;
        [SCShareableContent getShareableContentExcludingDesktopWindows:YES onScreenWindowsOnly:YES completionHandler:^(SCShareableContent *content, NSError *error) {
            if (error) { result = failure(error.localizedDescription); dispatch_semaphore_signal(done); return; }
            SCDisplay *target = nil;
            for (SCDisplay *display in content.displays) {
                if (display.displayID == displayID) { target = display; break; }
            }
            if (!target) { result = failure(@"Target display disappeared"); dispatch_semaphore_signal(done); return; }
            SCContentFilter *filter = [[SCContentFilter alloc] initWithDisplay:target excludingWindows:@[]];
            SCStreamConfiguration *config = [[SCStreamConfiguration alloc] init];
            config.width = pixelWidth;
            config.height = pixelHeight;
            config.showsCursor = YES;
            if (hasSourceRect) {
                config.sourceRect = sourceRect;
            }
            [SCScreenshotManager captureImageWithFilter:filter configuration:config completionHandler:^(CGImageRef image, NSError *captureError) {
                @autoreleasepool {
                    if (!image || captureError) { result = failure(captureError.localizedDescription ?: @"Empty screenshot"); }
                    else if (![bounds isEqualToDictionary:displayInfoForID(displayID, CGMainDisplayID())]) { result = failure(@"Display changed while capturing; take a fresh screenshot"); }
                    else {
                        NSBitmapImageRep *bitmap = [[NSBitmapImageRep alloc] initWithCGImage:image];
                        NSData *jpeg = [bitmap representationUsingType:NSBitmapImageFileTypeJPEG properties:@{ NSImageCompressionFactor: @0.75 }];
                        if (!jpeg || jpeg.length > (2 << 20)) { result = failure(@"Screenshot exceeded image budget"); }
                        else {
                            NSMutableDictionary *frame = [@{
                                @"width": @(CGImageGetWidth(image)),
                                @"height": @(CGImageGetHeight(image)),
                                @"display": bounds,
                            } mutableCopy];
                            if (regionInfo) {
                                frame[@"region"] = regionInfo;
                            }
                            result = @{ @"frame": frame, @"image": [jpeg base64EncodedStringWithOptions:0] };
                        }
                    }
                    dispatch_semaphore_signal(done);
                }
            }];
        }];
        if (dispatch_semaphore_wait(done, dispatch_time(DISPATCH_TIME_NOW, 15 * NSEC_PER_SEC)) != 0) { return failure(@"Screenshot timed out"); }
        return result ?: failure(@"Screenshot returned no result");
    }
    return failure(@"Computer requires macOS 14 or later");
}

static NSString *truncateString(NSString *s, NSUInteger maxLen) {
    if (![s isKindOfClass:[NSString class]] || s.length == 0) { return nil; }
    NSString *trimmed = [s stringByTrimmingCharactersInSet:[NSCharacterSet whitespaceAndNewlineCharacterSet]];
    if (trimmed.length == 0) { return nil; }
    if (trimmed.length <= maxLen) { return trimmed; }
    NSRange range = [trimmed rangeOfComposedCharacterSequencesForRange:NSMakeRange(0, maxLen)];
    return [[trimmed substringWithRange:range] stringByAppendingString:@"..."];
}

static NSDictionary *windowDictFromInfo(NSDictionary *info, pid_t frontPID, NSMutableDictionary *bundleCache) {
    NSInteger layer = [info[(NSString *)kCGWindowLayer] integerValue];
    if (layer != 0) { return nil; }
    double alpha = [info[(NSString *)kCGWindowAlpha] doubleValue];
    if (alpha <= 0.01) { return nil; }
    CGRect bounds = CGRectZero;
    CFDictionaryRef boundsRef = (__bridge CFDictionaryRef)info[(NSString *)kCGWindowBounds];
    if (!boundsRef || !CGRectMakeWithDictionaryRepresentation(boundsRef, &bounds)) { return nil; }
    if (bounds.size.width < 20 || bounds.size.height < 20) { return nil; }
    pid_t pid = (pid_t)[info[(NSString *)kCGWindowOwnerPID] intValue];
    NSString *appName = info[(NSString *)kCGWindowOwnerName] ?: @"";
    if (appName.length == 0) { return nil; }

    NSNumber *pidKey = @(pid);
    NSString *bundleID = bundleCache[pidKey];
    if (!bundleID) {
        NSRunningApplication *running = [NSRunningApplication runningApplicationWithProcessIdentifier:pid];
        bundleID = running.bundleIdentifier ?: @"";
        bundleCache[pidKey] = bundleID;
    }

    NSMutableDictionary *entry = [@{
        @"id": @([info[(NSString *)kCGWindowNumber] unsignedIntValue]),
        @"pid": @(pid),
        @"app": appName,
        @"bounds": @{
            @"x": @(bounds.origin.x),
            @"y": @(bounds.origin.y),
            @"width": @(bounds.size.width),
            @"height": @(bounds.size.height),
        },
    } mutableCopy];
    if (bundleID.length > 0) { entry[@"bundle_id"] = bundleID; }
    NSString *title = truncateString(info[(NSString *)kCGWindowName], 160);
    if (title) { entry[@"title"] = title; }
    if (pid == frontPID && frontPID > 0) { entry[@"active"] = @YES; }
    return entry;
}

static NSDictionary *listWindows(NSDictionary *request) {
    if (!CGPreflightScreenCaptureAccess()) { return failure(@"Screen Recording permission was revoked"); }
    NSInteger maxResults = [request[@"max_results"] integerValue];
    if (maxResults <= 0 || maxResults > 80) { maxResults = 40; }

    NSRunningApplication *front = [[NSWorkspace sharedWorkspace] frontmostApplication];
    pid_t frontPID = front ? front.processIdentifier : 0;

    CFArrayRef rawList = CGWindowListCopyWindowInfo(kCGWindowListOptionOnScreenOnly | kCGWindowListExcludeDesktopElements, kCGNullWindowID);
    if (!rawList) { return failure(@"Could not query desktop windows"); }
    NSArray *list = CFBridgingRelease(rawList);

    NSMutableArray *windows = [NSMutableArray array];
    NSMutableDictionary *bundleCache = [NSMutableDictionary dictionary];
    for (NSDictionary *info in list) {
        if ((NSInteger)windows.count >= maxResults) { break; }
        NSDictionary *entry = windowDictFromInfo(info, frontPID, bundleCache);
        if (entry) { [windows addObject:entry]; }
    }
    return @{ @"windows": windows };
}

static NSDictionary *focusApp(NSDictionary *request) {
    if (!AXIsProcessTrusted() || !CGPreflightScreenCaptureAccess()) {
        return failure(@"Desktop permissions were revoked; cannot focus application");
    }
    pid_t wantPID = (pid_t)[request[@"pid"] intValue];
    NSString *wantBundle = [request[@"bundle_id"] isKindOfClass:[NSString class]] ? [request[@"bundle_id"] stringByTrimmingCharactersInSet:[NSCharacterSet whitespaceAndNewlineCharacterSet]] : @"";
    NSString *wantApp = [request[@"app"] isKindOfClass:[NSString class]] ? [request[@"app"] stringByTrimmingCharactersInSet:[NSCharacterSet whitespaceAndNewlineCharacterSet]] : @"";

    NSRunningApplication *target = nil;
    if (wantPID > 0) {
        target = [NSRunningApplication runningApplicationWithProcessIdentifier:wantPID];
    } else {
        NSArray<NSRunningApplication *> *apps = [[NSWorkspace sharedWorkspace] runningApplications];
        NSRunningApplication *partial = nil;
        for (NSRunningApplication *app in apps) {
            if (app.terminated || app.activationPolicy == NSApplicationActivationPolicyProhibited) { continue; }
            if (wantBundle.length > 0 && app.bundleIdentifier && [app.bundleIdentifier caseInsensitiveCompare:wantBundle] == NSOrderedSame) {
                target = app;
                break;
            }
            if (wantApp.length > 0 && app.localizedName) {
                if ([app.localizedName caseInsensitiveCompare:wantApp] == NSOrderedSame) {
                    target = app;
                    break;
                }
                if (!partial && [app.localizedName rangeOfString:wantApp options:NSCaseInsensitiveSearch].location != NSNotFound) {
                    partial = app;
                }
            }
        }
        if (!target) { target = partial; }
    }

    if (!target || target.terminated) {
        return failure(@"No matching running application found; use windows to inspect running apps");
    }
    if (target.isHidden) {
        [target unhide];
    }
    BOOL activated = [target activateWithOptions:NSApplicationActivateAllWindows];
    if (!activated) {
        return failure(@"Could not activate target application");
    }

    pid_t pid = target.processIdentifier;
    NSDictionary *focused = nil;
    CFArrayRef rawList = CGWindowListCopyWindowInfo(kCGWindowListOptionOnScreenOnly | kCGWindowListExcludeDesktopElements, kCGNullWindowID);
    if (rawList) {
        NSArray *list = CFBridgingRelease(rawList);
        NSMutableDictionary *bundleCache = [NSMutableDictionary dictionary];
        for (NSDictionary *info in list) {
            if ((pid_t)[info[(NSString *)kCGWindowOwnerPID] intValue] != pid) { continue; }
            NSDictionary *entry = windowDictFromInfo(info, pid, bundleCache);
            if (entry) { focused = entry; break; }
        }
    }
    if (!focused) {
        NSMutableDictionary *fallback = [@{
            @"id": @(0),
            @"pid": @(pid),
            @"app": target.localizedName ?: @"",
            @"bounds": @{ @"x": @(0), @"y": @(0), @"width": @(0), @"height": @(0) },
            @"active": @YES,
        } mutableCopy];
        if (target.bundleIdentifier.length > 0) { fallback[@"bundle_id"] = target.bundleIdentifier; }
        focused = fallback;
    }
    return @{ @"focused": focused };
}

static id axCopyAttribute(AXUIElementRef el, CFStringRef attr) {
    CFTypeRef val = NULL;
    if (AXUIElementCopyAttributeValue(el, attr, &val) != kAXErrorSuccess || !val) {
        return nil;
    }
    return CFBridgingRelease(val);
}

static BOOL axElementBounds(AXUIElementRef el, CGRect *outRect) {
    CFTypeRef posRef = NULL, sizeRef = NULL;
    if (AXUIElementCopyAttributeValue(el, kAXPositionAttribute, &posRef) != kAXErrorSuccess || !posRef) {
        return NO;
    }
    if (AXUIElementCopyAttributeValue(el, kAXSizeAttribute, &sizeRef) != kAXErrorSuccess || !sizeRef) {
        CFRelease(posRef);
        return NO;
    }
    CGPoint pt = CGPointZero;
    CGSize sz = CGSizeZero;
    BOOL ok = (CFGetTypeID(posRef) == AXValueGetTypeID() && AXValueGetValue((AXValueRef)posRef, kAXValueCGPointType, &pt)) &&
              (CFGetTypeID(sizeRef) == AXValueGetTypeID() && AXValueGetValue((AXValueRef)sizeRef, kAXValueCGSizeType, &sz));
    CFRelease(posRef);
    CFRelease(sizeRef);
    if (!ok || sz.width < 4 || sz.height < 4) { return NO; }
    *outRect = CGRectMake(pt.x, pt.y, sz.width, sz.height);
    return YES;
}

static NSDictionary *listElements(NSDictionary *request) {
    if (!AXIsProcessTrusted()) { return failure(@"Accessibility permission was revoked"); }
    NSInteger maxResults = [request[@"max_results"] integerValue];
    if (maxResults <= 0 || maxResults > 120) { maxResults = 60; }

    pid_t pid = (pid_t)[request[@"pid"] intValue];
    if (pid <= 0) {
        NSRunningApplication *front = [[NSWorkspace sharedWorkspace] frontmostApplication];
        if (!front) { return failure(@"No frontmost application found"); }
        pid = front.processIdentifier;
    }

    AXUIElementRef appEl = AXUIElementCreateApplication(pid);
    if (!appEl) { return failure(@"Could not inspect application accessibility tree"); }
    AXUIElementSetMessagingTimeout(appEl, 1.0f);

    id rootObj = axCopyAttribute(appEl, kAXFocusedWindowAttribute);
    if (!rootObj) { rootObj = axCopyAttribute(appEl, kAXMainWindowAttribute); }
    if (!rootObj) {
        NSArray *wins = axCopyAttribute(appEl, kAXWindowsAttribute);
        if ([wins isKindOfClass:[NSArray class]] && wins.count > 0) {
            rootObj = wins[0];
        }
    }
    CFRelease(appEl);

    if (!rootObj) {
        return @{ @"elements": @[] };
    }

    NSSet<NSString *> *interactiveRoles = [NSSet setWithArray:@[
        @"AXButton", @"AXTextField", @"AXTextArea", @"AXSearchField", @"AXSecureTextField",
        @"AXPopUpButton", @"AXComboBox", @"AXCheckBox", @"AXRadioButton", @"AXSwitch",
        @"AXLink", @"AXMenuItem", @"AXMenuButton", @"AXTab", @"AXSlider",
        @"AXIncrementor", @"AXDisclosureTriangle", @"AXRow", @"AXCell", @"AXStaticText",
    ]];

    NSMutableArray *results = [NSMutableArray array];
    NSMutableArray *queue = [NSMutableArray arrayWithObject:@{ @"el": rootObj, @"depth": @(0) }];
    NSUInteger cursor = 0;
    NSUInteger visited = 0;
    const NSUInteger maxVisited = 600;
    const NSInteger maxDepth = 10;
    CFAbsoluteTime deadline = CFAbsoluteTimeGetCurrent() + 1.5;

    while (cursor < queue.count && (NSInteger)results.count < maxResults && visited < maxVisited) {
        if (CFAbsoluteTimeGetCurrent() > deadline) { break; }
        NSDictionary *item = queue[cursor++];
        AXUIElementRef el = (__bridge AXUIElementRef)item[@"el"];
        NSInteger depth = [item[@"depth"] integerValue];
        visited++;

        NSString *role = axCopyAttribute(el, kAXRoleAttribute);
        if ([role isKindOfClass:[NSString class]] && [interactiveRoles containsObject:role]) {
            CGRect r = CGRectZero;
            if (axElementBounds(el, &r)) {
                NSString *title = truncateString(axCopyAttribute(el, kAXTitleAttribute), 120);
                if (!title) { title = truncateString(axCopyAttribute(el, kAXDescriptionAttribute), 120); }
                if (!title) { title = truncateString(axCopyAttribute(el, kAXHelpAttribute), 120); }
                id valObj = axCopyAttribute(el, kAXValueAttribute);
                NSString *valStr = nil;
                if ([valObj isKindOfClass:[NSString class]]) {
                    valStr = truncateString(valObj, 120);
                } else if ([valObj isKindOfClass:[NSNumber class]]) {
                    valStr = [valObj stringValue];
                }
                BOOL keep = (title != nil || valStr != nil || ![role isEqualToString:@"AXStaticText"]);
                if (keep) {
                    id enabledObj = axCopyAttribute(el, kAXEnabledAttribute);
                    BOOL enabled = [enabledObj isKindOfClass:[NSNumber class]] ? [enabledObj boolValue] : YES;
                    id focusedObj = axCopyAttribute(el, kAXFocusedAttribute);
                    BOOL focused = [focusedObj isKindOfClass:[NSNumber class]] ? [focusedObj boolValue] : NO;
                    NSMutableDictionary *entry = [@{
                        @"role": role,
                        @"bounds": @{
                            @"x": @(r.origin.x),
                            @"y": @(r.origin.y),
                            @"width": @(r.size.width),
                            @"height": @(r.size.height),
                        },
                        @"enabled": enabled ? @YES : @NO,
                    } mutableCopy];
                    if (title) { entry[@"title"] = title; }
                    if (valStr && ![valStr isEqualToString:title]) { entry[@"value"] = valStr; }
                    if (focused) { entry[@"focused"] = @YES; }
                    [results addObject:entry];
                }
            }
        }

        if (depth < maxDepth) {
            NSArray *children = axCopyAttribute(el, kAXChildrenAttribute);
            if ([children isKindOfClass:[NSArray class]]) {
                NSUInteger limit = MIN(children.count, (NSUInteger)64);
                for (NSUInteger i = 0; i < limit; i++) {
                    if (queue.count >= maxVisited * 2) { break; }
                    [queue addObject:@{ @"el": children[i], @"depth": @(depth + 1) }];
                }
            }
        }
    }
    return @{ @"elements": results };
}

static CGPoint point(NSArray *p) { return CGPointMake([p[0] doubleValue], [p[1] doubleValue]); }

static BOOL postMouse(CGEventType type, CGPoint p, CGMouseButton button, int clickCount, CGEventFlags flags) {
    CGEventRef e = CGEventCreateMouseEvent(NULL, type, p, button);
    if (!e) { return NO; }
    CGEventSetFlags(e, flags);
    CGEventSetIntegerValueField(e, kCGMouseEventClickState, clickCount);
    CGEventPost(kCGHIDEventTap, e);
    CFRelease(e);
    return YES;
}

static BOOL postKey(CGKeyCode code, CGEventFlags flags, const UniChar *text, UniCharCount count) {
    CGEventRef down = CGEventCreateKeyboardEvent(NULL, code, true);
    CGEventRef up = CGEventCreateKeyboardEvent(NULL, code, false);
    if (!down || !up) { if (down) CFRelease(down); if (up) CFRelease(up); return NO; }
    CGEventSetFlags(down, flags);
    CGEventSetFlags(up, flags);
    if (text) { CGEventKeyboardSetUnicodeString(down, count, text); CGEventKeyboardSetUnicodeString(up, count, text); }
    CGEventPost(kCGHIDEventTap, down);
    CGEventPost(kCGHIDEventTap, up);
    CFRelease(down);
    CFRelease(up);
    return YES;
}

static BOOL typeUnicodeSegment(NSString *segment) {
    BOOL ok = YES;
    for (NSUInteger offset = 0; offset < segment.length && ok;) {
        NSUInteger n = MIN((NSUInteger)20, segment.length - offset);
        if (offset + n < segment.length && CFStringIsSurrogateHighCharacter([segment characterAtIndex:offset + n - 1])) { n--; }
        UniChar chars[20];
        [segment getCharacters:chars range:NSMakeRange(offset, n)];
        ok = postKey(0, 0, chars, n);
        offset += n;
        usleep(1000);
    }
    return ok;
}

static BOOL postText(NSString *text) {
    BOOL ok = YES;
    NSUInteger start = 0;
    NSUInteger len = text.length;
    for (NSUInteger i = 0; i < len && ok; i++) {
        unichar ch = [text characterAtIndex:i];
        if (ch == '\n' || ch == '\r' || ch == '\t') {
            if (i > start) {
                ok = typeUnicodeSegment([text substringWithRange:NSMakeRange(start, i - start)]);
                if (!ok) { return NO; }
            }
            if (ch == '\r' && i + 1 < len && [text characterAtIndex:i + 1] == '\n') {
                i++;
            }
            CGKeyCode code = (ch == '\t') ? 48 : 36;
            ok = postKey(code, 0, NULL, 0);
            usleep(5000);
            start = i + 1;
        }
    }
    if (ok && start < len) {
        ok = typeUnicodeSegment([text substringFromIndex:start]);
    }
    return ok;
}

static NSDictionary *action(NSDictionary *request) {
    if (!AXIsProcessTrusted() || !CGPreflightScreenCaptureAccess()) { return failure(@"Desktop permissions were revoked; no input was sent"); }
    NSDictionary *a = request[@"action"];
    NSString *type = a[@"type"];
    CGEventFlags modFlags = [request[@"modifier_flags"] unsignedLongLongValue];
    BOOL ok = YES;
    if ([type isEqualToString:@"click"] || [type isEqualToString:@"drag"]) {
        NSString *btn = a[@"button"];
        BOOL right = [btn isEqualToString:@"right"];
        BOOL middle = [btn isEqualToString:@"middle"];
        CGMouseButton button = right ? kCGMouseButtonRight : (middle ? kCGMouseButtonCenter : kCGMouseButtonLeft);
        CGEventType downType = right ? kCGEventRightMouseDown : (middle ? kCGEventOtherMouseDown : kCGEventLeftMouseDown);
        CGEventType upType = right ? kCGEventRightMouseUp : (middle ? kCGEventOtherMouseUp : kCGEventLeftMouseUp);
        CGEventType dragType = right ? kCGEventRightMouseDragged : (middle ? kCGEventOtherMouseDragged : kCGEventLeftMouseDragged);
        CGPoint start = point(a[@"position"]), end = start;
        BOOL drag = [type isEqualToString:@"drag"];
        int clicks = drag ? 1 : MAX(1, [a[@"clicks"] intValue]);
        int durationMS = [a[@"duration_ms"] intValue];
        if (durationMS <= 0) { durationMS = 180; }
        int steps = MAX(6, MIN(60, durationMS / 15));
        useconds_t stepDelay = (useconds_t)((durationMS * 1000) / steps);
        // Allocate the release before posting any button-down. Cancellation
        // is handled between primitives, so the release always runs.
        CGEventRef release = CGEventCreateMouseEvent(NULL, upType, start, button);
        if (!release) { return failure(@"Could not allocate mouse event"); }
        for (int i = 1; i <= clicks; i++) {
            ok = postMouse(downType, start, button, i, modFlags);
            if (drag && ok) {
                end = point(a[@"to"]);
                for (int step = 1; step <= steps; step++) {
                    CGPoint p = CGPointMake(start.x + (end.x - start.x) * step / (double)steps, start.y + (end.y - start.y) * step / (double)steps);
                    ok = postMouse(dragType, p, button, 1, modFlags) && ok;
                    usleep(stepDelay);
                }
            }
            CGEventSetLocation(release, end);
            CGEventSetFlags(release, modFlags);
            CGEventSetIntegerValueField(release, kCGMouseEventClickState, i);
            CGEventPost(kCGHIDEventTap, release);
            if (!ok) { break; }
            if (i < clicks) { usleep(60000); }
        }
        CFRelease(release);
    } else if ([type isEqualToString:@"move"]) {
        ok = postMouse(kCGEventMouseMoved, point(a[@"position"]), kCGMouseButtonLeft, 0, 0);
    } else if ([type isEqualToString:@"scroll"]) {
        if ([a[@"position"] isKindOfClass:[NSArray class]] && [a[@"position"] count] == 2) {
            ok = postMouse(kCGEventMouseMoved, point(a[@"position"]), kCGMouseButtonLeft, 0, 0);
            if (ok) { usleep(10000); }
        }
        if (ok) {
            // Positive deltas mean scrolling the viewport right/down.
            CGEventRef e = CGEventCreateScrollWheelEvent(NULL, kCGScrollEventUnitPixel, 2, -[a[@"delta_y"] intValue], -[a[@"delta_x"] intValue]);
            if (!e) { ok = NO; } else { CGEventSetFlags(e, modFlags); CGEventPost(kCGHIDEventTap, e); CFRelease(e); }
        }
    } else if ([type isEqualToString:@"key"]) {
        ok = postKey([request[@"key_code"] unsignedShortValue], [request[@"key_flags"] unsignedLongLongValue], NULL, 0);
    } else if ([type isEqualToString:@"type"]) {
        ok = postText(a[@"text"]);
    } else { return failure(@"Unsupported native action"); }
    return ok ? @{} : failure(@"Input delivery failed; inspect a fresh screenshot before continuing; do not replay actions");
}

char *ccdp_computer(const char *input) {
    @autoreleasepool {
        @try {
            NSData *data = [[NSString stringWithUTF8String:input] dataUsingEncoding:NSUTF8StringEncoding];
            NSDictionary *request = [NSJSONSerialization JSONObjectWithData:data options:0 error:NULL];
            NSString *op = request[@"operation"];
            NSDictionary *result;
            if ([op isEqualToString:@"status"] || [op isEqualToString:@"authorize"]) { result = status([op isEqualToString:@"authorize"]); }
            else if ([op isEqualToString:@"screenshot"]) { result = screenshot(request); }
            else if ([op isEqualToString:@"windows"]) { result = listWindows(request); }
            else if ([op isEqualToString:@"focus"]) { result = focusApp(request); }
            else if ([op isEqualToString:@"elements"]) { result = listElements(request); }
            else if ([op isEqualToString:@"action"]) { result = action(request); }
            else { result = failure(@"Unsupported native operation"); }
            NSData *out = [NSJSONSerialization dataWithJSONObject:result options:0 error:NULL];
            return strdup([[NSString alloc] initWithData:out encoding:NSUTF8StringEncoding].UTF8String);
        } @catch (NSException *e) {
            NSData *out = [NSJSONSerialization dataWithJSONObject:failure(e.reason) options:0 error:NULL];
            return strdup([[NSString alloc] initWithData:out encoding:NSUTF8StringEncoding].UTF8String);
        }
    }
}
