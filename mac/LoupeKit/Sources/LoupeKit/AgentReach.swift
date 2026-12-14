import Foundation

/// Why the agent keeps loupe on loopback before it looks for a tailnet
/// certificate.
enum AgentReach: Equatable {
    /// Turned off in Handset or Loupe, or the migration couldn't tell.
    case turnedOff
    /// The Handset migration couldn't settle tls/ this start and loupe's
    /// directory has none. Issuing a certificate now would create tls/ and
    /// the migration would keep it over Handset's, so loupe stays on
    /// loopback until the copy settles. A tls/ already in place is kept by
    /// the migration whatever happens, so it doesn't hold anything.
    case migrationPending

    static func hold(loopbackFlag: Presence, tls: Presence, migration: Migration.Result) -> AgentReach? {
        if loopbackFlag != .missing || migration.loopbackUncertain { return .turnedOff }
        if migration.pending("tls") && tls != .present { return .migrationPending }
        return nil
    }
}
