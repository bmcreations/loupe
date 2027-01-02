// loupe-iosapp.dylib: inserted into a retagged iOS app so it runs on the Mac
// as a hidden phone-sized window that Loupe can read and drive. Loupe compiles
// it on the Mac it runs on; see ../helper.go.
#import <UIKit/UIKit.h>
#import <objc/message.h>
#import <objc/runtime.h>

#define SEND(R, ...) ((R(*)(id, SEL, ##__VA_ARGS__))objc_msgSend)

static const CGFloat kWidth = 402, kHeight = 874, kSafeTop = 62, kSafeBottom = 34;
// Device pixels per point: every coordinate in the API is in device pixels.
static const CGFloat kScale = 3;

// isolate.c. Ends the process if the sandbox does not hold.
#ifdef __cplusplus
extern "C" {
#endif
void isolate(void);
#ifdef __cplusplus
}
#endif

// hooks.m
void installHooks(void);
void setAppearance(BOOL dark);
NSArray<NSString *> *skippedHooks(void);
UIWindow *mainWindow(void);
NSArray<UIWindow *> *appWindows(void); // back to front

// menu.m
void showMenu(id self, SEL _cmd, UIMenu *menu, UIView *view, CGPoint at, id context, void (^closed)(void));
void showEditMenu(UIEditMenuInteraction *interaction, UIEditMenuConfiguration *c);

// input.m, all on the main thread. Points, not pixels.
void tapAt(CGPoint p, void (^done)(void));
void swipe(CGPoint from, CGPoint to, double seconds, void (^done)(void));
void viewerTouch(NSString *phase, CGPoint p);
NSString *enterText(NSString *text);
NSString *pressKey(NSString *name);
NSArray<NSDictionary *> *accessibilityTree(void);

// capture.m
NSData *screenshotPNG(void);
void serveStream(int fd, FILE *in, int kbps);
void wakeStream(void);
void setStreamScale(double scale);
void setStreamMaxFPS(double fps);
NSDictionary *streamStats(void);
BOOL sendAll(int fd, const void *bytes, size_t n);

// control.m
void startControl(const char *sock, const char *token);
