// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// 🎯T219.4 iOS simulated purchase sheet: a UIAlertController on the key
// window's top view controller. SDL runs the player's main loop on the UI
// thread and pumps the run loop in SDL_PumpEvents, so the alert's actions
// fire on the main thread during the loop.

#include "IapSheet.h"

#import <UIKit/UIKit.h>
#include <spdlog/spdlog.h>

#include <cstdlib>
#include <map>
#include <string>

namespace spyder::iapsheet {

namespace {

std::map<std::uint32_t, UIAlertController*> g_alerts;  // main thread only

UIViewController* topViewController() {
    UIWindow* key = nil;
    for (UIScene* scene in UIApplication.sharedApplication.connectedScenes) {
        if (![scene isKindOfClass:[UIWindowScene class]]) continue;
        for (UIWindow* w in ((UIWindowScene*)scene).windows) {
            if (w.isKeyWindow) { key = w; break; }
        }
        if (key) break;
    }
    UIViewController* vc = key.rootViewController;
    while (vc.presentedViewController) vc = vc.presentedViewController;
    return vc;
}

NSString* ns(const std::string& s) { return [NSString stringWithUTF8String:s.c_str()]; }

} // namespace

bool available() {
    const char* off = std::getenv("SPYDER_PLAYER_NO_IAP");
    return !(off && *off && std::string(off) != "0");
}

void show(const Listing& l, Done done) {
    UIViewController* host = topViewController();
    if (!host) {
        SPDLOG_WARN("IapSheet: no view controller to present the purchase sheet");
        done(l.requestId, Choice::Failed, "the player could not show a purchase sheet");
        return;
    }
    const std::uint32_t req = l.requestId;
    UIAlertController* alert =
        [UIAlertController alertControllerWithTitle:ns(sheetTitle())
                                            message:ns(sheetMessage(l))
                                     preferredStyle:UIAlertControllerStyleAlert];
    auto answer = [req, done](Choice c) {
        if (g_alerts.erase(req) == 0) return;  // dismissed first
        done(req, c, {});
    };
    [alert addAction:[UIAlertAction actionWithTitle:@"Cancel"
                                              style:UIAlertActionStyleCancel
                                            handler:^(UIAlertAction*) { answer(Choice::Cancel); }]];
    [alert addAction:[UIAlertAction actionWithTitle:ns("Buy " + l.price)
                                              style:UIAlertActionStyleDefault
                                            handler:^(UIAlertAction*) { answer(Choice::Buy); }]];
    g_alerts[req] = alert;
    [host presentViewController:alert animated:YES completion:nil];
}

void dismiss(std::uint32_t requestId) {
    auto it = g_alerts.find(requestId);
    if (it == g_alerts.end()) return;
    UIAlertController* alert = it->second;
    g_alerts.erase(it);
    [alert dismissViewControllerAnimated:YES completion:nil];
}

} // namespace spyder::iapsheet
