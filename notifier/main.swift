// fbloop-notifier posts native macOS notifications for fbloop.
//
// It runs from an app bundle so Notification Center attributes alerts to
// "fbloop" (not Script Editor) and can route clicks back here: clicking a
// notification opens the Slack thread, and the "Copy resume command" action
// puts the `crush --session ...` command on the clipboard. When a
// notification is clicked after this process has exited, macOS relaunches the
// app to deliver the click.
//
// Usage:
//   fbloop-notifier --title T --message M [--subtitle S] [--url URL] [--resume CMD] [--group ID]
//   fbloop-notifier --authorize
import AppKit
import UserNotifications

let categoryID = "fbloop.alert"
let copyActionID = "fbloop.copy-resume"

struct Options {
    var title = "fbloop"
    var subtitle = ""
    var message = ""
    var url = ""
    var resume = ""
    var group = ""
    var authorizeOnly = false
    var hasPost = false
}

func parseOptions() -> Options {
    var o = Options()
    var args = Array(CommandLine.arguments.dropFirst())
    while !args.isEmpty {
        let flag = args.removeFirst()
        if flag == "--authorize" {
            o.authorizeOnly = true
            continue
        }
        guard !args.isEmpty else { break }
        let value = args.removeFirst()
        switch flag {
        case "--title": o.title = value
        case "--subtitle": o.subtitle = value
        case "--message": o.message = value; o.hasPost = true
        case "--url": o.url = value
        case "--resume": o.resume = value
        case "--group": o.group = value
        default: break
        }
    }
    return o
}

final class Delegate: NSObject, NSApplicationDelegate, UNUserNotificationCenterDelegate {
    let options = parseOptions()
    let center = UNUserNotificationCenter.current()

    func applicationDidFinishLaunching(_ notification: Notification) {
        center.delegate = self
        let copy = UNNotificationAction(identifier: copyActionID, title: "Copy resume command", options: [])
        center.setNotificationCategories([
            UNNotificationCategory(identifier: categoryID, actions: [copy], intentIdentifiers: [], options: [])
        ])

        guard options.hasPost || options.authorizeOnly else {
            // Relaunched by macOS to deliver a click; the delegate callback
            // handles it. Exit if nothing arrives.
            exit(after: 5)
            return
        }

        center.requestAuthorization(options: [.alert, .sound]) { granted, error in
            if let error = error {
                FileHandle.standardError.write("authorization failed: \(error.localizedDescription)\n".data(using: .utf8)!)
                self.exit(code: 1)
                return
            }
            if !granted {
                FileHandle.standardError.write("notifications are not allowed for fbloop; enable them in System Settings > Notifications\n".data(using: .utf8)!)
                self.exit(code: 2)
                return
            }
            if self.options.authorizeOnly {
                print("Notifications allowed.")
                self.exit(code: 0)
                return
            }
            self.post()
        }
    }

    func post() {
        let content = UNMutableNotificationContent()
        content.title = options.title
        content.subtitle = options.subtitle
        content.body = options.message
        content.sound = .default
        content.categoryIdentifier = categoryID
        content.userInfo = ["url": options.url, "resume": options.resume]
        if !options.group.isEmpty {
            content.threadIdentifier = options.group
        }
        let request = UNNotificationRequest(identifier: UUID().uuidString, content: content, trigger: nil)
        center.add(request) { error in
            if let error = error {
                FileHandle.standardError.write("post failed: \(error.localizedDescription)\n".data(using: .utf8)!)
                self.exit(code: 1)
                return
            }
            self.exit(after: 1)
        }
    }

    func userNotificationCenter(_ center: UNUserNotificationCenter,
                                willPresent notification: UNNotification,
                                withCompletionHandler completionHandler: @escaping (UNNotificationPresentationOptions) -> Void) {
        completionHandler([.banner, .sound, .list])
    }

    func userNotificationCenter(_ center: UNUserNotificationCenter,
                                didReceive response: UNNotificationResponse,
                                withCompletionHandler completionHandler: @escaping () -> Void) {
        let info = response.notification.request.content.userInfo
        switch response.actionIdentifier {
        case copyActionID:
            if let resume = info["resume"] as? String, !resume.isEmpty {
                NSPasteboard.general.clearContents()
                NSPasteboard.general.setString(resume, forType: .string)
            }
        case UNNotificationDefaultActionIdentifier:
            if let raw = info["url"] as? String, let url = URL(string: raw), !raw.isEmpty {
                NSWorkspace.shared.open(url)
            }
        default:
            break
        }
        completionHandler()
        exit(after: 1)
    }

    func exit(after seconds: Double) {
        DispatchQueue.main.asyncAfter(deadline: .now() + seconds) { NSApp.terminate(nil) }
    }

    func exit(code: Int32) {
        DispatchQueue.main.async { Darwin.exit(code) }
    }
}

let app = NSApplication.shared
let delegate = Delegate()
app.delegate = delegate
app.setActivationPolicy(.accessory)
app.run()
