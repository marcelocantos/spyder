// iOS spyder player entry point.
// Discovers the stream relay, then runs the shared player core.
//
// Address resolution order (no QR / camera discovery):
//   1. argv: -stream_addr host:port / -server_name name
//   2. Documents/stream_addr (+ Documents/server_name) — written by spyder
//      via house_arrest before launch (reliable on physical devices)
//   3. NSUserDefaults (simctl mirrors -stream_addr there)
//   4. STREAM_ADDR / SERVER_NAME env
//   5. Simulator only: localhost:3030
// Physical device with no address exits non-zero (use spyder launch_player
// or deploy/launch with STREAM_ADDR injected).
//
// Example (simulator):  xcrun simctl launch <udid> com.spyder.player -stream_addr 192.168.1.217:3030
// Example (device):     spyder launch-player Jevons [--server tiltbuggy]
//
// Pigeon (🎯T93.3): -pigeon_token <token> [-pigeon_auto_confirm 1] pairs with a
// spyder daemon; afterwards a launch with no -stream_addr reconnects with the
// stored binding (Keychain) and shows the daemon's catalogue. -server_name
// preselects a catalogue entry; -pigeon_relay host:port overrides the relay;
// -pigeon_lan 0 keeps the session on the relay (no LAN upgrade).

#include <TargetConditionals.h>
#include "player_core.h"
#include <player/UdpTcpTunnel.h>
#include <SDL3/SDL_main.h>
#include <spdlog/spdlog.h>
#include <spdlog/sinks/base_sink.h>

#import <Foundation/Foundation.h>

#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <mutex>
#include <os/log.h>
#include <string>
#include <condition_variable>
#include <deque>
#include <thread>

// Logging sinks for physical-device diagnosis:
//   1. os_log (subsystem com.spyder.player, public) → unified log (spyder log)
//   2. Documents/player.log — durable, pullable via house_arrest/AFC
//   3. HTTP PUT to host:9999 — optional host-side capture (needs ATS)
static std::string g_logHost = "192.168.1.217";
static std::mutex g_fileLogMu;
static std::string g_fileLogPath;
static FILE* g_fileLog = nullptr;  // opened once; per-line fopen caused hitches

static void appendFileLog(const std::string& line) {
    std::lock_guard<std::mutex> lk(g_fileLogMu);
    if (!g_fileLog) {
        if (g_fileLogPath.empty()) return;
        g_fileLog = std::fopen(g_fileLogPath.c_str(), "a");
        if (!g_fileLog) return;
    }
    std::fwrite(line.data(), 1, line.size(), g_fileLog);
    if (line.empty() || line.back() != '\n') std::fputc('\n', g_fileLog);
    std::fflush(g_fileLog);
}

// One background worker drains queued lines to the host HTTP capture.
// The old sink spawned a THREAD PER LOG LINE and did per-line fopen/fclose
// on the render thread — a visible ~1 Hz frame hitch (PlayerFPS + SP2S
// lines log once per second).
static std::mutex g_httpMu;
static std::condition_variable g_httpCv;
static std::deque<std::string> g_httpQueue;
static std::once_flag g_httpOnce;

static void enqueueHttpLog(std::string body) {
    if (g_logHost.empty() || g_logHost == "usbmux" || g_logHost == "listen") return;
    std::call_once(g_httpOnce, [] {
        std::thread([] {
            for (;;) {
                std::string line;
                {
                    std::unique_lock<std::mutex> lk(g_httpMu);
                    g_httpCv.wait(lk, [] { return !g_httpQueue.empty(); });
                    line = std::move(g_httpQueue.front());
                    g_httpQueue.pop_front();
                }
                @autoreleasepool {
                    std::string urlCpp = "http://" + g_logHost + ":9999/log";
                    NSString* urlStr = [NSString stringWithUTF8String:urlCpp.c_str()];
                    NSURL* url = [NSURL URLWithString:urlStr];
                    NSMutableURLRequest* req = [NSMutableURLRequest requestWithURL:url];
                    req.HTTPMethod = @"PUT";
                    req.HTTPBody = [NSData dataWithBytes:line.c_str() length:line.size()];
                    req.timeoutInterval = 0.5;
                    [[NSURLSession.sharedSession dataTaskWithRequest:req
                        completionHandler:^(NSData*, NSURLResponse*, NSError*) {
                        }] resume];
                }
            }
        }).detach();
    });
    {
        std::lock_guard<std::mutex> lk(g_httpMu);
        if (g_httpQueue.size() > 256) g_httpQueue.pop_front(); // bounded
        g_httpQueue.push_back(std::move(body));
    }
    g_httpCv.notify_one();
}

