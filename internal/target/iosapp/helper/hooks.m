// The changes that make a Mac process look like a phone. Each replaces private
// behaviour, so each checks that what it replaces exists and is skipped, by
// name, when it does not: the app still runs, and info says what is missing.
#import "iosapp.h"
#import "isolate.h"
#import <fcntl.h>
#import <sys/stat.h>

static NSMutableArray<NSString *> *skipped;
static BOOL dark;

NSArray<NSString *> *skippedHooks(void) { return skipped; }

// replace swaps a method of cls and returns the original, or NULL when the
// hook is skipped. Both variables are for the tests. LOUPE_IOSAPP_SKIP names
// hooks to skip. LOUPE_IOSAPP_STRICT ends the app, before it has a window, when a
// hook that keeps it off the Mac's screen is missing.
static IMP replace(NSString *name, const char *cls, const char *sel, const char *types, IMP imp) {
    static NSArray *off;
    off = off ?: [@(getenv("LOUPE_IOSAPP_SKIP") ?: "") componentsSeparatedByString:@","];
    // "+Name" is a class method.
    Class owner = *cls == '+' ? object_getClass(objc_getClass(cls + 1)) : objc_getClass(cls);
    Method m = class_getInstanceMethod(owner, sel_registerName(sel));
    char actual[64] = "";
    for (unsigned i = 0; m && i < method_getNumberOfArguments(m) + 1 && i < 8; i++) {
        char type[32];
        if (i == 0) method_getReturnType(m, type, sizeof type);
        else method_getArgumentType(m, i - 1, type, sizeof type);
        if (i != 1 && i != 2) strlcat(actual, type, sizeof actual);
    }
    BOOL missing = !m || strcmp(actual, types), skip = [off containsObject:name];
    BOOL hides = [@[@"windowAlpha", @"windowOrder", @"sheets", @"menus", @"editMenus"] containsObject:name];
    if (missing && hides && getenv("LOUPE_IOSAPP_STRICT")) fail(name.UTF8String);
    if (missing || skip) [skipped addObject:name];
    // A test that skips one that hides the app gets the report alone, as its
    // windows or menus would show on the Mac.
    if (missing || (skip && !hides)) return NULL;
    return method_setImplementation(m, imp);
}

NSArray<UIWindow *> *appWindows(void) {
    NSMutableArray *all = [NSMutableArray new];
    for (UIScene *s in UIApplication.sharedApplication.connectedScenes) {
        if (![s isKindOfClass:UIWindowScene.class]) continue;
        for (UIWindow *w in ((UIWindowScene *)s).windows) if (!w.hidden) [all addObject:w];
    }
    [all sortWithOptions:NSSortStable usingComparator:^(UIWindow *a, UIWindow *b) { return [@(a.windowLevel) compare:@(b.windowLevel)]; }];
    return all;
}

UIWindow *mainWindow(void) {
    UIWindow *best = nil;
    for (UIWindow *w in appWindows()) {
        if (!w.rootViewController) continue;
        if (w.isKeyWindow) return w;
        best = best ?: w;
    }
    return best;
}

static void shape(UIWindow *w) {
    id<UITraitOverrides> t = w.traitOverrides;
    t.userInterfaceIdiom = UIUserInterfaceIdiomPhone;
    t.horizontalSizeClass = UIUserInterfaceSizeClassCompact;
    t.verticalSizeClass = UIUserInterfaceSizeClassRegular;
    t.displayScale = kScale;
    t.activeAppearance = UIUserInterfaceActiveAppearanceActive;
    w.overrideUserInterfaceStyle = dark ? UIUserInterfaceStyleDark : UIUserInterfaceStyleLight;
}

void setAppearance(BOOL on) {
    dark = on;
    for (UIWindow *w in appWindows()) shape(w);
}

static CGFloat three(id self, SEL _cmd) { return kScale; }
static UIUserInterfaceIdiom phone(id self, SEL _cmd) { return UIUserInterfaceIdiomPhone; }
static UIEdgeInsets phoneInsets(id self, SEL _cmd, long orientation, BOOL statusBarHidden, long axis) { return UIEdgeInsetsMake(kSafeTop, 0, kSafeBottom, 0); }
static double one(id self, SEL _cmd) { return 1; }
static BOOL no(id self, SEL _cmd) { return NO; }

static void (*setAlpha)(id, SEL, double);
static void (*order)(id, SEL, id);
static void stayClear(id self, SEL _cmd, double alpha) { setAlpha(self, _cmd, 0); }
// Every way to show a window ends here, panels and popups included.
static void orderClear(id self, SEL _cmd, id how) {
    SEND(void, double)(self, sel_registerName("setAlphaValue:"), 0);
    SEND(void, BOOL)(self, sel_registerName("setIgnoresMouseEvents:"), YES);
    // In the display's own colours, nine tenths of a capture is spent on
    // converting them to sRGB.
    SEND(void, id)(self, sel_registerName("setColorSpace:"), SEND(id)((id)objc_getClass("NSColorSpace"), sel_registerName("sRGBColorSpace")));
    order(self, _cmd, how);
}

