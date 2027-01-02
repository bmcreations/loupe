// Taps, touches, text and the accessibility tree. Everything here runs on the
// main thread and works in points in the main window's space.
#import "iosapp.h"
#import <dlfcn.h>
#import <mach/mach_time.h>

#pragma mark - Accessibility

// pixels turns a rectangle on the screen into the screenshot's pixels.
static CGRect pixels(CGRect r) {
    UIWindow *w = mainWindow();
    return CGRectApplyAffineTransform([w convertRect:r fromCoordinateSpace:w.screen.coordinateSpace], CGAffineTransformMakeScale(kScale, kScale));
}

// children returns e's accessibility children back to front. A view without
// its own list of elements passes on to its subviews.
static NSArray *children(id e) {
    NSArray *own = [e accessibilityElements];
    if (own) return own;
    if (![e isKindOfClass:UIView.class] || [e isAccessibilityElement]) return @[];
    NSArray<UIView *> *views = ((UIView *)e).subviews;
    // A modal view hides everything behind it, but not what is in front.
    NSUInteger modal = [views indexOfObjectWithOptions:NSEnumerationReverse passingTest:^(UIView *v, NSUInteger i, BOOL *stop) { return (BOOL)(v.accessibilityViewIsModal && !v.hidden); }];
    return modal == NSNotFound ? views : [views subarrayWithRange:NSMakeRange(modal, views.count - modal)];
}

static BOOL skipped(id e) {
    if ([e accessibilityElementsHidden]) return YES;
    return [e isKindOfClass:UIView.class] && (((UIView *)e).hidden || ((UIView *)e).alpha < 0.01);
}

// traits names what e is, the most telling first. Loupe maps the words to roles,
// so those a phone's tree also has are spelled as there: see phoneAXRoles in
// internal/target/ios. UIKit has no public trait for a field to type in.
static NSArray<NSString *> *traits(id e) {
    struct { UIAccessibilityTraits trait; NSString *name; } all[] = {
        {UIAccessibilityTraitSearchField, @"Search Field"}, {UIAccessibilityTraitToggleButton, @"Toggle Button"}, {UIAccessibilityTraitLink, @"Link"},
        {UIAccessibilityTraitButton, @"Button"}, {UIAccessibilityTraitAdjustable, @"Adjustable"}, {UIAccessibilityTraitHeader, @"Header"},
        {UIAccessibilityTraitKeyboardKey, @"Keyboard Key"}, {UIAccessibilityTraitTabBar, @"Tab Bar"}, {UIAccessibilityTraitImage, @"Image"},
        {UIAccessibilityTraitStaticText, @"Static Text"},
    };
    NSMutableArray *names = [NSMutableArray new];
    UIAccessibilityTraits t = [e accessibilityTraits];
    for (size_t i = 0; i < sizeof all / sizeof *all; i++) if (t & all[i].trait) [names addObject:all[i].name];
    if ([e isKindOfClass:UITextField.class]) [names addObject:@"Text Field"];
    if ([e isKindOfClass:UITextView.class] && ((UITextView *)e).editable) [names addObject:@"Text Area"];
    return names;
}

static void walk(id e, int depth, NSMutableArray *out) {
    if (depth > 80 || skipped(e)) return;
    if ([e isAccessibilityElement]) {
        // A control may take taps in only a part of its frame: a switch's row does.
        CGRect f = pixels([e accessibilityFrame]), tap = pixels((CGRect){[e accessibilityActivationPoint]});
        UIAccessibilityTraits t = [e accessibilityTraits];
        NSString *identifier = [e respondsToSelector:@selector(accessibilityIdentifier)] ? [e accessibilityIdentifier] : nil;
        NSString *value = [e accessibilityValue];
        if (!value.length && [e isKindOfClass:UITextField.class]) value = ((UITextField *)e).placeholder;
        [out addObject:@{
            @"traits": traits(e), @"text": [e accessibilityLabel] ?: @"", @"value": value ?: @"", @"id": identifier ?: @"",
            @"bounds": @[@(lround(CGRectGetMinX(f))), @(lround(CGRectGetMinY(f))), @(lround(CGRectGetMaxX(f))), @(lround(CGRectGetMaxY(f)))],
            @"tap": @[@(lround(tap.origin.x)), @(lround(tap.origin.y))],
            @"enabled": @((t & UIAccessibilityTraitNotEnabled) == 0), @"selected": @((t & UIAccessibilityTraitSelected) != 0),
        }];
    }
    for (id child in children(e)) walk(child, depth + 1, out);
}

