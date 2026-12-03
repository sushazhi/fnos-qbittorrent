//! TCP port availability probe using an actual bind.

use std::io::{ErrorKind, Result as IoResult};
use std::net::TcpListener;

pub const EXIT_FREE: i32 = 0;
pub const EXIT_IN_USE: i32 = 1;
pub const EXIT_OTHER: i32 = 2;

/// Probe whether `addr:port` can be bound.
///
/// The listener is dropped before returning, so a successful probe does not
/// reserve the port. Callers must still handle a bind race during startup.
pub fn probe(addr: &str, port: u16) -> IoResult<()> {
    TcpListener::bind((addr, port)).map(|_listener| ())
}

/// Map a bind probe to the gateway CLI exit codes.
pub fn run(addr: &str, port: u16) -> i32 {
    match probe(addr, port) {
        Ok(()) => EXIT_FREE,
        Err(error) if error.kind() == ErrorKind::AddrInUse => EXIT_IN_USE,
        Err(_) => EXIT_OTHER,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::net::{IpAddr, Ipv4Addr, SocketAddr};

    #[test]
    fn reports_an_occupied_port() {
        let listener = TcpListener::bind(SocketAddr::new(IpAddr::V4(Ipv4Addr::LOCALHOST), 0))
            .expect("bind test listener");
        let address = listener.local_addr().expect("listener address");

        assert_eq!(run("127.0.0.1", address.port()), EXIT_IN_USE);
    }

    #[test]
    fn reports_a_free_port() {
        let address = {
            let listener = TcpListener::bind(SocketAddr::new(IpAddr::V4(Ipv4Addr::LOCALHOST), 0))
                .expect("bind test listener");
            listener.local_addr().expect("listener address")
        };

        assert_eq!(run("127.0.0.1", address.port()), EXIT_FREE);
    }

    #[test]
    fn reports_other_bind_errors() {
        assert_eq!(run("256.256.256.256", 8080), EXIT_OTHER);
    }
}
