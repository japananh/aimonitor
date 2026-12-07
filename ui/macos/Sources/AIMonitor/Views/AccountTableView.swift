// AccountTableView is the TOGGLEABLE per-account headroom panel.
// Hidden when model.showAccountPanel == false. Each row shows label,
// probed remaining tokens (server-side truth), last-used date, and a
// "Switch" button.

import SwiftUI

struct AccountTableView: View {
    @ObservedObject var model: AppModel
    // renameAccount is invoked with a row's current label; the app delegate
    // shows a modal text prompt (an NSAlert is reliable even though showing
    // it dismisses the transient popover). nil disables the affordance.
    var renameAccount: ((String) -> Void)? = nil
    // removeAccount is invoked with a row's label to delete the account (the
    // app delegate shows a destructive confirmation NSAlert). Only offered on
    // inactive rows — the CLI refuses to remove the active account. nil hides it.
    var removeAccount: ((String) -> Void)? = nil
    // reloginAccount is invoked with a row's label when its session expired
    // (refresh token dead); the app delegate shows re-login instructions.
    var reloginAccount: ((String) -> Void)? = nil

    // Measured height of each account row, keyed by account id; feeds the
    // 3-row scroll cap below.
    @State private var rowHeights: [Int64: CGFloat] = [:]

    // Cap for the scrollable list: the first three rows plus the two 8pt gaps
    // between them. Falls back to a sane estimate until the first measurement
    // lands (one reflow), so the initial frame isn't broken.
    private var capHeight: CGFloat {
        let firstThree = model.accounts.prefix(3).compactMap { rowHeights[$0.id] }
        guard firstThree.count == 3 else { return 360 }
        return firstThree.reduce(0, +) + 8 * 2
    }

    var body: some View {
        // Tahoe (Control Center) layout: each account is a rounded
        // "module" card floating on the glass panel — no full-width
        // dividers between rows.
        Group {
            if model.accounts.isEmpty {
                Text("No accounts. Run `aimonitor add` in a terminal.")
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .padding(12)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(.horizontal, 16)
            } else {
                // The 16pt inset lives on the rows, NOT on the scroll view, so
                // the ScrollView spans the full popover width and its scroll bar
                // sits flush against the right edge (like Preferences) instead
                // of 16pt in from it and crowding the cards.
                let rows = VStack(alignment: .leading, spacing: 8) {
                    ForEach(model.accounts) { acct in
                        rowView(acct)
                            .background(GeometryReader { proxy in
                                Color.clear.preference(
                                    key: RowHeightKey.self,
                                    value: [acct.id: proxy.size.height])
                            })
                    }
                }
                .padding(.horizontal, 16)
                // Past 3 accounts, cap the list to ~3 rows and scroll the rest
                // so the panel doesn't grow unbounded with many accounts.
                if model.accounts.count > 3 {
                    ScrollView { rows.persistentScroller() }
                        .frame(maxHeight: capHeight)
                } else {
                    rows
                }
            }
        }
        .padding(.bottom, 4)
        .onPreferenceChange(RowHeightKey.self) { rowHeights = $0 }
    }

