// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Glass effects on iOS / iPadOS players (🎯T219.2 / 🎯T219.5):
// UIFeedbackGenerator haptics, UIActivityViewController share sheet and
// SKStoreReviewController, all on the main queue. iPads have no Taptic
// Engine, so the generators run but nothing is felt there.

#include <player/GlassEffects.h>
#include <wire/Protocol.h>

#import <StoreKit/StoreKit.h>
#import <UIKit/UIKit.h>

#include <spdlog/spdlog.h>

#if __has_feature(objc_arc)
#define SPYDER_FX_AUTORELEASE(x) (x)
#else
#define SPYDER_FX_AUTORELEASE(x) [(x) autorelease]
#endif

namespace spyder::glassfx::platform {

namespace {

UIWindowScene* activeScene() {
    for (UIScene* scene in [UIApplication sharedApplication].connectedScenes) {
        if ([scene isKindOfClass:[UIWindowScene class]] &&
            scene.activationState == UISceneActivationStateForegroundActive)
            return (UIWindowScene*)scene;
    }
    for (UIScene* scene in [UIApplication sharedApplication].connectedScenes) {
        if ([scene isKindOfClass:[UIWindowScene class]]) return (UIWindowScene*)scene;
    }
    return nil;
}

UIViewController* topViewController() {
    UIWindowScene* scene = activeScene();
    if (!scene) return nil;
    UIWindow* window = nil;
    for (UIWindow* w in scene.windows) {
        if (w.isKeyWindow) { window = w; break; }
    }
    if (!window) window = scene.windows.firstObject;
    UIViewController* vc = window.rootViewController;
    while (vc.presentedViewController) vc = vc.presentedViewController;
    return vc;
}

} // namespace

std::string haptic(std::uint8_t style) {
    const char* how = "UISelectionFeedbackGenerator";
    switch (style) {
    case wire::kGlassHapticImpactLight:
    case wire::kGlassHapticImpactMedium:
    case wire::kGlassHapticImpactHeavy:
    case wire::kGlassHapticImpactSoft:
    case wire::kGlassHapticImpactRigid:
        how = "UIImpactFeedbackGenerator";
        break;
    case wire::kGlassHapticNotifySuccess:
    case wire::kGlassHapticNotifyWarning:
    case wire::kGlassHapticNotifyError:
        how = "UINotificationFeedbackGenerator";
        break;
    default:
        break;
    }
    dispatch_async(dispatch_get_main_queue(), ^{
        switch (style) {
        case wire::kGlassHapticImpactLight:
        case wire::kGlassHapticImpactMedium:
        case wire::kGlassHapticImpactHeavy:
        case wire::kGlassHapticImpactSoft:
        case wire::kGlassHapticImpactRigid: {
            UIImpactFeedbackStyle s = UIImpactFeedbackStyleMedium;
            if (style == wire::kGlassHapticImpactLight) s = UIImpactFeedbackStyleLight;
            if (style == wire::kGlassHapticImpactHeavy) s = UIImpactFeedbackStyleHeavy;
            if (style == wire::kGlassHapticImpactSoft) s = UIImpactFeedbackStyleSoft;
            if (style == wire::kGlassHapticImpactRigid) s = UIImpactFeedbackStyleRigid;
            UIImpactFeedbackGenerator* g = SPYDER_FX_AUTORELEASE(
                [[UIImpactFeedbackGenerator alloc] initWithStyle:s]);
            [g impactOccurred];
            break;
        }
        case wire::kGlassHapticNotifySuccess:
        case wire::kGlassHapticNotifyWarning:
        case wire::kGlassHapticNotifyError: {
            UINotificationFeedbackType t = UINotificationFeedbackTypeSuccess;
            if (style == wire::kGlassHapticNotifyWarning) t = UINotificationFeedbackTypeWarning;
            if (style == wire::kGlassHapticNotifyError) t = UINotificationFeedbackTypeError;
            UINotificationFeedbackGenerator* g = SPYDER_FX_AUTORELEASE(
                [[UINotificationFeedbackGenerator alloc] init]);
            [g notificationOccurred:t];
            break;
        }
        default: {
            UISelectionFeedbackGenerator* g = SPYDER_FX_AUTORELEASE(
                [[UISelectionFeedbackGenerator alloc] init]);
            [g selectionChanged];
            break;
        }
        }
    });
    const bool pad = [UIDevice currentDevice].userInterfaceIdiom == UIUserInterfaceIdiomPad;
    return std::string(how) + (pad ? " (iPad: no Taptic Engine, nothing felt)" : "");
}

bool share(const std::string& text, const std::string& url) {
    NSMutableArray* items = [NSMutableArray array];
    if (!text.empty()) [items addObject:[NSString stringWithUTF8String:text.c_str()]];
    if (!url.empty()) {
        NSURL* u = [NSURL URLWithString:[NSString stringWithUTF8String:url.c_str()]];
        if (u) [items addObject:u];
    }
    if (items.count == 0) return false;
    NSArray* captured = [NSArray arrayWithArray:items];
    dispatch_async(dispatch_get_main_queue(), ^{
        UIViewController* top = topViewController();
        if (!top) {
            SPDLOG_WARN("GlassEffects: share — no view controller to present from");
            return;
        }
        UIActivityViewController* sheet = SPYDER_FX_AUTORELEASE(
            [[UIActivityViewController alloc] initWithActivityItems:captured
                                              applicationActivities:nil]);
        // iPad presents the sheet as a popover, which needs an anchor.
        if (sheet.popoverPresentationController) {
            UIView* v = top.view;
            sheet.popoverPresentationController.sourceView = v;
            sheet.popoverPresentationController.sourceRect =
                CGRectMake(CGRectGetMidX(v.bounds), CGRectGetMidY(v.bounds), 1, 1);
            sheet.popoverPresentationController.permittedArrowDirections = 0;
        }
        [top presentViewController:sheet animated:YES completion:nil];
    });
    return true;
}

bool reviewPrompt() {
    dispatch_async(dispatch_get_main_queue(), ^{
        if (UIWindowScene* scene = activeScene()) {
            [SKStoreReviewController requestReviewInScene:scene];
        } else {
            SPDLOG_WARN("GlassEffects: review prompt — no window scene");
        }
    });
    return true;
}

bool clipboardSet(const std::string& text) {
    NSString* str = [NSString stringWithUTF8String:text.c_str()];
    if (!str) return false;
    // Local-only: Universal Clipboard would otherwise hand the glass's
    // clipboard to the Mac streaming the game, the host this effect exists
    // to keep out of it. The SDL main thread is the UIKit main thread.
    [[UIPasteboard generalPasteboard] setItems:@[ @{ @"public.utf8-plain-text" : str } ]
                                       options:@{ UIPasteboardOptionLocalOnly : @YES }];
    return true;
}

} // namespace spyder::glassfx::platform