template<typename Mutex>
class multi_sink : public spdlog::sinks::base_sink<Mutex> {
protected:
    void sink_it_(const spdlog::details::log_msg& msg) override {
        spdlog::memory_buf_t formatted;
        spdlog::sinks::base_sink<Mutex>::formatter_->format(msg, formatted);
        std::string body = fmt::to_string(formatted);

        // Mirror to Apple unified logging as public text, so spyder log (the
        // os_trace relay) and Console show the line itself. NSLog's "%s" can
        // reach a relay redacted as <private>.
        static os_log_t log = os_log_create("com.spyder.player", "player");
        os_log_type_t type = OS_LOG_TYPE_DEFAULT;
        switch (msg.level) {
        case spdlog::level::trace:
        case spdlog::level::debug: type = OS_LOG_TYPE_DEBUG; break;
        case spdlog::level::warn:
        case spdlog::level::err: type = OS_LOG_TYPE_ERROR; break;
        case spdlog::level::critical: type = OS_LOG_TYPE_FAULT; break;
        default: break;
        }
        os_log_with_type(log, type, "%{public}s", body.c_str());
        appendFileLog(body);
        // Best-effort host HTTP via the single queued worker (never blocks
        // or allocates a thread on the logging thread).
        enqueueHttpLog(std::move(body));
    }
    void flush_() override {}
};

// Default matches spyder's loopback stream relay (spyder serve).
static constexpr uint16_t kDefaultPort = 3030;