    @ViewBuilder
    private func rowView(_ acct: AccountRow) -> some View {
        let isActive = (model.status?.active_label == acct.label)

        VStack(alignment: .leading, spacing: 4) {
            // .top so the refresh/Switch buttons line up with the account
            // NAME (first line), not the vertical middle of the name/email/
            // org stack.
            HStack(alignment: .top) {
                VStack(alignment: .leading, spacing: 2) {
                    HStack(spacing: 4) {
                        if isActive {
                            Image(systemName: "checkmark.circle.fill")
                                .foregroundStyle(.green)
                                .font(.caption)
                        }
                        // Account name — the largest text in the row.
                        Text(acct.label).font(.headline)
                        // Cooling badge: the account was 429'd and is parked
                        // (skipped by the poller + excluded from auto-swap)
                        // until the countdown elapses.
                        if let until = acct.cooldownUntil, until > Date() {
                            Text("⏳ \(cooldownLabel(until))")
                                .font(.caption2)
                                .foregroundStyle(Color(nsColor: .systemOrange))
                                .padding(.horizontal, 5)
                                .padding(.vertical, 1)
                                .background(
                                    Capsule().fill(Color(nsColor: .systemOrange).opacity(0.15))
                                )
                                .help(acct.cooldownReason ?? "Rate-limited — paused until the cooldown ends")
                        }
                        // Session expired: the account's OAuth refresh token is
                        // dead — it can't refresh or be switched to until the
                        // user re-logs in. A red "Re-login" pill next to the
                        // name (click → instructions); hover for the reason.
                        if acct.needsRelogin {
                            ReloginPill { reloginAccount?(acct.label) }
                        }
                    }
                    // Email below the name — larger than the org, smaller
                    // than the account name.
                    if let email = acct.email, !email.isEmpty {
                        Text(email)
                            .font(.system(size: 11))
                            .foregroundStyle(.primary)
                            .textSelection(.enabled)
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                // Both buttons live in one fixed-height band matching the
                // name line: the row is top-aligned (so the band sits beside
                // the NAME, not the email), and the band centers the buttons
                // vertically on that line.
                HStack(spacing: 8) {
                    // Per-account usage refresh on every row. The CLI routes
                    // the active account through the daemon's safe
                    // live-refresh path and inactive accounts through their
                    // stash, so this is safe on all rows.
                    IconActionButton(
                        systemName: "arrow.clockwise",
                        help: "Fetch \(acct.label)'s latest usage now",
                        isLoading: model.refreshingAccounts.contains(acct.id)
                    ) {
                        model.refreshUsage(label: acct.label, id: acct.id)
                    }

                    if !isActive {
                        // Spinner + disabled while a switch is in flight (it
                        // takes a few seconds: token refresh + keychain
                        // writes). ALL Switch buttons disable during it so a
                        // second switch can't queue behind the first.
                        Button {
                            model.switchTo(label: acct.label)
                        } label: {
                            if model.switchingLabel == acct.label {
                                HStack(spacing: 4) {
                                    ProgressView().controlSize(.small).scaleEffect(0.55).frame(width: 12, height: 12)
                                    Text("Switching…")
                                }
                            } else {
                                Text("Switch")
                            }
                        }
                        .appTextButtonChrome()
                        .disabled(model.switchingLabel != nil)
                        .help("Make \(acct.label) the active Claude account")
                    }

                    // Overflow menu for the rarer per-account actions, so the
                    // row isn't a wall of icons. Rename on any row; Remove only
                    // on inactive ones (the CLI refuses to remove the active
                    // account). Mirrors the right-click context menu below.
                    if renameAccount != nil || (!isActive && removeAccount != nil) {
                        IconActionButton(systemName: "ellipsis", help: "More actions for \(acct.label)") {
                            if let rename = renameAccount {
                                Button("Rename") { rename(acct.label) }
                            }
                            if !isActive, let remove = removeAccount {
                                Button("Remove", role: .destructive) { remove(acct.label) }
                            }
                        }
                    }
                }
                .frame(height: 22, alignment: .center)
            }
            // Organization on its own full-width line below the name/buttons row
            // — NOT in the column beside the buttons — so the verbatim org name
            // (a personal account's "<email>'s Organization") fits one line
            // instead of wrapping in the narrow column.
            if let org = acct.organizationName, !org.isEmpty {
                Text(org)
                    .font(.caption2)
                    .foregroundStyle(.secondary)
                    .textSelection(.enabled)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
            // Legacy rows added before identity capture: prompt a re-add.
            if (acct.email?.isEmpty ?? true) && (acct.organizationName?.isEmpty ?? true) {
                Text("identity not captured — re-run `aimonitor add`")
                    .font(.caption2)
                    .foregroundStyle(.secondary)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
            // Per-account 5h / 7d utilization. Absent until the daemon has
            // fetched this account at least once (active every tick; inactive
            // round-robin when their token is valid).
            if let lim = model.limitsByAccount[acct.id] {
                UsageBars(limits: lim)
                // Compact 5h trend: "↗ +21% in 45m" — the change in 5-hour usage
                // over the span we have data for. Conveys "climbing fast?" in one
                // line without a chart. Aligned under the bars (28pt inset).
                let hist = model.historyByAccount[acct.id] ?? []
                // No trend for an account with no 5h window: nothing to trend.
                if lim.fiveHourPct != nil, let trend = trendLabel(hist, resetAt: lim.fiveHourResetAt) {
                    Text(trend.text)
                        .font(.caption2)
                        .foregroundStyle(trend.color)
                        .padding(.leading, 28)
                        .help(sparkHelp(hist, resetAt: lim.fiveHourResetAt))
                }
            } else {
                Text("no usage data yet")
                    .font(.caption2)
                    .foregroundStyle(.secondary)
                    .padding(.leading, 28)
            }
            // Per-account refresh error (e.g. expired refresh token →
            // "re-add the account"). Cleared on the next successful refresh.
            if let err = model.usageErrors[acct.id] {
                Text(err)
                    .font(.caption2)
                    .foregroundStyle(.red)
                    .textSelection(.enabled)
                    .padding(.leading, 28)
            }
        }
        .padding(10)
        // Control-Center-style module card. The fill uses the semantic
        // control background (opaque, adapts per appearance) so a card
        // reads clearly against the translucent glass in BOTH light and
        // dark — quaternarySystemFill was too faint on the dark panel. A
        // hairline separator stroke gives every card a crisp edge; the
        // ACTIVE card is accent-tinted (on top of its green check).
        .background(
            RoundedRectangle(cornerRadius: 12, style: .continuous)
                .fill(Color(nsColor: .controlBackgroundColor).opacity(0.6))
        )
        .background(
            RoundedRectangle(cornerRadius: 12, style: .continuous)
                .fill(Color.accentColor.opacity(isActive ? 0.22 : 0))
        )
        .overlay(
            RoundedRectangle(cornerRadius: 12, style: .continuous)
                .strokeBorder(
                    isActive ? Color.accentColor.opacity(0.5) : Color(nsColor: .separatorColor),
                    lineWidth: 1
                )
        )
        .contextMenu {
            if let rename = renameAccount {
                Button("Rename") { rename(acct.label) }
            }
            if !isActive, let remove = removeAccount {
                Button("Remove", role: .destructive) { remove(acct.label) }
            }
        }
    }

    // "cooling 4m" / "cooling 1h 5m" — how long until the 429 park lifts.
    private func cooldownLabel(_ until: Date) -> String {
        let secs = Int(until.timeIntervalSinceNow)
        if secs <= 0 { return "cooling" }
        let h = secs / 3600
        let m = (secs % 3600) / 60
        if h > 0 { return "cooling \(h)h \(m)m" }
        if m > 0 { return "cooling \(m)m" }
        return "cooling <1m"
    }

    // trendLabel summarises how the CURRENT 5-hour window has filled, as
    // "↗ +21% in 45m" / "↘ −5% in 1h" / "→ steady · 45m". Returns nil when
    // there isn't enough data inside this window to say anything.
    //
    // The 5-hour usage % resets every 5 hours, so comparing points across a
    // reset is meaningless — an account can read 100% now and 100% a day ago
    // having reset to 0 several times between, which the old whole-series
    // delta reported as a fake "steady". We anchor to the current window: it
    // starts 5h before the API's reset timestamp, and only points inside it
    // are comparable. Rising tints by the current severity (so hot+climbing
    // draws the eye); falling is green.
    private func trendLabel(_ hist: [UsageSamplePoint], resetAt: Date?) -> (text: String, color: Color)? {
        // No reset time means there's no active 5-hour window — the account is
        // idle at ~0% (the API omits the reset when nothing's been used), which
        // is exactly the inactive-account case. It isn't being consumed, so show
        // a bare gray "steady" rather than nothing, so the line is present for
        // every account on every open.
        guard let resetAt else { return ("→ steady", .secondary) }
        let windowStart = resetAt.addingTimeInterval(-5 * 3600)
        let run = hist.filter { $0.ts >= windowStart && $0.fiveHourPct != nil }
        // Fewer than two in-window samples → no delta to measure. Inactive
        // accounts are polled on demand, so right after a window reset they
        // often have 0–1 points; the account isn't being consumed, so a bare
        // "steady" is honest. Gating this on resetAt (loaded with the bars)
        // rather than the sample count makes the label render in lockstep with
        // the bars on every open, instead of popping in once a refresh lands
        // the second sample.
        guard let firstP = run.first, let lastP = run.last, run.count >= 2 else {
            return ("→ steady", .secondary)
        }
        let firstPct = firstP.fiveHourPct ?? 0
        let lastPct = lastP.fiveHourPct ?? 0
        let delta = lastPct - firstPct
        let span = humanSpan(lastP.ts.timeIntervalSince(firstP.ts))
        // RISING and FALLING both tint by the current 5h level — same
        // green/amber/red palette + thresholds as the 5h bar — so a trend at a
        // high level reads red/amber even while it's dropping (it's recovering,
        // but still hot); it only goes green once it's actually back in the safe
        // zone. STEADY is muted gray. ±2pp deadband so noise isn't a fake trend.
        let color = sparkColor(for: lastPct)
        if delta >= 2 {
            return (String(format: "↗ +%.0f%% in %@", delta, span), color)
        }
        if delta <= -2 {
            return (String(format: "↘ %.0f%% in %@", delta, span), color)
        }
        return (String(format: "→ steady · %@", span), .secondary)
    }

    // sparkHelp describes the trend on hover: what it plots over the CURRENT
    // 5-hour window (same anchor as trendLabel — points before the last reset
    // aren't comparable), and the first→latest values plus the window peak.
    private func sparkHelp(_ hist: [UsageSamplePoint], resetAt: Date?) -> String {
        let windowStart = resetAt?.addingTimeInterval(-5 * 3600) ?? .distantPast
        let run = hist.filter { $0.ts >= windowStart && $0.fiveHourPct != nil }
        guard let firstP = run.first, let lastP = run.last else {
            return "5-hour usage for the current window."
        }
        let firstPct = firstP.fiveHourPct ?? 0
        let lastPct = lastP.fiveHourPct ?? 0
        let vals = run.compactMap { $0.fiveHourPct }
        let peak = vals.max() ?? lastPct
        let span = humanSpan(lastP.ts.timeIntervalSince(firstP.ts))
        return String(
            format: "This account's 5-hour usage so far in the current window (%@): went from %.0f%% to %.0f%% (highest %.0f%%). It climbs as the 5-hour limit fills and resets to 0 when the window rolls over.",
            span, firstPct, lastPct, peak
        )
    }

    // humanSpan renders an elapsed duration compactly: "45s", "12m", "3h 20m".
    private func humanSpan(_ secs: TimeInterval) -> String {
        let s = Int(secs)
        if s < 60 { return "\(s)s" }
        if s < 3600 { return "\(s / 60)m" }
        let h = s / 3600, m = (s % 3600) / 60
        return m > 0 ? "\(h)h \(m)m" : "\(h)h"
    }

    // Trend tint shares the bar's severityColor (Theme.swift) so they agree.
    private func sparkColor(for pct: Double) -> Color {
        severityColor(for: pct)
    }
}

// ReloginPill is the per-row "Session expired" action. A muted-red tinted
// capsule (softer than systemRed) that deepens + gains an outline on hover —
// its own struct so each row tracks hover independently. Click → re-login flow.
private struct ReloginPill: View {
    let action: () -> Void
    @State private var hovering = false

    // Muted, appearance-aware red: deeper on light, lifted on dark. Used for
    // the rest-state text, the faint tint, and the hover glow.
    private var red: Color {
        adaptiveColor(
            light: NSColor(red: 0.80, green: 0.25, blue: 0.24, alpha: 1),
            dark: NSColor(red: 0.95, green: 0.46, blue: 0.42, alpha: 1))
    }
    // Solid fill for the hovered state — a deeper red so the white text on
    // hover stays readable in both light and dark.
    private let hoverFill = Color(red: 0.78, green: 0.22, blue: 0.20)

    var body: some View {
        Button(action: action) {
            Text("Re-login")
                .font(.caption2.weight(.semibold))
                // Red text at rest; white on hover for contrast against the
                // deepened red fill.
                .foregroundStyle(hovering ? Color.white : red)
                .padding(.horizontal, 7)
                .padding(.vertical, 2)
                // Hover feedback: fill turns solid red with white text. At rest
                // it's a faint tint with red text. No border, no shadow.
                .background(Capsule().fill(hovering ? hoverFill : red.opacity(0.15)))
                .contentShape(Capsule())
        }
        .buttonStyle(.plain)
        .onHover { hovering = $0 }
        .pointerCursor()
        .help("Session expired, need login")
    }
}

// Collects each account row's measured height (keyed by account id) so the
// account list can cap its scroll view at the height of the first three rows.
private struct RowHeightKey: PreferenceKey {
    static let defaultValue: [Int64: CGFloat] = [:]
    static func reduce(value: inout [Int64: CGFloat], nextValue: () -> [Int64: CGFloat]) {
        value.merge(nextValue()) { _, new in new }
    }
}

