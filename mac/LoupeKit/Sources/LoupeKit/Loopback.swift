import Foundation

/// Why `port` on loopback is taken, or nil when nothing listens there. Both
/// families are asked: macOS lets an IPv4 listener bind beside an IPv6
/// dual-stack one on the same port.
func portTaken(_ port: UInt16) -> String? {
    if connects(family: AF_INET, port: port) { return "something already listens on 127.0.0.1:\(port)" }
    if connects(family: AF_INET6, port: port) { return "something already listens on [::1]:\(port)" }
    return nil
}

/// Whether a TCP connect to loopback `port` succeeds. Loopback answers or
/// refuses at once, so a blocking connect needs no timeout.
func connects(family: Int32, port: UInt16) -> Bool {
    let s = socket(family, SOCK_STREAM, 0)
    guard s >= 0 else { return false }
    defer { close(s) }
    if family == AF_INET {
        var a = sockaddr_in()
        a.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        a.sin_family = sa_family_t(AF_INET)
        a.sin_port = in_port_t(port).bigEndian
        a.sin_addr.s_addr = in_addr_t(0x7f00_0001).bigEndian
        return withUnsafePointer(to: &a) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { connect(s, $0, socklen_t(MemoryLayout<sockaddr_in>.size)) == 0 }
        }
    }
    var a = sockaddr_in6()
    a.sin6_len = UInt8(MemoryLayout<sockaddr_in6>.size)
    a.sin6_family = sa_family_t(AF_INET6)
    a.sin6_port = in_port_t(port).bigEndian
    a.sin6_addr = in6addr_loopback
    return withUnsafePointer(to: &a) {
        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { connect(s, $0, socklen_t(MemoryLayout<sockaddr_in6>.size)) == 0 }
    }
}