// phoneColor is a system colour's value on iOS where the Mac has its own, nil
// for the rest: light, dark, and dark on a raised surface such as a sheet.
static UIColor *phoneColor(NSString *name, BOOL inDark, BOOL raised) {
    static NSDictionary<NSString *, NSArray<NSNumber *> *> *all;
    all = all ?: @{
        @"labelColor": @[@0x000000FF, @0xFFFFFFFF], @"secondaryLabelColor": @[@0x3C3C4399, @0xEBEBF599],
        @"tertiaryLabelColor": @[@0x3C3C434C, @0xEBEBF54C], @"quaternaryLabelColor": @[@0x3C3C432D, @0xEBEBF528],
        @"placeholderTextColor": @[@0x3C3C434C, @0xEBEBF54C], @"separatorColor": @[@0x3C3C431F, @0x54545880],
        @"systemBackgroundColor": @[@0xFFFFFFFF, @0x000000FF, @0x1C1C1EFF], @"systemGroupedBackgroundColor": @[@0xF2F2F7FF, @0x000000FF, @0x1C1C1EFF],
        @"secondarySystemBackgroundColor": @[@0xF2F2F7FF, @0x1C1C1EFF, @0x2C2C2EFF], @"secondarySystemGroupedBackgroundColor": @[@0xFFFFFFFF, @0x1C1C1EFF, @0x2C2C2EFF],
        @"tertiarySystemBackgroundColor": @[@0xFFFFFFFF, @0x2C2C2EFF, @0x3A3A3CFF], @"tertiarySystemGroupedBackgroundColor": @[@0xF2F2F7FF, @0x2C2C2EFF, @0x3A3A3CFF],
        @"tableCellGroupedBackgroundColor": @[@0xFFFFFFFF, @0x1C1C1EFF, @0x2C2C2EFF], @"tableCellPlainBackgroundColor": @[@0xFFFFFFFF, @0x000000FF, @0x1C1C1EFF],
        @"systemGrayColor": @[@0x8E8E93FF, @0x8E8E93FF],
    };
    NSArray<NSNumber *> *c = all[name];
    if (!c) return nil;
    uint32_t v = c[!inDark ? 0 : raised ? c.count - 1 : 1].unsignedIntValue;
    return [UIColor colorWithRed:(v >> 24) / 255. green:(v >> 16 & 255) / 255. blue:(v >> 8 & 255) / 255. alpha:(v & 255) / 255.];
}

typedef struct CUIDesignColorTraits { long name, system, palette, scheme, contrast, styling, gamut; } Traits;
static id (*designColor)(id, SEL, Traits, id *);
// SwiftUI asks for Color.primary and its like by number.
static id phoneDesignColor(id self, SEL _cmd, Traits t, id *error) {
    NSString *name = @{@13: @"systemGrayColor", @15: @"labelColor", @16: @"secondaryLabelColor", @17: @"tertiaryLabelColor", @18: @"quaternaryLabelColor"}[@(t.name)];
    UIColor *c = t.contrast ? nil : phoneColor(name, t.scheme == 1, NO);
    if (!c) return designColor(self, _cmd, t, error);
    return ((id (*)(id, SEL, CGColorRef, int, long))objc_msgSend)([objc_getClass("CUIDesignColor") alloc], sel_registerName("initWithColor:blendMode:displayGamut:"), c.CGColor, 0, t.gamut);
}

// An app's own colours are of other classes than these.
static void phoneColors(void) {
    for (NSString *cls in @[@"UIDynamicSystemColor", @"UIDynamicCatalogSystemColor", @"UIMacSystemColor"]) {
        SEL sel = sel_registerName("_resolvedColorWithTraitCollection:");
        __block UIColor *(*original)(id, SEL, UITraitCollection *);
        original = (void *)replace(cls, cls.UTF8String, sel_getName(sel), "@@", imp_implementationWithBlock(^(id self, UITraitCollection *t) {
            NSString *name = t.accessibilityContrast == UIAccessibilityContrastHigh ? nil : SEND(id)(self, sel_registerName("_systemColorName"));
            return phoneColor(name, t.userInterfaceStyle == UIUserInterfaceStyleDark, t.userInterfaceLevel == UIUserInterfaceLevelElevated) ?: original(self, sel, t);
        }));
    }
    designColor = (void *)replace(@"swiftUIColors", "+CUIDesignLibrary", "colorWithTraits:error:", "@{CUIDesignColorTraits=qqqqqqq}^@", (IMP)phoneDesignColor);
}

static BOOL menusHooked;
static void (*presentEditMenu)(id, SEL, UIEditMenuConfiguration *);
static BOOL flag(id o, const char *name) { return [o respondsToSelector:sel_registerName(name)] && SEND(BOOL)(o, sel_registerName(name)); }
// On the Mac, UIKit only logs when an app presents an edit menu of its own.
// The menus of UIKit's own text views do go on, to the "menus" hook, and
// without that hook they would become a Mac popup.
static void editMenu(UIEditMenuInteraction *self, SEL _cmd, UIEditMenuConfiguration *c) {
    if (!flag(self, "_isTextEditMenuInteraction") && !flag(self, "_includeMenuControllerItems")) showEditMenu(self, c);
    else if (menusHooked) presentEditMenu(self, _cmd, c);
}

