import AppKit
import Foundation
import Sparkle
import os

private let log = Logger(subsystem: "dev.bmcreations.loupe.app", category: "updater")

/// Sparkle, with every download and install held until an authenticated
/// GET /api/claims reads empty right then (UpdateFlow.swift has the rules).
/// Automatic installs are off (SUAutomaticallyUpdate,
/// SUAllowsAutomaticUpdates). Exists only when the build carries a feed
/// URL, so a dev build never checks for updates.
@MainActor
final class Updater: NSObject, SPUUpdaterDelegate {
    private(set) var sparkle: SPUUpdater!
    private(set) var driver: GatedUserDriver!
    let gate: InstallGate
    let flow: UpdateFlow
    /// Why the last offer was held, until a reading says go.
    private var offerHold: String?
    var onChange: () -> Void = {}

    /// Why an update can't go on, for the menu.
    var holdReason: String? { flow.holdReason ?? offerHold }

    init?(feed: String?, gate: InstallGate, inner: SPUUserDriver? = nil) {
        guard let feed, !feed.isEmpty else { return nil }
        self.gate = gate
        flow = UpdateFlow(gate: gate)
        super.init()
        let inner = inner ?? SPUStandardUserDriver(hostBundle: .main, delegate: nil)
        driver = GatedUserDriver(inner: inner, flow: flow)
        sparkle = SPUUpdater(hostBundle: .main, applicationBundle: .main, userDriver: driver, delegate: self)
        flow.onChange = { [weak self] in self?.onChange() }
        flow.log = { log.notice("\($0, privacy: .public)") }
        flow.onReoffer = { [weak self] r in self?.reoffer(r) }
    }

    func start() {
        do { try sparkle.start() } catch {
            log.error("updater did not start: \(error.localizedDescription, privacy: .public)")
        }
    }

    var canCheck: Bool { sparkle.canCheckForUpdates }

    /// "Check for Updates…": read the gate first, so the check doesn't fail
    /// on a reading that is merely old.
    func checkForUpdates() {
        Task {
            await gate.refresh()
            sparkle.checkForUpdates()
        }
    }

    /// The app's periodic refresh hands its reading over, so Sparkle's own
    /// scheduled checks see a recent one, and an update held for claims is
    /// offered again once they clear.
    func gateRead(_ g: Gate) {
        gate.record(g)
        guard gate.proceedBlocker() == nil else { return }
        if offerHold != nil {
            offerHold = nil
            onChange()
        }
        flow.claimsClear()
    }

    /// Runs once the session that asked for it has ended. A session still
    /// open asks again on the next clear reading.
    private func reoffer(_ r: UpdateFlow.Reoffer) {
        DispatchQueue.main.async { [self] in
            guard !sparkle.sessionInProgress else {
                flow.requestReoffer(r)
                return
            }
            log.notice("claims cleared: offering the update again")
            switch r {
            case .userInitiated: sparkle.checkForUpdates()
            case .background: sparkle.checkForUpdatesInBackground()
            }
        }
    }

    // MARK: SPUUpdaterDelegate

    /// Before the update is shown, downloaded or staged. Throwing stops it.
    /// This only decides whether to offer; installs wait on UpdateFlow.
    nonisolated func updater(_ updater: SPUUpdater, shouldProceedWithUpdate updateItem: SUAppcastItem,
                             updateCheck: SPUUpdateCheck) throws {
        try MainActor.assumeIsolated {
            guard let why = gate.proceedBlocker() else {
                log.notice("update \(updateItem.displayVersionString, privacy: .public) may be offered: no device claims")
                return
            }
            offerHold = why
            if updateCheck == .updatesInBackground { flow.requestReoffer(.background) }
            onChange()
            log.notice("update held: \(why, privacy: .public)")
            throw NSError(domain: "dev.bmcreations.loupe.app", code: 1,
                          userInfo: [NSLocalizedDescriptionKey: "Update waits: \(why)"])
        }
    }

    /// Sparkle's session is over, however it ended.
    nonisolated func updater(_ updater: SPUUpdater, didFinishUpdateCycleFor updateCheck: SPUUpdateCheck,
                             error: (any Error)?) {
        MainActor.assumeIsolated { flow.sessionEnded() }
    }
}

/// Sparkle's standard UI with UpdateFlow between it and Sparkle at the
/// three points that can start a download or let Autoupdate install.
/// Everything else goes straight through.
@MainActor
final class GatedUserDriver: NSObject, SPUUserDriver {
    let inner: SPUUserDriver
    let flow: UpdateFlow

