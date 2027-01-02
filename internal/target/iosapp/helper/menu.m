// UIKit on the Mac shows Picker, Menu and context menus as Mac popups, in
// windows of their own that a screenshot of the app cannot hold. This shows
// the same UIMenu inside the app's window instead. It lists the items the way a
// phone does; it is not a copy of the iOS menu's look or motion.
#import "iosapp.h"

@interface LoupeMenu : UIControl
@end

// number reads a property that only some kinds of menu element have.
static NSInteger number(UIMenuElement *e, NSString *key) {
    return [e respondsToSelector:NSSelectorFromString(key)] ? [[e valueForKey:key] integerValue] : 0;
}

@implementation LoupeMenu {
    UIStackView *_rows;
    UIVisualEffectView *_panel;
    CGRect _anchor;
    id _sender;
    void (^_closed)(void);
}

- (instancetype)initIn:(UIWindow *)window sender:(UIView *)sender anchor:(CGRect)anchor closed:(void (^)(void))closed {
    if (!(self = [super initWithFrame:window.bounds])) return nil;
    _sender = sender;
    _anchor = [sender convertRect:anchor toView:window];
    _closed = [closed copy];
    self.accessibilityViewIsModal = YES;
    [self addTarget:self action:@selector(close) forControlEvents:UIControlEventTouchUpInside];
    _panel = [[UIVisualEffectView alloc] initWithEffect:[UIBlurEffect effectWithStyle:UIBlurEffectStyleSystemThickMaterial]];
    _panel.layer.cornerRadius = 24;
    _panel.clipsToBounds = YES;
    _rows = [UIStackView new];
    _rows.axis = UILayoutConstraintAxisVertical;
    [_panel.contentView addSubview:_rows];
    [self addSubview:_panel];
    [window addSubview:self];
    return self;
}

- (void)close {
    [self removeFromSuperview];
    if (_closed) _closed();
    _closed = nil;
}

- (void)add:(NSArray<UIMenuElement *> *)elements {
    for (UIMenuElement *e in elements) {
        UIMenu *sub = [e isKindOfClass:UIMenu.class] ? (UIMenu *)e : nil;
        if (sub.options & UIMenuOptionsDisplayInline) {
            [self add:sub.children];
            continue;
        }
        UIMenuElementAttributes attributes = sub ? 0 : number(e, @"attributes");
        if (attributes & UIMenuElementAttributesHidden) continue;
        BOOL on = !sub && number(e, @"state") == UIMenuElementStateOn;
        UIButtonConfiguration *look = UIButtonConfiguration.plainButtonConfiguration;
        look.title = e.title;
        look.subtitle = e.subtitle;
        look.image = on ? [UIImage systemImageNamed:@"checkmark"] : e.image;
        look.imagePadding = 12;
        look.contentInsets = NSDirectionalEdgeInsetsMake(11, 20, 11, 20);
        look.baseForegroundColor = attributes & UIMenuElementAttributesDestructive ? UIColor.systemRedColor : UIColor.labelColor;
        __weak LoupeMenu *weak = self;
        UIButton *row = [UIButton buttonWithConfiguration:look primaryAction:[UIAction actionWithHandler:^(UIAction *a) {
            LoupeMenu *menu = weak;
            if (!menu) return;
            if (sub) return [menu show:sub];
            [menu close];
            SEL perform = sel_registerName("performWithSender:target:");
            if ([e respondsToSelector:perform]) SEND(void, id, id)(e, perform, menu->_sender, nil);
        }]];
        row.enabled = !(attributes & UIMenuElementAttributesDisabled);
        if (on) row.accessibilityTraits |= UIAccessibilityTraitSelected;
        row.contentHorizontalAlignment = UIControlContentHorizontalAlignmentLeading;
        row.accessibilityLabel = e.title;
        row.accessibilityIdentifier = e.accessibilityIdentifier;
        [_rows addArrangedSubview:row];
    }
}

- (void)show:(UIMenu *)menu {
    for (UIView *v in _rows.arrangedSubviews) [v removeFromSuperview];
    [self add:menu.children];
    CGSize size = [_rows systemLayoutSizeFittingSize:UILayoutFittingCompressedSize];
    size.width = MIN(MAX(size.width, 250), kWidth - 32);
    size.height = MIN(size.height, kHeight - kSafeTop - kSafeBottom);
    CGFloat y = CGRectGetMaxY(_anchor) + 8;
    if (y + size.height > kHeight - kSafeBottom) y = MAX(CGRectGetMinY(_anchor) - 8 - size.height, kSafeTop);
    CGFloat x = MIN(MAX(CGRectGetMidX(_anchor) - size.width / 2, 16), kWidth - 16 - size.width);
    _panel.frame = CGRectMake(x, y, size.width, size.height);
    _rows.frame = _panel.bounds;
    [_rows layoutIfNeeded]; // the element tree may be read before the next frame
}

@end

void showMenu(id self, SEL _cmd, UIMenu *menu, UIView *view, CGPoint at, id context, void (^closed)(void)) {
    UIWindow *window = view.window ?: mainWindow();
    [[[LoupeMenu alloc] initIn:window sender:view anchor:view.bounds closed:closed] show:menu];
}

// showEditMenu asks the app for its menu as UIKit would, and shows it at the
// rectangle the app names. It suggests no actions: UIKit's are Copy, Cut and
// Paste, and choosing which to offer means asking the clipboard.
void showEditMenu(UIEditMenuInteraction *interaction, UIEditMenuConfiguration *c) {
    static __weak LoupeMenu *shown;
    UIView *view = interaction.view;
    id<UIEditMenuInteractionDelegate> app = interaction.delegate;
    if (!view.window || ![app respondsToSelector:@selector(editMenuInteraction:menuForConfiguration:suggestedActions:)]) return;
    UIMenu *menu = [app editMenuInteraction:interaction menuForConfiguration:c suggestedActions:@[]];
    if (!menu.children.count) return;
    CGRect at = CGRectNull;
    if ([app respondsToSelector:@selector(editMenuInteraction:targetRectForConfiguration:)]) at = [app editMenuInteraction:interaction targetRectForConfiguration:c];
    if (CGRectIsNull(at)) at = (CGRect){c.sourcePoint, CGSizeZero};
    [shown close]; // an app may present again on every step of one long press
    LoupeMenu *next = [[LoupeMenu alloc] initIn:view.window sender:view anchor:at closed:nil];
    [next show:menu];
    shown = next;
}