NSArray<NSDictionary *> *accessibilityTree(void) {
    NSMutableArray *out = [NSMutableArray new];
    for (UIWindow *w in appWindows()) walk(w, 0, out);
    return out;
}

#pragma mark - Touches

// touch gives UIKit the event a finger on the screen makes. UIKit does the hit
// testing and builds the touch itself, so gestures, SwiftUI controls and
// scroll views all see an ordinary one.
static void touch(CGPoint p, UITouchPhase phase) {
    static CFTypeRef (*digitizer)(CFAllocatorRef, uint64_t, uint32_t, uint32_t, uint32_t, uint32_t, uint32_t, double, double, double, double, double, Boolean, Boolean, uint32_t);
    static CFTypeRef (*finger)(CFAllocatorRef, uint64_t, uint32_t, uint32_t, uint32_t, double, double, double, double, double, Boolean, Boolean, uint32_t);
    static void (*append)(CFTypeRef, CFTypeRef, uint32_t);
    static void (*set)(CFTypeRef, uint32_t, int);
    static void (*setReal)(CFTypeRef, uint32_t, double);
    static void (*address)(CFTypeRef, uint32_t, uint8_t, uint8_t, CFStringRef, double, float);
    static dispatch_once_t once;
    dispatch_once(&once, ^{
        void *kit = dlopen("/System/Library/Frameworks/IOKit.framework/IOKit", RTLD_NOW);
        digitizer = dlsym(kit, "IOHIDEventCreateDigitizerEvent");
        finger = dlsym(kit, "IOHIDEventCreateDigitizerFingerEvent");
        append = dlsym(kit, "IOHIDEventAppendEvent");
        set = dlsym(kit, "IOHIDEventSetIntegerValue");
        setReal = dlsym(kit, "IOHIDEventSetFloatValue");
        address = dlsym(RTLD_DEFAULT, "BKSHIDEventSetDigitizerInfo");
    });
    UIApplication *app = UIApplication.sharedApplication;
    SEL enqueue = sel_registerName("_enqueueHIDEvent:");
    if (!digitizer || !finger || !append || !set || !setReal || !address || ![app respondsToSelector:enqueue]) return;

    static uint32_t context;
    if (phase == UITouchPhaseBegan) {
        context = 0;
        for (UIWindow *w in appWindows()) if ([w hitTest:p withEvent:nil]) context = SEND(uint32_t)(w, sel_registerName("_contextId"));
    }
    if (!context) return;
    enum { kHand = 3, kRange = 1, kTouch = 2, kPosition = 4, kCancel = 128, kMajorRadius = (11 << 16) | 20, kMinorRadius, kDisplayIntegrated = (11 << 16) | 25 };
    BOOL down = phase == UITouchPhaseBegan || phase == UITouchPhaseMoved;
    uint32_t mask = phase == UITouchPhaseMoved ? kPosition : phase == UITouchPhaseCancelled ? kRange | kTouch | kCancel : kRange | kTouch;
    uint64_t now = mach_absolute_time();
    CFTypeRef hand = digitizer(NULL, now, kHand, 0, 0, mask, 0, 0, 0, 0, 0, 0, down, down, 0);
    CFTypeRef tip = finger(NULL, now, 1, 2, mask, p.x, p.y, 0, down, 0, down, down, 0);
    set(hand, kDisplayIntegrated, 1);
    set(tip, kDisplayIntegrated, 1);
    // How far outside a control a touch still counts follows the finger's
    // size. The field holds a share of the display's width; 20 pt gives the
    // same reach as the iOS simulator.
    UIScreen *screen = UIScreen.mainScreen;
    double radius = 20 * screen.nativeScale / screen.nativeBounds.size.width;
    setReal(tip, kMajorRadius, radius);
    setReal(tip, kMinorRadius, radius);
    append(hand, tip, 0);
    address(hand, context, 0, 0, NULL, 0, 0);
    SEND(void, CFTypeRef)(app, enqueue, hand);
    CFRelease(tip);
    CFRelease(hand);
    if (!down) context = 0;
}

