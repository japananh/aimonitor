// AIMonitorApp is the @main entry point. It bootstraps an
// NSApplication, installs an NSStatusItem in the menu bar, and shows a
// SwiftUI panel under the icon when clicked.
//
// Why a borderless NSPanel rather than NSPopover: NSPopover always draws
// an anchoring arrow (caret) pointing at the status item, with no public
// way to hide it. A borderless, key-capable NSPanel gives the same
// dropdown without the arrow — we position it under the icon ourselves
// and dismiss it on an outside click.

import AppKit
import Combine
import SwiftUI
import UserNotifications

@main
struct AIMonitorAppEntry {
    static func main() {
        // Force NSApplicationDelegate-style lifecycle so we control
        // termination + status item ourselves.
        let app = NSApplication.shared
        let delegate = AppDelegate()
        app.delegate = delegate
        // .accessory means no Dock icon (mirrors LSUIElement=true in
        // the Info.plist; setting it twice is harmless).
        app.setActivationPolicy(.accessory)
        app.run()
    }
}

@MainActor
final class AppDelegate: NSObject, NSApplicationDelegate, UNUserNotificationCenterDelegate {
    private var statusItem: NSStatusItem!
    // A borderless NSPanel (not NSPopover) so there's no anchoring arrow.
    private var panel: NSPanel!
    private var clickMonitor: Any?
    // Preferences and Token usage windows are retained, but their SwiftUI tree
    // only exists while shown (see retireAuxWindow).
    private var preferencesWindow: NSWindow?
    // Standalone Token-usage window (per-account token breakdown), kept out of
    // the operational popover. Retained so it isn't released on close.
    private var tokenUsageWindow: NSWindow?
    // Resigns a focused text field in Preferences when the user clicks
    // elsewhere in that window (macOS keeps a field first-responder on empty
    // clicks otherwise, so "save on click outside" never fired).
    private var prefsClickMonitor: Any?
    // Repeating background update check (every 6h); retained so it isn't
    // invalidated when the launch scope exits.
    private var updateTimer: Timer?
    private let model = AppModel()
    private var cancellables = Set<AnyCancellable>()