    init(inner: SPUUserDriver, flow: UpdateFlow) {
        self.inner = inner
        self.flow = flow
    }

    // MARK: Gated

    func showUpdateFound(with appcastItem: SUAppcastItem, state: SPUUserUpdateState,
                         reply: @escaping (SPUUserUpdateChoice) -> Void) {
        updateFound(stage: UpdateStage(state.stage),
                    show: { [inner] click in
                        inner.showUpdateFound(with: appcastItem, state: state) { click(UpdateChoice($0)) }
                    },
                    reply: reply)
    }

    /// The adapter above, apart from the state Sparkle alone can make.
    func updateFound(stage: UpdateStage, show: (@escaping (UpdateChoice) -> Void) -> Void,
                     reply: @escaping (SPUUserUpdateChoice) -> Void) {
        flow.updateFound(stage: stage, show: show) { reply($0.sparkle) }
    }

    /// Not shown: the user already picked Install, and a second click on
    /// Install and Relaunch can't stand in for a fresh claims read.
    func showReady(toInstallAndRelaunch reply: @escaping (SPUUserUpdateChoice) -> Void) {
        flow.readyToInstall { reply($0.sparkle) }
    }

    func showDownloadDidStartExtractingUpdate() {
        flow.extractionStarted()
        inner.showDownloadDidStartExtractingUpdate()
    }

    // MARK: Passed through

    func show(_ request: SPUUpdatePermissionRequest,
                                     reply: @escaping (SUUpdatePermissionResponse) -> Void) {
        inner.show(request, reply: reply)
    }

    func showUserInitiatedUpdateCheck(cancellation: @escaping () -> Void) {
        inner.showUserInitiatedUpdateCheck(cancellation: cancellation)
    }

    func showUpdateReleaseNotes(with downloadData: SPUDownloadData) {
        inner.showUpdateReleaseNotes(with: downloadData)
    }

    func showUpdateReleaseNotesFailedToDownloadWithError(_ error: any Error) {
        inner.showUpdateReleaseNotesFailedToDownloadWithError(error)
    }

    func showUpdateNotFoundWithError(_ error: any Error, acknowledgement: @escaping () -> Void) {
        inner.showUpdateNotFoundWithError(error, acknowledgement: acknowledgement)
    }

    func showUpdaterError(_ error: any Error, acknowledgement: @escaping () -> Void) {
        inner.showUpdaterError(error, acknowledgement: acknowledgement)
    }

    func showDownloadInitiated(cancellation: @escaping () -> Void) {
        inner.showDownloadInitiated(cancellation: cancellation)
    }

    func showDownloadDidReceiveExpectedContentLength(_ expectedContentLength: UInt64) {
        inner.showDownloadDidReceiveExpectedContentLength(expectedContentLength)
    }

    func showDownloadDidReceiveData(ofLength length: UInt64) {
        inner.showDownloadDidReceiveData(ofLength: length)
    }

    func showExtractionReceivedProgress(_ progress: Double) {
        inner.showExtractionReceivedProgress(progress)
    }

    func showInstallingUpdate(withApplicationTerminated applicationTerminated: Bool,
                              retryTerminatingApplication: @escaping () -> Void) {
        inner.showInstallingUpdate(withApplicationTerminated: applicationTerminated,
                                   retryTerminatingApplication: retryTerminatingApplication)
    }

    func showUpdateInstalledAndRelaunched(_ relaunched: Bool, acknowledgement: @escaping () -> Void) {
        inner.showUpdateInstalledAndRelaunched(relaunched, acknowledgement: acknowledgement)
    }

    func showUpdateInFocus() {
        inner.showUpdateInFocus?()
    }

    func dismissUpdateInstallation() {
        inner.dismissUpdateInstallation()
    }
}

extension UpdateStage {
    init(_ stage: SPUUserUpdateStage) {
        switch stage {
        case .notDownloaded: self = .notDownloaded
        case .downloaded: self = .downloaded
        case .installing: self = .installing
        @unknown default: self = .installing // the cautious reading: treat as armed
        }
    }
}

extension UpdateChoice {
    init(_ choice: SPUUserUpdateChoice) {
        switch choice {
        case .install: self = .install
        case .skip: self = .skip
        case .dismiss: self = .dismiss
        @unknown default: self = .dismiss
        }
    }

    var sparkle: SPUUserUpdateChoice {
        switch self {
        case .install: return .install
        case .skip: return .skip
        case .dismiss: return .dismiss
        }
    }
}