void tapAt(CGPoint p, void (^done)(void)) {
    touch(p, UITouchPhaseBegan);
    dispatch_after(dispatch_time(DISPATCH_TIME_NOW, 60 * NSEC_PER_MSEC), dispatch_get_main_queue(), ^{
        touch(p, UITouchPhaseEnded);
        done();
    });
}

// Momentum comes from the moves' own timing, so they are paced, not batched.
void swipe(CGPoint from, CGPoint to, double seconds, void (^done)(void)) {
    seconds = MAX(seconds, 0.02);
    double start = CACurrentMediaTime();
    touch(from, UITouchPhaseBegan);
    dispatch_source_t timer = dispatch_source_create(DISPATCH_SOURCE_TYPE_TIMER, 0, 0, dispatch_get_main_queue());
    dispatch_source_set_timer(timer, DISPATCH_TIME_NOW, NSEC_PER_SEC / 120, 0);
    dispatch_source_set_event_handler(timer, ^{
        double k = MIN(1, (CACurrentMediaTime() - start) / seconds);
        CGPoint p = {from.x + (to.x - from.x) * k, from.y + (to.y - from.y) * k};
        touch(p, UITouchPhaseMoved);
        if (k < 1) return;
        touch(p, UITouchPhaseEnded);
        dispatch_source_cancel(timer);
        done();
    });
    dispatch_resume(timer);
}

void viewerTouch(NSString *phase, CGPoint p) {
    NSDictionary *phases = @{@"down": @(UITouchPhaseBegan), @"move": @(UITouchPhaseMoved), @"up": @(UITouchPhaseEnded)};
    touch(p, phases[phase] ? [phases[phase] integerValue] : UITouchPhaseCancelled);
}

#pragma mark - Text and keys

static UIView *firstResponder(UIView *v) {
    if (v.isFirstResponder) return v;
    for (UIView *s in v.subviews) {
        UIView *hit = firstResponder(s);
        if (hit) return hit;
    }
    return nil;
}

NSString *enterText(NSString *text) {
    UIView *field = nil;
    for (UIWindow *w in appWindows()) field = firstResponder(w) ?: field;
    if (![field conformsToProtocol:@protocol(UIKeyInput)]) return @"no text field has focus";
    [text enumerateSubstringsInRange:NSMakeRange(0, text.length) options:NSStringEnumerationByComposedCharacterSequences
                          usingBlock:^(NSString *s, NSRange a, NSRange b, BOOL *stop) { [(id<UIKeyInput>)field insertText:s]; }];
    return nil;
}

// A key event needs a real system event under it: UIKit reads one, and an app
// aborts without it. The system marks that event with whatever modifiers the
// Mac's user holds at the time, and Command-Left is not Left, so each key gets
// only the flags it always carries: function and keypad for an arrow.
NSString *pressKey(NSString *name) {
    NSNumber *code = @{@"enter": @36, @"tab": @48, @"space": @49, @"delete": @51, @"escape": @53, @"left": @123, @"right": @124, @"down": @125, @"up": @126}[name];
    if (!code) return [@"unknown key " stringByAppendingString:name];
    void *graphics = dlopen("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics", RTLD_NOW);
    CFTypeRef (*make)(CFTypeRef, uint16_t, bool) = dlsym(graphics, "CGEventCreateKeyboardEvent");
    void (*setFlags)(CFTypeRef, uint64_t) = dlsym(graphics, "CGEventSetFlags");
    id target = nil;
    id app = SEND(id)((id)objc_getClass("NSApplication"), sel_registerName("sharedApplication"));
    for (id w in [app valueForKey:@"windows"]) if ([NSStringFromClass([w class]) containsString:@"UINSWindow"]) target = w;
    if (!make || !setFlags || !target) return @"keys are not available on this macOS";
    for (int down = 1; down >= 0; down--) {
        CFTypeRef raw = make(NULL, code.unsignedShortValue, down);
#ifdef LOUPE_TEST_COMMAND_HELD // set by the typing gate alone: as if the user held Command
        if (raw) setFlags(raw, 0x100000);
#endif
        if (raw) setFlags(raw, code.intValue >= 123 ? 0x800000 | 0x200000 : 0);
        id event = raw ? SEND(id, CFTypeRef)((id)objc_getClass("NSEvent"), sel_registerName("eventWithCGEvent:"), raw) : nil;
        if (event) SEND(void, id)(target, sel_registerName("sendEvent:"), event);
        if (raw) CFRelease(raw);
    }
    return nil;
}