static const char *dataFolder;
// An app group's folder, kept with the app's own data: the system names the one
// in the user's home, which the sandbox closes. The app may pass any name, and
// may have put a link anywhere on the way.
static NSURL *groupFolder(id self, SEL _cmd, NSString *group) {
    NSCharacterSet *others = [NSCharacterSet characterSetWithCharactersInString:@"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789.-_"].invertedSet;
    if (!dataFolder || ![group hasPrefix:@"group."] || group.length < 7 || group.length > NAME_MAX || [group rangeOfCharacterFromSet:others].location != NSNotFound) return nil;
    NSArray<NSString *> *names = @[@"Library", @"Group Containers", group];
    int dir = open(dataFolder, O_RDONLY | O_DIRECTORY | O_CLOEXEC);
    for (NSString *name in names) {
        mkdirat(dir, name.UTF8String, 0700);
        int next = openat(dir, name.UTF8String, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
        close(dir);
        if ((dir = next) < 0) return nil;
    }
    // iOS makes these two as well.
    mkdirat(dir, "Library", 0700);
    mkdirat(dir, "Library/Caches", 0700);
    close(dir);
    return [NSURL fileURLWithPath:[@(dataFolder) stringByAppendingPathComponent:[names componentsJoinedByString:@"/"]] isDirectory:YES];
}

static void hideApp(void) {
    id app = SEND(id)((id)objc_getClass("NSApplication"), sel_registerName("sharedApplication"));
    if ([app respondsToSelector:sel_registerName("setActivationPolicy:")]) SEND(BOOL, long)(app, sel_registerName("setActivationPolicy:"), 2);
}

void installHooks(void) {
    skipped = [NSMutableArray new];
    setAlpha = (void *)replace(@"windowAlpha", "NSWindow", "setAlphaValue:", "vd", (IMP)stayClear);
    order = (void *)replace(@"windowOrder", "NSWindow", "_reallyDoOrderWindow:", "v@", (IMP)orderClear);
    replace(@"idiom", "UIDevice", "userInterfaceIdiom", "q", (IMP)phone);
    replace(@"sheets", "UIPresentationController", "_canPresentInSeparateScene", "B", (IMP)no);
    // An iPad app's window is drawn at 77 %, which rounds to a size of 403x875.
    replace(@"layoutScale", "+UINSSceneViewController", "defaultUIScaleFactorForIdiom", "d", (IMP)one);
    menusHooked = NULL != replace(@"menus", "_UIMenuBarController", "buildAndShowContextMenu:inView:locationInOwningView:context:didCloseBlock:", "v@@{CGPoint=dd}@@?", (IMP)showMenu);
    presentEditMenu = (void *)replace(@"editMenus", "UIEditMenuInteraction", "presentEditMenuWithConfiguration:", "v@", (IMP)editMenu);
    // Copied: the app may change its environment.
    const char *data = getenv("LOUPE_IOSAPP_DATA");
    dataFolder = data ? strdup(data) : NULL;
    // Without it the app would be given the folder in the user's home.
    if (!replace(@"appGroup", "NSFileManager", "containerURLForSecurityApplicationGroupIdentifier:", "@@", (IMP)groupFolder)) fail("app group");
    replace(@"safeArea", "UIWindowScene", "_safeAreaInsetsForInterfaceOrientation:statusBarHidden:statusBarAxis:", "{UIEdgeInsets=dddd}qBq", (IMP)phoneInsets);
    phoneColors();
    // Without these the app draws at the Mac display's scale.
    replace(@"screenScale", "UIScreen", "scale", "d", (IMP)three);
    replace(@"nativeScale", "UIScreen", "nativeScale", "d", (IMP)three);
    replace(@"displayBacking", "NSScreen", "backingScaleFactor", "d", (IMP)three);
    replace(@"windowBacking", "NSWindow", "backingScaleFactor", "d", (IMP)three);

    NSNotificationCenter *center = NSNotificationCenter.defaultCenter;
    [center addObserverForName:UISceneWillConnectNotification object:nil queue:nil usingBlock:^(NSNotification *n) {
        UIWindowScene *s = n.object;
        if (![s isKindOfClass:UIWindowScene.class]) return;
        s.sizeRestrictions.minimumSize = s.sizeRestrictions.maximumSize = CGSizeMake(kWidth, kHeight);
        s.titlebar.titleVisibility = UITitlebarTitleVisibilityHidden;
        s.titlebar.toolbar = nil;
        hideApp();
    }];
    [center addObserverForName:UIWindowDidBecomeVisibleNotification object:nil queue:nil usingBlock:^(NSNotification *n) { shape(n.object); }];
    [center addObserverForName:UIApplicationDidFinishLaunchingNotification object:nil queue:nil usingBlock:^(NSNotification *n) {
        hideApp();
        if (!UISwitch.appearance.onTintColor) UISwitch.appearance.onTintColor = UIColor.systemGreenColor;
    }];
}