    func applicationDidFinishLaunching(_ notification: Notification) {
        // Single-instance guard. macOS lets you launch the binary inside two
        // different bundle paths (e.g. the brew-installed /Applications copy
        // and a local build/AIMonitor.app) even though they share a bundle
        // identifier. Two instances each install a status item AND a global
        // click monitor, and the monitors swallow each other's clicks so the
        // panel never opens. If another instance of this bundle id is already
        // running, bow out before creating any UI — the first one wins.
        if let bundleID = Bundle.main.bundleIdentifier,
           ProcessInfo.processInfo.environment["AIMONITOR_SKIP_GUARD"] == nil {
            let me = NSRunningApplication.current
            let others = NSRunningApplication
                .runningApplications(withBundleIdentifier: bundleID)
                .filter { $0.processIdentifier != me.processIdentifier }
            if !others.isEmpty {
                // Surface the existing instance, then quit this one cleanly.
                others.first?.activate(options: [])
                exit(0)
            }
        }

        // Apply the saved theme (light/dark/inherit-from-OS) before any UI shows.
        applyAppearance(UserDefaults.standard.string(forKey: appThemeKey) ?? defaultAppTheme)
        // Show .help() tooltips quickly. macOS's default initial delay is
        // ~1.5s, which reads as "no tooltip" for quick hovers; 300ms is
        // snappy without popping up on every transit. Per-app preference —
        // doesn't touch system-wide behavior.
        UserDefaults.standard.register(defaults: ["NSInitialToolTipDelay": 300])
        // Dock icon: user preference (Preferences → Appearance), OFF by
        // default — the app is a menu-bar accessory first. No env override:
        // the Dock icon must always match the toggle, so the preference is
        // the single source of truth. Clicking the Dock icon opens the
        // panel via applicationShouldHandleReopen below.
        if UserDefaults.standard.bool(forKey: showDockIconKey) {
            applyDockIconPolicy(true)
        }
        setupMainMenu()
        setupStatusItem()
        setupPanel()
        // Keep the menu-bar title in sync with the active account. status
        // carries active_label and accounts carries the identity, so the
        // title (icon + account name) recomputes whenever either changes.
        model.$status.combineLatest(model.$accounts)
            .receive(on: RunLoop.main)
            .sink { [weak self] _, _ in self?.updateStatusTitle() }
            .store(in: &cancellables)
        Task { @MainActor in self.model.start() }
        // Clickable update notifications go through UNUserNotificationCenter
        // (the osascript banner can't carry a click action). Authorization is
        // requested once; if the user/OS denies it, postUpdateNotification
        // falls back to the osascript banner.
        UNUserNotificationCenter.current().delegate = self
        UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .sound]) { _, _ in }
        // Background update check: shortly after launch, then every 6h, so a
        // long-running menu-bar app still notices releases without a relaunch.
        // auto_update.enabled decides the action (install vs notify) — see
        // backgroundUpdateCheck.
        DispatchQueue.main.asyncAfter(deadline: .now() + 4) { [weak self] in
            self?.backgroundUpdateCheck()
        }
        updateTimer = Timer.scheduledTimer(withTimeInterval: 6 * 3600, repeats: true) { [weak self] _ in
            Task { @MainActor in self?.backgroundUpdateCheck() }
        }
        notifyIfUpgradedSinceLastLaunch()
    }

    // After an upgrade the app relaunches at a new version — but a Claude Code
    // session that was already open keeps the OLD `mcp serve` subprocess and its
    // stale tool list. Remind the user to reconnect so new MCP tools/params
    // load. Fires once per version bump; silent on first install and on plain
    // relaunches at the same version.
    private func notifyIfUpgradedSinceLastLaunch() {
        let current = Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String ?? ""
        guard !current.isEmpty else { return }
        let key = "lastLaunchedVersion"
        let lastSeen = UserDefaults.standard.string(forKey: key) ?? ""
        if !lastSeen.isEmpty, lastSeen != current {
            postNotification(
                title: "AIMonitor updated to \(current)",
                body: "If you use the MCP server in Claude Code, run /mcp → Reconnect (or start a new session) to load the new tools.")
        }
        if current != lastSeen {
            UserDefaults.standard.set(current, forKey: key)
        }
    }

    private func showPreferences() {
        closePanel()
        if let win = preferencesWindow {
            if !(win.contentViewController is NSHostingController<PreferencesView>) {
                Self.installContent(makePreferencesHost(), in: win)
            }
        } else {
            let win = Self.makeAuxPanel(title: "AIMonitor Preferences", content: makePreferencesHost())
            NotificationCenter.default.addObserver(
                self, selector: #selector(auxWindowWillClose(_:)),
                name: NSWindow.willCloseNotification, object: win)
            preferencesWindow = win
        }
        preferencesWindow?.center()
        preferencesWindow?.makeKeyAndOrderFront(nil)
        // Don't auto-focus the first control (the Theme segmented picker
        // got a focus ring on open) — same treatment as the panel: the
        // window stays key, no control is first responder.
        preferencesWindow?.makeFirstResponder(nil)
        // After the panel is on the current Space, so activation finds a window
        // here and has no reason to switch Spaces.
        NSApp.activate(ignoringOtherApps: true)
        installPrefsClickMonitor()
        // Force the form's scroll bar to the thin overlay style — a "Show
        // scroll bars: Always" system otherwise draws the wide legacy bar flush
        // against the settings content. Retried across a few ticks because
        // SwiftUI creates the Form's NSScrollView during layout, not at show.
        for delay in [0.0, 0.15, 0.4] {
            DispatchQueue.main.asyncAfter(deadline: .now() + delay) { [weak self] in
                guard let root = self?.preferencesWindow?.contentView else { return }
                self?.applyOverlayScrollers(in: root)
            }
        }
    }

    // applyOverlayScrollers walks a view tree and switches every NSScrollView to
    // the thin overlay scroller (floats, reserves no width) — used for the
    // Preferences window, whose SwiftUI Form would otherwise show the wide
    // legacy bar on a "Show scroll bars: Always" system.
    private func applyOverlayScrollers(in view: NSView) {
        (view as? NSScrollView)?.scrollerStyle = .overlay
        view.subviews.forEach { applyOverlayScrollers(in: $0) }
    }

    // backToMainFromPreferences returns from the Preferences window to the main
    // panel: hide Preferences and open the popover. togglePopover opens the
    // panel when it's hidden (it is, while Preferences is up) and already
    // orders out a lingering Preferences window as it opens.
    private func backToMainFromPreferences() {
        hideAuxWindow(preferencesWindow)
        if !panel.isVisible { togglePopover(nil) }
    }

    private func makePreferencesHost() -> NSHostingController<PreferencesView> {
        NSHostingController(rootView: PreferencesView(
            model: model,
            checkForUpdates: { [weak self] in self?.checkForUpdates(userInitiated: true) },
            backToMain: { [weak self] in self?.backToMainFromPreferences() }
        ))
    }

    // showTokenUsage opens the standalone Token-usage window (per-account
    // daily/hourly token breakdown). Mirrors showPreferences: a floating aux
    // panel (makeAuxPanel), created lazily and retained. Token analytics is an
    // occasional review, so it lives here rather than in the popover.
    private func showTokenUsage() {
        closePanel()
        if let win = tokenUsageWindow {
            if !(win.contentViewController is NSHostingController<TokenUsageWindowView>) {
                Self.installContent(NSHostingController(rootView: TokenUsageWindowView(model: model)), in: win)
            }
        } else {
            let win = Self.makeAuxPanel(
                title: "AIMonitor — Token usage",
                content: NSHostingController(rootView: TokenUsageWindowView(model: model)))
            NotificationCenter.default.addObserver(
                self, selector: #selector(auxWindowWillClose(_:)),
                name: NSWindow.willCloseNotification, object: win)
            tokenUsageWindow = win
        }
        tokenUsageWindow?.center()
        tokenUsageWindow?.makeKeyAndOrderFront(nil)
        // No control auto-focused with a focus ring on open (same as the panel
        // and Preferences) — keep the window key, no first responder.
        tokenUsageWindow?.makeFirstResponder(nil)
        NSApp.activate(ignoringOtherApps: true)
        // Start fetching token buckets and pull them once right away.
        model.tokenWindowDidOpen()
    }

    // makeAuxPanel builds the Preferences / Token-usage window as a floating
    // NSPanel rather than a plain titled NSWindow. The user is often inside
    // another app's full-screen Space (there is only one Desktop on the
    // reporter's Mac; every other Space is a full-screen app). A normal-level
    // titled NSWindow becomes the app's main window when ordered in, and
    // Mission Control answers that by leaving the full-screen Space for the
    // Desktop — .fullScreenAuxiliary alone doesn't prevent it. A panel never
    // becomes main and, at floating level with .fullScreenAuxiliary, is drawn
    // inside the full-screen Space instead, exactly like the popover panel
    // (see setupPanel), which already opens there without a switch.
    private static func makeAuxPanel(title: String, content: NSViewController) -> NSPanel {
        let win = NSPanel(contentViewController: content)
        win.title = title
        // .nonactivatingPanel: a click on it doesn't trigger app activation,
        // which is the other event Mission Control uses to pick a Space. The
        // callers activate explicitly once the panel is already on this Space.
        win.styleMask = [.titled, .closable, .nonactivatingPanel]
        win.level = .floating
        win.isReleasedWhenClosed = false
        // NSPanel defaults to hiding when the app deactivates; the window should
        // linger like it always has (togglePopover hides it when the panel opens).
        win.hidesOnDeactivate = false
        // Follow the user to whatever Space is active when reopened, and allow
        // it inside a full-screen Space.
        win.collectionBehavior = [.moveToActiveSpace, .fullScreenAuxiliary]
        // .help() tooltips need mouse-moved events; without this they fire
        // unreliably (e.g. not on the Token-usage active/expanded card).
        win.acceptsMouseMovedEvents = true
        return win
    }

    @objc private func auxWindowWillClose(_ note: Notification) {
        guard let win = note.object as? NSWindow else { return }
        retireAuxWindow(win)
    }

    private func hideAuxWindow(_ win: NSWindow?) {
        guard let win, win.isVisible else { return }
        win.orderOut(nil)
        retireAuxWindow(win)
    }

    // retireAuxWindow tears down a hidden Preferences / Token-usage window's
    // SwiftUI tree; showPreferences / showTokenUsage rebuild it on the next
    // open. A retained hosting controller keeps running view-graph updates
    // offscreen on every poll and each leaves Observation state behind: ~185k
    // registrars (~150 MB) after 13 days, the growth #88 removed for the panel.
    // Releasing the window instead doesn't help: AppKit keeps closed windows
    // alive (close animation, window bookkeeping), and their trees with them.
    private func retireAuxWindow(_ win: NSWindow) {
        // Resigning first responder commits a focused Preferences field (it
        // saves on blur) while its view still exists.
        win.makeFirstResponder(nil)
        // Deferred: out of the window's own close sequence, and a run-loop turn
        // for the field commit to land before its view goes.
        DispatchQueue.main.async { [weak self] in
            // Reopened before this ran: it's in use again, keep it.
            guard let self, !win.isVisible else { return }
            win.contentViewController = Self.emptyContentVC()
            if win === self.tokenUsageWindow {
                // Stop fetching the heavy token buckets once the window is gone.
                self.model.tokenWindowDidClose()
            }
        }
    }

    // installContent puts a freshly built SwiftUI tree into a retained window and
    // sizes the window to it (the empty placeholder left it at zero size).
    private static func installContent(_ host: NSViewController, in win: NSWindow) {
        win.contentViewController = host
        host.view.layoutSubtreeIfNeeded()
        let fit = host.view.fittingSize
        if fit.width > 1, fit.height > 1 {
            win.setContentSize(fit)
        }
    }

    // installPrefsClickMonitor makes a click anywhere in the Preferences
    // window that ISN'T a text field end editing. macOS keeps a focused text
    // field as first responder when you click empty space, so a SwiftUI
    // @FocusState-based "save on blur" never fires on an outside click.
    // Resigning first responder here flips that @FocusState to false, which
    // runs the field's commit (validate + save + "Saved"). Installed once;
    // it's a no-op for any window other than Preferences.
    private func installPrefsClickMonitor() {
        guard prefsClickMonitor == nil else { return }
        prefsClickMonitor = NSEvent.addLocalMonitorForEvents(matching: .leftMouseDown) { [weak self] event in
            guard let self,
                  let win = self.preferencesWindow,
                  event.window == win,
                  let hit = win.contentView?.hitTest(event.locationInWindow)
            else { return event }
            // Don't resign when the click lands on a text field or its field
            // editor (the NSText the field uses while editing) — that's the
            // field itself, not an "outside" click.
            let onTextField = hit is NSText || hit is NSTextField
            if !onTextField {
                win.makeFirstResponder(nil)
            }
            return event
        }
    }

    // setupMainMenu installs a minimal main menu with an Edit submenu.
    // Without it, an LSUIElement/accessory app has no menu defining the
    // standard ⌘C/⌘X/⌘V/⌘A key equivalents, so those shortcuts never fire
    // even on selectable text (`.textSelection(.enabled)`). The items use
    // the standard responder-chain selectors (copy:, cut:, …) with nil
    // target, so they route to whatever text view is first responder in the
    // key panel. The menu itself is never shown (accessory app).
    private func setupMainMenu() {
        let mainMenu = NSMenu()
        let editItem = NSMenuItem()
        mainMenu.addItem(editItem)
        let editMenu = NSMenu(title: "Edit")
        editItem.submenu = editMenu
        editMenu.addItem(withTitle: "Cut", action: #selector(NSText.cut(_:)), keyEquivalent: "x")
        editMenu.addItem(withTitle: "Copy", action: #selector(NSText.copy(_:)), keyEquivalent: "c")
        editMenu.addItem(withTitle: "Paste", action: #selector(NSText.paste(_:)), keyEquivalent: "v")
        editMenu.addItem(withTitle: "Select All", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a")
        NSApp.mainMenu = mainMenu
    }

    private func setupStatusItem() {
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        if let button = statusItem.button {
            // SF Symbol "chart.bar.fill" looks like a usage bar; the menu
            // bar template treatment keeps it monochromatic so the icon
            // adapts to dark/light menu bar appearance automatically.
            button.image = NSImage(systemSymbolName: "chart.bar.fill",
                                   accessibilityDescription: "AIMonitor")
            button.image?.isTemplate = true
            // Keep the icon to the left of the title text (account name).
            button.imagePosition = .imageLeading
            button.action = #selector(togglePopover(_:))
            button.target = self
        }
    }

    // updateStatusTitle renders the status item as a compact two-line text:
    //   <account name>
    //   <5h usage>% | <7d usage>%
    // replacing the chart icon whenever an active account is known. The
    // icon returns as the fallback when there's no active account / no
    // daemon data yet. A tooltip carries the full picture (name, email,
    // both windows with reset times).
    private func updateStatusTitle() {
        guard let button = statusItem.button else { return }
        let name = model.activeDisplayName
        guard !name.isEmpty else {
            button.attributedTitle = NSAttributedString(string: "")
            button.image = NSImage(systemSymbolName: "chart.bar.fill",
                                   accessibilityDescription: "AIMonitor")
            button.image?.isTemplate = true
            button.toolTip = "AIMonitor — no active account yet (is the daemon running?)"
            return
        }
        button.image = nil

        // Two stacked lines inside the 22pt menu bar: 8pt name over 11pt
        // usage, 1px gap between them. Fixed line heights keep the pair
        // vertically centered, with a per-line paragraph style so the bigger
        // number line isn't clamped to the name line's height.
        let paraName = NSMutableParagraphStyle()
        paraName.alignment = .center
        paraName.minimumLineHeight = 11
        paraName.maximumLineHeight = 11
        paraName.paragraphSpacing = 1 // the gap between line 1 and line 2
        let paraPct = NSMutableParagraphStyle()
        paraPct.alignment = .center
        paraPct.minimumLineHeight = 12
        paraPct.maximumLineHeight = 12
        // The name keeps the default menu-bar text color; the usage numbers
        // below are tinted per window. Severity colors are appearance-aware,
        // so they stay correct in a light or dark menu bar.
        let top = NSMutableAttributedString(
            string: name + "\n",
            attributes: [
                .font: NSFont.systemFont(ofSize: 10, weight: .semibold),
                .paragraphStyle: paraName,
            ])
        // Show both windows as "<5h> | <7d>" (#133). Each number carries its
        // own severity tint (amber ≥60, red ≥85) rather than one colour for
        // the line: with both on screen, a hot 7d next to a cool 5h is now
        // readable as such — the ambiguity #91/#105 traded back and forth over.
        //
        // "Has data" is gated on limits_fetched_at, NOT on the pct value: a
        // genuine 0% (fresh, unused account) is real data and must show "0%",
        // while a never-fetched account shows "–". (The daemon publishes the
        // pcts without omitempty so 0 survives the JSON.)
        let pctFont = NSFont.monospacedDigitSystemFont(ofSize: 12, weight: .semibold)
        let fetched = model.status?.limits_fetched_at != nil
        func pctPart(_ pct: Double?) -> NSAttributedString {
            guard fetched, let pct else {
                return NSAttributedString(string: "–", attributes: [
                    .font: pctFont,
                    .foregroundColor: NSColor.labelColor,
                    .paragraphStyle: paraPct,
                ])
            }
            return NSAttributedString(string: String(format: "%.0f%%", pct), attributes: [
                .font: pctFont,
                .foregroundColor: severityNSColor(for: pct),
                .paragraphStyle: paraPct,
            ])
        }
        top.append(pctPart(model.status?.five_hour_pct))
        top.append(NSAttributedString(string: " | ", attributes: [
            .font: pctFont,
            .foregroundColor: NSColor.labelColor,
            .paragraphStyle: paraPct,
        ]))
        top.append(pctPart(model.status?.seven_day_pct))
        // Nudge the block down so the two lines sit centered in the bar.
        top.addAttribute(.baselineOffset, value: -4,
                         range: NSRange(location: 0, length: top.length))
        button.attributedTitle = top
        button.toolTip = statusTooltip(name: name)
    }

    // statusTooltip builds the hover text:
    //   <name> — <email>
    //   5h: <pct>% · resets <time>
    //   7d: <pct>% · resets <time>
    private func statusTooltip(name: String) -> String {
        var lines: [String] = []
        let email = model.accounts.first(where: { $0.label == name })?.email ?? ""
        lines.append(email.isEmpty ? name : "\(name) — \(email)")
        if let st = model.status {
            lines.append(usageLine(window: "5h", pct: st.five_hour_pct, reset: st.five_hour_reset_at))
            lines.append(usageLine(window: "7d", pct: st.seven_day_pct, reset: st.seven_day_reset_at))
        }
        return lines.joined(separator: "\n")
    }

    private func usageLine(window: String, pct: Double?, reset: Date?) -> String {
        // nil after a fetch = the account has no such window ("–"), not "no data".
        let p = pct.map { String(format: "%.0f%%", $0) } ?? (model.status?.limits_fetched_at != nil ? "\u{2013}" : "no data")
        guard let reset, reset.timeIntervalSinceNow > 0 else {
            return "\(window): \(p)"
        }
        let fmt = DateFormatter()
        // Same-day resets just need the time; later ones need the day too.
        fmt.dateFormat = Calendar.current.isDateInToday(reset) ? "HH:mm" : "E d MMM, HH:mm"
        return "\(window): \(p) · resets \(fmt.string(from: reset))"
    }

    private func setupPanel() {
        // A borderless panel has no popover arrow. Rounded material + shadow
        // give it the popover look without the caret pointing at the icon.
        //
        // The panel starts with EMPTY content and only builds its SwiftUI tree
        // when opened (showPanelContent), tearing it down again on close. A
        // hosting view created here at launch stays alive observing AppModel and
        // re-evaluates its (offscreen) body on every poll, forever — which
        // accumulated ~one Observation node per poll for days, the #32
        // offscreen-graph growth this fix finishes off.
        let p = KeyablePanel(contentViewController: Self.emptyContentVC())
        p.styleMask = [.borderless, .nonactivatingPanel]
        p.isFloatingPanel = true
        p.level = .popUpMenu
        p.backgroundColor = .clear
        p.isOpaque = false
        // OS window shadow OFF: on this borderless transparent panel it renders
        // as a heavy dark rim, not a soft shadow. PanelChrome draws its own soft
        // shadow inside a transparent margin instead (controllable color/blur).
        p.hasShadow = false
        p.hidesOnDeactivate = false
        p.isReleasedWhenClosed = false
        p.isMovable = false
        // Tooltips (.help) are driven by NSToolTipManager, which only fires while
        // the window receives mouse-moved events. A borderless panel has this off
        // by default, so the header/row button tooltips never appeared — enable it.
        p.acceptsMouseMovedEvents = true
        // .moveToActiveSpace (NOT .canJoinAllSpaces): the panel lives only on
        // the current Space and follows the app to whatever Space is active when
        // you click the status item. With .canJoinAllSpaces it sat on EVERY
        // Space, so switching desktops showed it on the new Space for a beat
        // before the space-change observer closed it — a visible flash.
        // .fullScreenAuxiliary still lets it open above a full-screen app.
        p.collectionBehavior = [.moveToActiveSpace, .fullScreenAuxiliary, .transient]
        panel = p

        // Keep the panel anchored under the icon when its height changes
        // (e.g. an error row appears) — reposition keeps the TOP edge fixed.
        NotificationCenter.default.addObserver(
            self, selector: #selector(panelDidResize),
            name: NSWindow.didResizeNotification, object: p)

        // Dismiss the panel when the user switches Spaces / desktops, so it
        // doesn't linger on the old Space (a 3-finger swipe produces no click,
        // so the outside-click monitor never fires). Paired with
        // .moveToActiveSpace above: the panel never renders on the new Space, so
        // there's no flash — it's simply gone when you arrive.
        NSWorkspace.shared.notificationCenter.addObserver(
            self, selector: #selector(activeSpaceChanged),
            name: NSWorkspace.activeSpaceDidChangeNotification, object: nil)
    }

    @objc private func panelDidResize(_ note: Notification) {
        if panel.isVisible { positionPanel() }
    }

    @objc private func activeSpaceChanged() {
        if panel?.isVisible == true { closePanel() }
    }

    /// Empty content controller for the panel while it's closed. Assigning a
    /// bare NSView (rather than letting NSViewController.loadView hunt for a
    /// nib, which would crash) both satisfies the window's need for a content
    /// controller and RELEASES the previous hosting controller — tearing down
    /// its SwiftUI tree so nothing observes AppModel while the panel is hidden.
    private static func emptyContentVC() -> NSViewController {
        let vc = NSViewController()
        vc.view = NSView(frame: .zero)
        return vc
    }

    /// Builds a fresh hosting controller for the panel's SwiftUI content. Made
    /// per-open (not once at launch) so the tree exists only while the panel is
    /// on screen; sizingOptions lets the panel track the content's height as
    /// rows/banners/errors appear.
    private func makePanelHostingController() -> NSHostingController<AnyView> {
        let root = PopoverRootView(
            model: model,
            openPreferences: { [weak self] in self?.showPreferences() },
            quit: { NSApplication.shared.terminate(nil) },
            renameAccount: { [weak self] label in self?.promptRename(currentLabel: label) },
            removeAccount: { [weak self] label in self?.promptRemove(label: label) },
            reloginAccount: { [weak self] label in self?.promptRelogin(label: label) },
            importAccount: { [weak self] email in self?.promptImportCurrent(email: email) },
            addAccount: { [weak self] in self?.promptAddAccount() },
            openTokenUsage: { [weak self] in self?.showTokenUsage() }
        )
        // Liquid Glass chrome on Tahoe, solid rounded background before it
        // (see PanelChrome.swift for why glass stays on the chrome only).
        .panelChrome()
        let hosting = NSHostingController(rootView: AnyView(root))
        hosting.sizingOptions = [.preferredContentSize]
        return hosting
    }

    /// Installs a fresh SwiftUI tree as the panel's content and sizes the panel
    /// to it, so positionPanel (called next) anchors against the real
    /// dimensions. The content is torn down again in closePanel.
    private func showPanelContent() {
        let hosting = makePanelHostingController()
        panel.contentViewController = hosting
        // Force the SwiftUI layout now so the panel adopts the content size
        // before it's positioned — preferredContentSize would otherwise apply a
        // runloop tick later, leaving positionPanel to anchor a stale size.
        hosting.view.layoutSubtreeIfNeeded()
        let fit = hosting.view.fittingSize
        if fit.width > 1, fit.height > 1 {
            panel.setContentSize(fit)
        }
    }

    @objc private func togglePopover(_ sender: Any?) {
        if panel.isVisible {
            closePanel()
            return
        }
        // The panel floats at .popUpMenu level, above the normal-level
        // Preferences window. If Preferences is still open (e.g. left
        // lingering after a click outside the app), reopening the panel would
        // render on top of it and cover its close button. Keep the two
        // mutually exclusive: hide Preferences when the panel opens. (Opening
        // Preferences already closes the panel — see showPreferences.)
        hideAuxWindow(preferencesWindow)
        // Same for the Token-usage window — the panel floats above it and would
        // cover its close button.
        hideAuxWindow(tokenUsageWindow)
        // Switch to the fast cadence and pull the full snapshot the moment it
        // opens, without waiting for the next idle tick.
        model.panelDidOpen()
        // Inactive accounts aren't polled in the background — fetch them now
        // that the popover is open (throttled in the model). The daemon keeps
        // the active account fresh on its own cadence.
        model.refreshInactiveOnOpen()
        // Activate so the status item's window geometry is realised before we
        // read it for positioning (same reason the old popover needed it).
        NSApp.activate(ignoringOtherApps: true)
        // Build the SwiftUI tree fresh for this open (it was torn down on the
        // last close) and size the panel to it, then position + show.
        showPanelContent()
        positionPanel()
        panel.makeKeyAndOrderFront(nil)
        // The panel is key (so the first click reaches a control), but we
        // don't want a control auto-focused with a focus ring on open — drop
        // first responder to the window itself. Key state is unaffected.
        panel.makeFirstResponder(nil)
        installClickMonitor()
    }

    // positionPanel places the panel just below the menu-bar icon, its right
    // edge aligned to the icon's right edge, clamped to the visible screen.
    // Anchored by its TOP so height changes grow downward.
    private func positionPanel() {
        guard let button = statusItem.button, let bwin = button.window else { return }
        let b = bwin.convertToScreen(button.convert(button.bounds, to: nil))
        let size = panel.frame.size
        // The window carries a transparent panelShadowMargin around the visible
        // card (room for the soft shadow). Compensate by that margin so the
        // CARD — not the padded window — aligns flush under the icon: shift the
        // window right and up by the margin.
        let m = panelShadowMargin
        var x = b.maxX - size.width + m
        // Anchor the card's top edge to visibleFrame.maxY — the exact bottom of
        // the menu bar — so it sits flush. (b.minY fallback when no screen.)
        var y = b.minY - size.height + m
        if let screen = bwin.screen ?? NSScreen.main {
            let vf = screen.visibleFrame
            y = vf.maxY - size.height + m
            x = max(vf.minX + 4, min(x, vf.maxX - size.width - 4 + m))
            y = max(vf.minY + 4, y)
        }
        panel.setFrameOrigin(NSPoint(x: x, y: y))
    }

    // installClickMonitor dismisses the panel when the user clicks anywhere
    // outside it (the global monitor only sees events outside our app's
    // windows; clicks inside the panel don't fire it).
    private func installClickMonitor() {
        guard clickMonitor == nil else { return }
        clickMonitor = NSEvent.addGlobalMonitorForEvents(matching: [.leftMouseDown, .rightMouseDown]) { [weak self] _ in
            guard let self else { return }
            // A click on our own status item must be left for togglePopover to
            // handle (it closes the panel); closing here too would let the
            // button action then re-open it. Only outside clicks dismiss.
            if let button = self.statusItem.button, let bwin = button.window {
                let btnScreen = bwin.convertToScreen(button.convert(button.bounds, to: nil))
                if btnScreen.contains(NSEvent.mouseLocation) { return }
            }
            self.closePanel()
        }
    }

    private func closePanel() {
        if let m = clickMonitor {
            NSEvent.removeMonitor(m)
            clickMonitor = nil
        }
        panel?.orderOut(nil)
        // Tear down the SwiftUI tree so nothing observes AppModel while the
        // panel is hidden — the offscreen tree re-evaluating on every poll is
        // what accumulated the Observation-graph memory (#32 follow-up).
        panel?.contentViewController = Self.emptyContentVC()
        // Back to the idle cadence + menu-bar-only polling now that nothing in
        // the popover is on screen.
        model.panelDidClose()
    }

    // promptAddAccount explains the add flow (option C): the actual sign-in
    // happens in the browser via `claude /login` (Google SSO and magic-link
    // accounts both work there); once the new login lands, the daemon's
    // unknown-account banner offers the import. The dialog exists because
    // the flow spans two apps — without it, users don't know the import
    // banner is coming.
    private func promptAddAccount() {
        closePanel()
        NSApp.activate(ignoringOtherApps: true)

        let alert = NSAlert()
        alert.messageText = "Add a Claude account"
        alert.informativeText = """
        1. In any terminal, run `claude /login` and sign in to the account \
        you want to add — the browser handles Google or email-code logins. \
        (If the browser auto-signs you in, choose “Use a different account”.)

        2. Come back to AIMonitor: a banner will offer to import the new \
        account. Click “Import this account…” and give it a name.

        3. Your previous account stays saved — use Switch to go back to it \
        any time.
        """
        alert.addButton(withTitle: "Copy `claude /login`")
        alert.addButton(withTitle: "Close")
        // Focus the primary (Copy) button, not Close — set after the modal
        // window appears (NSAlert resets focus during layout). See promptRelogin.
        alert.buttons.first?.keyEquivalent = "\r"
        let primary = alert.buttons.first
        DispatchQueue.main.async { primary?.window?.makeFirstResponder(primary) }

        if alert.runModal() == .alertFirstButtonReturn {
            NSPasteboard.general.clearContents()
            NSPasteboard.general.setString("claude /login", forType: .string)
        }
    }

    // promptRelogin explains how to re-auth an account whose OAuth refresh
    // token died (the red "Re-login" pill on the row). Like add, the actual
    // sign-in happens in the browser via `claude /login`; once the new token
    // lands, the active-account refresh path picks it up and the badge clears.
    private func promptRelogin(label: String) {
        closePanel()
        NSApp.activate(ignoringOtherApps: true)

        let email = model.accounts.first(where: { $0.label == label })?.email
        let who = email.map { " (\($0))" } ?? ""
        let alert = NSAlert()
        alert.messageText = "Re-login to \(label)"
        // Plain step-by-step instructions — we deliberately do NOT auto-open a
        // terminal or run `claude` (the user may alias claude, or not want it
        // launched). They run `claude /login` themselves.
        alert.informativeText = """
        This account's login expired — its token can't be refreshed until you sign in again.

        1. In any terminal, run `claude /login` and sign back into this account\(who) — the browser handles Google or email-code logins.

        2. AIMonitor picks up the new token automatically and the warning clears. This account becomes active; use Switch to go back to another.
        """
        alert.addButton(withTitle: "Copy `claude /login`")
        alert.addButton(withTitle: "Close")
        // Keep keyboard focus on the primary (Copy) action, not Close. NSAlert
        // re-assigns the first responder during layout (landing it on the
        // trailing Close button) and overrides any initialFirstResponder set
        // before runModal — so move focus once the modal window is on screen,
        // via an async hop that runs inside the modal run loop.
        alert.buttons.first?.keyEquivalent = "\r"
        let primary = alert.buttons.first
        DispatchQueue.main.async { primary?.window?.makeFirstResponder(primary) }

        if alert.runModal() == .alertFirstButtonReturn {
            NSPasteboard.general.clearContents()
            NSPasteboard.general.setString("claude /login", forType: .string)
        }
    }

    // promptRename shows a modal text field pre-filled with the current
    // label and renames on confirm. NSAlert is used (rather than a SwiftUI
    // alert inside the popover) because the transient popover dismisses as
    // soon as the modal takes focus, which would tear down a SwiftUI alert.
    private func promptRename(currentLabel: String) {
        closePanel()
        NSApp.activate(ignoringOtherApps: true)

        let alert = NSAlert()
        alert.messageText = "Rename account"
        alert.informativeText = "New name for “\(currentLabel)”:"
        alert.addButton(withTitle: "Rename")
        alert.addButton(withTitle: "Cancel")

        let field = NSTextField(frame: NSRect(x: 0, y: 0, width: 220, height: 24))
        field.stringValue = currentLabel
        alert.accessoryView = field
        alert.window.initialFirstResponder = field

        if alert.runModal() == .alertFirstButtonReturn {
            let newLabel = field.stringValue.trimmingCharacters(in: .whitespacesAndNewlines)
            if !newLabel.isEmpty, newLabel != currentLabel {
                model.rename(label: currentLabel, to: newLabel)
            }
        }
    }

    // promptRemove shows a destructive confirmation before deleting an account
    // (its aimonitor keychain stash + registry row). Only reached from inactive
    // rows — the CLI refuses to remove the active account. NSAlert (not a SwiftUI
    // alert) for the same reason as promptRename: the popover dismisses on focus.
    private func promptRemove(label: String) {
        closePanel()
        NSApp.activate(ignoringOtherApps: true)

        let alert = NSAlert()
        alert.alertStyle = .warning
        alert.messageText = "Remove “\(label)”?"
        alert.informativeText = "Deletes AIMonitor's saved login for this account (its Keychain stash and list entry). Your active Claude login is untouched, and you can re-add this account later with `claude /login`."
        let removeButton = alert.addButton(withTitle: "Remove")
        alert.addButton(withTitle: "Cancel")
        removeButton.hasDestructiveAction = true

        if alert.runModal() == .alertFirstButtonReturn {
            model.removeAccount(label: label)
        }
    }

    // promptImportCurrent offers to import the account currently signed into
    // the live slot (one another app/`claude /login` created). The label
    // defaults to the email's local part. `add --adopt-current` captures the
    // live blob without changing the active account; on failure (e.g. label
    // already taken) the CLI error is surfaced so the user can retry.
    private func promptImportCurrent(email: String) {
        closePanel()
        NSApp.activate(ignoringOtherApps: true)

        let alert = NSAlert()
        alert.messageText = "Import account"
        alert.informativeText = "Claude is signed into \(email), which AIMonitor doesn’t manage yet. Give it a label to import it:"
        alert.addButton(withTitle: "Import")
        alert.addButton(withTitle: "Cancel")

        let field = NSTextField(frame: NSRect(x: 0, y: 0, width: 220, height: 24))
        field.stringValue = String(email.split(separator: "@").first ?? Substring(email))
        alert.accessoryView = field
        alert.window.initialFirstResponder = field

        guard alert.runModal() == .alertFirstButtonReturn else { return }
        let label = field.stringValue.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !label.isEmpty else { return }

        // The background closure captures no self (only `label`); the weak
        // capture lives on the Task — the actual concurrent hop — so we never
        // reference a captured `var self` across the concurrency boundary.
        DispatchQueue.global(qos: .userInitiated).async {
            let failure: String?
            do {
                try CLIBridge.adoptCurrent(label: label)
                // The CLI add doesn't fetch usage, so the new account would
                // show blank bars until the daemon's next poll (or a manual
                // refresh). Pull its usage now — adopt-current makes it the
                // active account, so this routes to the active refresh path.
                // try?: a fetch failure leaves bars blank (the prior
                // behavior), it must not fail the import itself.
                try? CLIBridge.refreshUsage(label: label)
                failure = nil
            } catch {
                failure = error.localizedDescription
            }
            Task { @MainActor [weak self] in
                guard let self else { return }
                if let failure {
                    self.showError("Import failed", failure)
                } else {
                    await self.model.refresh()
                }
            }
        }
    }

    private func showError(_ title: String, _ body: String) {
        let a = NSAlert()
        a.messageText = title
        a.informativeText = body
        a.addButton(withTitle: "OK")
        a.runModal()
    }

    // checkForUpdates queries GitHub via the CLI on a background queue, then
    // prompts on the main thread. userInitiated=true also reports "up to
    // date" and errors; the automatic (launch) check is silent unless a new,
    // non-skipped version is available.
    // backgroundUpdateCheck runs on launch + every 6h. auto_update.enabled
    // decides the ACTION when a newer release is found (and isn't skipped):
    //   ON  → install it automatically (brew upgrade; the app quits + relaunches).
    //   OFF → post a clickable notification once per version; clicking it opens
    //         the Update available dialog (handled in didReceive below).
    // The manual "Check for updates" button still always shows the dialog.
    private func backgroundUpdateCheck() {
        DispatchQueue.global(qos: .utility).async {
            guard let info = try? CLIBridge.checkUpdate(), info.available else { return }
            DispatchQueue.main.async { [weak self] in
                guard let self else { return }
                if self.isSkipped(info.latest) { return }
                let autoInstall = (try? CLIBridge.configGet("auto_update.enabled")) != "false"
                if autoInstall {
                    self.startInstall(latest: info.latest, url: info.url)
                } else {
                    guard self.lastNotifiedVersion() != info.latest else { return }
                    self.setLastNotifiedVersion(info.latest)
                    self.postUpdateNotification(info)
                }
            }
        }
    }

    // postUpdateNotification posts a clickable "update available" banner via
    // UNUserNotificationCenter. Clicking it opens the Update available dialog
    // (didReceive). Falls back to the plain osascript banner if the system
    // rejects the request (e.g. notification permission denied).
    private func postUpdateNotification(_ info: CLIBridge.UpdateCheck) {
        let content = UNMutableNotificationContent()
        content.title = "AIMonitor \(info.latest) available"
        content.body = "You're on \(info.current). Click to review and install."
        content.userInfo = ["update_available": true]
        let req = UNNotificationRequest(identifier: "aimonitor-update-\(info.latest)", content: content, trigger: nil)
        UNUserNotificationCenter.current().add(req) { [weak self] err in
            guard err != nil else { return }
            DispatchQueue.main.async {
                self?.postNotification(title: "AIMonitor \(info.latest) available",
                                       body: "Open AIMonitor → Preferences → Check for updates to install.")
            }
        }
    }

    private func lastNotifiedVersion() -> String { UserDefaults.standard.string(forKey: "update.notifiedVersion") ?? "" }
    private func setLastNotifiedVersion(_ v: String) { UserDefaults.standard.set(v, forKey: "update.notifiedVersion") }

    // Show update banners even while the app is frontmost. nonisolated: the
    // system may call this off the main actor, and it touches no actor state.
    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter, willPresent notification: UNNotification,
                                            withCompletionHandler completionHandler: @escaping (UNNotificationPresentationOptions) -> Void) {
        completionHandler([.banner, .sound])
    }

    // Clicking the update notification opens the Update available dialog (a
    // fresh re-check so it reflects the current latest + handles already-installed).
    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse,
                                            withCompletionHandler completionHandler: @escaping () -> Void) {
        let isUpdate = response.notification.request.content.userInfo["update_available"] != nil
        completionHandler()
        if isUpdate {
            Task { @MainActor [weak self] in self?.checkForUpdates(userInitiated: true) }
        }
    }

    private func checkForUpdates(userInitiated: Bool) {
        DispatchQueue.global(qos: .utility).async {
            let result = Result { try CLIBridge.checkUpdate() }
            DispatchQueue.main.async { [weak self] in
                guard let self else { return }
                switch result {
                case .failure(let err):
                    if userInitiated { self.presentUpdateError(err) }
                case .success(let info):
                    if !info.available {
                        if userInitiated { self.presentUpToDate(info.current) }
                        return
                    }
                    if !userInitiated, self.isSkipped(info.latest) { return }
                    self.presentUpdate(info)
                }
            }
        }
    }

    private func presentUpdate(_ info: CLIBridge.UpdateCheck) {
        NSApp.activate(ignoringOtherApps: true)
        let alert = NSAlert()
        alert.messageText = "Update available"
        var body = "A new version of AIMonitor is available.\n\nInstalled: \(info.current)\nLatest: \(info.latest)"
        if let notes = info.notes, !notes.isEmpty {
            body += "\n\n\(notes.prefix(400))"
        }
        alert.informativeText = body
        alert.addButton(withTitle: "Install")          // .alertFirstButtonReturn
        alert.addButton(withTitle: "Later")             // .alertSecondButtonReturn
        alert.addButton(withTitle: "Skip This Version") // .alertThirdButtonReturn

        switch alert.runModal() {
        case .alertFirstButtonReturn:
            self.startInstall(latest: info.latest, url: info.url)
        case .alertThirdButtonReturn:
            self.setSkipped(info.latest)
        default:
            break // Later: do nothing
        }
    }

    private func startInstall(latest: String, url: String) {
        do {
            try CLIBridge.installUpdate()
            // Deliberately NON-blocking: the detached `brew upgrade` quits
            // this app within seconds, and sitting in a modal run loop while
            // something else terminates us is a deadlock risk. The quit +
            // relaunch is itself the feedback; a banner just sets expectation.
            postNotification(title: "Updating to \(latest)",
                             body: "Downloading in the background. AIMonitor will quit and relaunch when it finishes.")
        } catch {
            // Homebrew missing or spawn failed — fall back to the releases page.
            let a = NSAlert()
            a.messageText = "Couldn’t start the update"
            a.informativeText = "\(error.localizedDescription)\n\nOpening the releases page so you can update manually."
            a.addButton(withTitle: "Open Releases")
            a.addButton(withTitle: "Cancel")
            if a.runModal() == .alertFirstButtonReturn, let u = URL(string: url) {
                NSWorkspace.shared.open(u)
            }
        }
    }

    private func presentUpToDate(_ current: String) {
        let a = NSAlert()
        a.messageText = "You’re up to date"
        a.informativeText = "AIMonitor \(current) is the latest version."
        a.addButton(withTitle: "OK")
        a.runModal()
    }

    private func presentUpdateError(_ err: Error) {
        let a = NSAlert()
        a.messageText = "Couldn’t check for updates"
        a.informativeText = err.localizedDescription
        a.addButton(withTitle: "OK")
        a.runModal()
    }

    // postNotification shows a non-blocking Notification Center banner via
    // osascript (no authorization prompt, works for an accessory app).
    // Best-effort; used where a modal would be unsafe (e.g. right before the
    // updater quits us). Fields are escaped for the AppleScript string.
    private func postNotification(title: String, body: String) {
        func esc(_ s: String) -> String {
            s.replacingOccurrences(of: "\\", with: "\\\\")
                .replacingOccurrences(of: "\"", with: "\\\"")
        }
        let script = "display notification \"\(esc(body))\" with title \"\(esc(title))\""
        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/usr/bin/osascript")
        p.arguments = ["-e", script]
        try? p.run()
    }

    private func isSkipped(_ version: String) -> Bool {
        (try? CLIBridge.configGet("update.skipped_version")) == version
    }

    private func setSkipped(_ version: String) {
        try? CLIBridge.configSet("update.skipped_version", version)
    }

    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        model.stop()
        return .terminateNow
    }

    // Dock-icon click handler. Only reachable when the Dock-icon test aid is
    // on (otherwise the app is an accessory with no Dock icon, so this never
    // fires). Opens/closes the panel so the widget is usable without the
    // menu-bar icon.
    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        togglePopover(nil)
        return true
    }
}

// KeyablePanel is a borderless NSPanel that can become key. A plain
// borderless window returns canBecomeKey=false, so makeKeyAndOrderFront
// can't actually make it key — AppKit then spends the user's FIRST click
// just trying (and failing) to focus the window, so a button inside only
// fires on the SECOND click. Returning true lets the panel take key state
// when we show it, so the first click lands on the control as expected.
final class KeyablePanel: NSPanel {
    override var canBecomeKey: Bool { true }
}