int main(int argc, char* argv[]) {
    // Prefer Documents/player.log as soon as the sandbox is up.
    @autoreleasepool {
        NSArray* paths = NSSearchPathForDirectoriesInDomains(
            NSDocumentDirectory, NSUserDomainMask, YES);
        NSString* docs = paths.firstObject;
        if (docs) {
            g_fileLogPath = std::string(docs.UTF8String) + "/player.log";
            // Truncate each launch so the file reflects this run.
            FILE* f = std::fopen(g_fileLogPath.c_str(), "w");
            if (f) std::fclose(f);
        }
    }

    auto sink = std::make_shared<multi_sink<std::mutex>>();
    auto logger = std::make_shared<spdlog::logger>("player", sink);
    logger->set_level(spdlog::level::info);
    logger->flush_on(spdlog::level::info);
    spdlog::set_default_logger(logger);

    SPDLOG_INFO("spyder player (iOS) starting...");

    // spyder writes SPYDER_* launch settings (touch_probe, parity_seq: ge
    // 🎯T128.11 / 🎯T204.8) to Documents/spyder_env as KEY=VALUE lines,
    // because CoreDevice drops env for sandboxed apps on physical devices.
    // Read once, then removed, so a later plain launch does not inherit them.
    @autoreleasepool {
        NSString* docs = NSSearchPathForDirectoriesInDomains(
            NSDocumentDirectory, NSUserDomainMask, YES).firstObject;
        NSString* envPath = [docs stringByAppendingPathComponent:@"spyder_env"];
        NSString* text = envPath ? [NSString stringWithContentsOfFile:envPath
                                                             encoding:NSUTF8StringEncoding
                                                                error:nil]
                                 : nil;
        for (NSString* line in [text componentsSeparatedByString:@"\n"]) {
            const NSRange eq = [line rangeOfString:@"="];
            if (eq.location == NSNotFound) continue;
            NSString* key = [line substringToIndex:eq.location];
            NSString* val = [line substringFromIndex:eq.location + 1];
            if (![key hasPrefix:@"SPYDER_"]) continue;
            setenv(key.UTF8String, val.UTF8String, 1);
            SPDLOG_INFO("spyder_env: {}={}", key.UTF8String, val.UTF8String);
        }
        if (text) [[NSFileManager defaultManager] removeItemAtPath:envPath error:nil];
    }

    std::string host;
    uint16_t port = kDefaultPort;
    std::string serverName = "tiltbuggy";
    bool serverNameGiven = false;
    PigeonOptions pigeon;
    int usbTunnelTcpPort = 0;
    auto truthy = [](const std::string& v) {
        return v == "1" || v == "true" || v == "yes" || v == "YES";
    };

    // Helper: parse "host:port" or "host" into host/port.
    auto parseAddr = [&](const std::string& s) {
        host = s;
        if (auto colon = s.rfind(':'); colon != std::string::npos) {
            host = s.substr(0, colon);
            port = static_cast<uint16_t>(std::stoi(s.substr(colon + 1)));
        }
    };

    // Priority 1: argv (appservice / simctl launch args).
    // Physical-device env injection is unreliable for sandboxed UI apps;
    // spyder also passes -stream_addr as a process argument.
    for (int i = 1; i < argc; i++) {
        const char* a = argv[i];
        if (!a) continue;
        if ((std::strcmp(a, "-stream_addr") == 0 || std::strcmp(a, "--stream_addr") == 0)
            && i + 1 < argc) {
            parseAddr(argv[++i]);
            SPDLOG_INFO("stream_addr argv: {}:{}", host, port);
        } else if ((std::strcmp(a, "-server_name") == 0 || std::strcmp(a, "--server_name") == 0)
                   && i + 1 < argc) {
            serverName = argv[++i];
            serverNameGiven = true;
        } else if (std::strcmp(a, "-pigeon_token") == 0 && i + 1 < argc) {
            pigeon.token = argv[++i];
        } else if (std::strcmp(a, "-pigeon_auto_confirm") == 0 && i + 1 < argc) {
            pigeon.autoConfirm = truthy(argv[++i]);
        } else if (std::strcmp(a, "-pigeon_relay") == 0 && i + 1 < argc) {
            pigeon.relayOverride = argv[++i];
        } else if (std::strcmp(a, "-pigeon_insecure") == 0 && i + 1 < argc) {
            pigeon.insecureSkipVerify = truthy(argv[++i]);
        } else if (std::strcmp(a, "-pigeon_forget") == 0 && i + 1 < argc) {
            pigeon.forget = truthy(argv[++i]);
        } else if (std::strcmp(a, "-pigeon_usb_tunnel") == 0 && i + 1 < argc) {
            usbTunnelTcpPort = std::atoi(argv[++i]);
        } else if (std::strcmp(a, "-pigeon_lan") == 0 && i + 1 < argc) {
            pigeon.lan = truthy(argv[++i]);
        }
    }
    const bool argvAddr = !host.empty();
    // spyder launch_app passes `env` as the process environment.
    auto envOr = [](const char* upper, const char* lower) -> std::string {
        if (const char* v = std::getenv(upper); v && v[0]) return v;
        if (const char* v = std::getenv(lower); v && v[0]) return v;
        return {};
    };
    if (pigeon.token.empty()) pigeon.token = envOr("PIGEON_TOKEN", "pigeon_token");
    if (std::string v = envOr("PIGEON_AUTO_CONFIRM", "pigeon_auto_confirm"); !v.empty())
        pigeon.autoConfirm = truthy(v);
    if (std::string v = envOr("PIGEON_INSECURE", "pigeon_insecure"); !v.empty())
        pigeon.insecureSkipVerify = truthy(v);
    if (std::string v = envOr("PIGEON_RELAY", "pigeon_relay"); !v.empty()) pigeon.relayOverride = v;
    if (std::string v = envOr("PIGEON_USB_TUNNEL", "pigeon_usb_tunnel"); !v.empty())
        usbTunnelTcpPort = std::atoi(v.c_str());
    if (std::string v = envOr("PIGEON_LAN", "pigeon_lan"); !v.empty()) pigeon.lan = truthy(v);
    // Lab devices whose network path is unusable: tunnel pigeon's UDP over a
    // TCP port the host reaches through usbmux (`ios forward`). The relay
    // override must then name a loopback port, which the tunnel serves.
    if (usbTunnelTcpPort > 0) {
        const auto colon = pigeon.relayOverride.rfind(':');
        const int udpPort = colon == std::string::npos
            ? 0 : std::atoi(pigeon.relayOverride.c_str() + colon + 1);
        if (udpPort > 0) {
            spyder::startUdpTcpTunnel(static_cast<uint16_t>(usbTunnelTcpPort),
                                      static_cast<uint16_t>(udpPort));
        } else {
            SPDLOG_WARN("pigeon usb tunnel needs -pigeon_relay 127.0.0.1:<port>");
        }
    }
    if (std::string v = envOr("SERVER_NAME", "server_name"); !v.empty() && !serverNameGiven) {
        serverName = v;
        serverNameGiven = true;
    }

    // 🎯T93.3 pigeon. A pairing token can also arrive as Documents/pigeon_token
    // (spyder writes it over house_arrest, like stream_addr) or in
    // NSUserDefaults (simctl launch args); it is single use, so the file is
    // removed once read. A token, or a stored binding with no stream_addr on
    // this launch's argv, selects pigeon; otherwise the WebSocket path below.
    @autoreleasepool {
        NSArray* paths = NSSearchPathForDirectoriesInDomains(
            NSDocumentDirectory, NSUserDomainMask, YES);
        NSString* docs = paths.firstObject;
        NSUserDefaults* defs = [NSUserDefaults standardUserDefaults];
        auto readDoc = [&](NSString* name) -> std::string {
            if (!docs) return {};
            NSString* path = [docs stringByAppendingPathComponent:name];
            NSString* v = [NSString stringWithContentsOfFile:path
                                                    encoding:NSUTF8StringEncoding
                                                       error:nil];
            if (!v) return {};
            [[NSFileManager defaultManager] removeItemAtPath:path error:nil];
            v = [v stringByTrimmingCharactersInSet:
                       [NSCharacterSet whitespaceAndNewlineCharacterSet]];
            return std::string(v.UTF8String);
        };
        if (pigeon.token.empty()) pigeon.token = readDoc(@"pigeon_token");
        if (std::string v = readDoc(@"pigeon_auto_confirm"); !v.empty()) pigeon.autoConfirm = truthy(v);
        if (std::string v = readDoc(@"pigeon_server_name"); !v.empty()) {
            serverName = v;
            serverNameGiven = true;
        }
        if (pigeon.token.empty()) {
            if (NSString* t = [defs stringForKey:@"pigeon_token"]; t.length > 0) {
                pigeon.token = std::string(t.UTF8String);
                [defs removeObjectForKey:@"pigeon_token"];
            }
        }
        if (NSString* v = [defs stringForKey:@"pigeon_auto_confirm"]; v.length > 0)
            pigeon.autoConfirm = truthy(std::string(v.UTF8String));
    }
    if (!pigeon.token.empty() || (!argvAddr && !pigeon.forget && pigeonBound())) {
        if (serverNameGiven) pigeon.serverName = serverName;
        SPDLOG_INFO("pigeon mode (token={}, auto_confirm={}, preselect='{}')",
                    pigeon.token.empty() ? "no" : "yes", pigeon.autoConfirm, pigeon.serverName);
        return playerPigeon(pigeon);
    }

    // Priority 2: Documents files written by spyder (house_arrest/AFC).
    // This is the reliable path on physical devices when CoreDevice drops
    // argv/env for sandboxed UI apps.
    if (host.empty()) {
        @autoreleasepool {
            NSArray* paths = NSSearchPathForDirectoriesInDomains(
                NSDocumentDirectory, NSUserDomainMask, YES);
            NSString* docs = paths.firstObject;
            if (docs) {
                NSString* addrPath =
                    [docs stringByAppendingPathComponent:@"stream_addr"];
                NSError* err = nil;
                NSString* addr = [NSString stringWithContentsOfFile:addrPath
                                                          encoding:NSUTF8StringEncoding
                                                             error:&err];
                if (addr) {
                    NSString* trimmed =
                        [addr stringByTrimmingCharactersInSet:
                                  [NSCharacterSet whitespaceAndNewlineCharacterSet]];
                    if (trimmed.length > 0) {
                        parseAddr(std::string(trimmed.UTF8String));
                        SPDLOG_INFO("stream_addr Documents: {}:{}", host, port);
                    }
                }
                NSString* namePath =
                    [docs stringByAppendingPathComponent:@"server_name"];
                NSString* name = [NSString stringWithContentsOfFile:namePath
                                                          encoding:NSUTF8StringEncoding
                                                             error:nil];
                if (name) {
                    NSString* trimmed =
                        [name stringByTrimmingCharactersInSet:
                                  [NSCharacterSet whitespaceAndNewlineCharacterSet]];
                    if (trimmed.length > 0) {
                        serverName = std::string(trimmed.UTF8String);
                        SPDLOG_INFO("server_name Documents: {}", serverName);
                    }
                }
            }
        }
    }

    // Priority 3: NSUserDefaults (simctl stores -stream_addr there).
    if (host.empty()) {
        @autoreleasepool {
            NSUserDefaults* defs = [NSUserDefaults standardUserDefaults];
            NSString* addr = [defs stringForKey:@"stream_addr"];
            if (addr && addr.length > 0) {
                parseAddr(std::string(addr.UTF8String));
                SPDLOG_INFO("stream_addr UserDefaults: {}:{}", host, port);
                [defs removeObjectForKey:@"stream_addr"];
            }
            NSString* name = [defs stringForKey:@"server_name"];
            if (name && name.length > 0) {
                serverName = std::string(name.UTF8String);
                [defs removeObjectForKey:@"server_name"];
            }
        }
    }

    // Priority 4: STREAM_ADDR / SERVER_NAME env (works when the host injects it).
    if (host.empty()) {
        if (const char* addr = std::getenv("STREAM_ADDR")) {
            parseAddr(std::string(addr));
            SPDLOG_INFO("STREAM_ADDR env: {}:{}", host, port);
        }
    }
    if (const char* n = std::getenv("SERVER_NAME")) {
        if (n[0]) serverName = n;
    }

    // Priority 5: simulator loopback only. Physical device requires inject.
    if (host.empty()) {
#if TARGET_OS_SIMULATOR
        SPDLOG_INFO("Simulator: using localhost:{}", kDefaultPort);
        host = "localhost";
        port = kDefaultPort;
#else
        SPDLOG_ERROR(
            "No stream_addr (argv / Documents / UserDefaults / STREAM_ADDR). "
            "Launch via spyder launch_player or deploy with STREAM_ADDR injected. "
            "QR discovery has been removed.");
        return 2;
#endif
    }

    g_logHost = host;
    SPDLOG_INFO("server name: {}", serverName);

    return playerCore(host, port, serverName);
}
