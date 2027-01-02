use std::net::{SocketAddr, UdpSocket};
use std::sync::Arc;
use std::time::Duration;

use quinn::congestion::BbrConfig;
use quinn::crypto::rustls::QuicClientConfig;
use quinn::{ConnectionError, Endpoint, EndpointConfig, ReadError, TransportConfig, WriteError};

use super::{Receiver, SendIo, Wire};
use crate::error::{Error, Fault};
use crate::ident::Peer;

const PUSHED: u32 = 512; // screen frames under way at once
const MIB: u32 = 1 << 20;

#[derive(Clone)]
pub(crate) struct Conn {
    conn: quinn::Connection,
    endpoint: Endpoint,
}

/// Connects over UDP. It returns at once when a session ticket allows early
/// data, and the connection is then not confirmed yet.
pub(crate) async fn dial_quic(
    host: &str,
    port: u16,
    (tls, peer): (rustls::ClientConfig, Arc<Peer>),
    idle: Duration,
) -> Result<super::Conn, Fault> {
    let lost = |e: &dyn std::fmt::Display| Fault::Lost(format!("{host}: {e}"));
    let all: Vec<SocketAddr> = tokio::net::lookup_host((host, port)).await.map_err(|e| lost(&e))?.collect();
    let to = all.iter().find(|a| a.is_ipv4()).or(all.first()).ok_or_else(|| lost(&"no such host"))?;
    let endpoint = bind(to).map_err(|e| lost(&e))?;
    let early = tls.enable_early_data;
    let tls = QuicClientConfig::try_from(tls).map_err(|e| Fault::Final(Error::refuse("internal", e.to_string())))?;
    let mut conf = quinn::ClientConfig::new(Arc::new(tls));
    conf.transport_config(Arc::new(transport(idle)));
    let mut dialling = endpoint.connect_with(conf, *to, "access").map_err(|e| lost(&e))?;
    if early {
        match dialling.into_0rtt() {
            Ok((conn, answered)) => {
                let made = super::Conn::new(Wire::Quic(Conn { conn: conn.clone(), endpoint }), peer, false);
                let weak = Arc::downgrade(&made.0);
                tokio::spawn(async move {
                    answered.await;
                    if let (None, Some(c)) = (conn.close_reason(), weak.upgrade()) {
                        super::Conn(c).confirm();
                    }
                });
                return Ok(made);
            }
            Err(d) => dialling = d,
        }
    }
    match dialling.await {
        Ok(conn) => Ok(super::Conn::new(Wire::Quic(Conn { conn, endpoint }), peer, true)),
        Err(e) => Err(lost(&e)),
    }
}

/// Every connection has its own socket, so that a new one also takes a new path.
fn bind(to: &SocketAddr) -> std::io::Result<Endpoint> {
    let any = if to.is_ipv4() { "0.0.0.0:0" } else { "[::]:0" };
    let socket = UdpSocket::bind(any)?;
    // A fast link fills the usual buffers between two wakeups. The system may
    // grant less, which only costs speed.
    let s = socket2::SockRef::from(&socket);
    s.set_recv_buffer_size(4 << 20).ok();
    s.set_send_buffer_size(4 << 20).ok();
    Endpoint::new(EndpointConfig::default(), None, socket, Arc::new(quinn::TokioRuntime))
}

fn transport(idle: Duration) -> TransportConfig {
    let mut t = TransportConfig::default();
    t.max_concurrent_bidi_streams(0u32.into())
        .max_concurrent_uni_streams(PUSHED.into())
        // A path that is both fast and long has many bytes under way.
        .stream_receive_window((16 * MIB).into())
        .receive_window((24 * MIB).into())
        .send_window(u64::from(16 * MIB))
        .congestion_controller_factory(Arc::new(BbrConfig::default()))
        .initial_mtu(1200) // tunnels often have an MTU of 1280
        .keep_alive_interval(Some((idle / 4).min(Duration::from_secs(10))))
        .max_idle_timeout(idle.try_into().ok());
    t
}

impl Conn {
    pub(super) async fn open(&self) -> Result<(SendIo, Receiver), Fault> {
        let (tx, rx) = self.conn.open_bi().await.map_err(gone)?;
        Ok((SendIo::Quic(tx), Receiver::Quic(rx)))
    }

    pub(super) async fn pushed(&self) -> Option<Receiver> {
        self.conn.accept_uni().await.ok().map(Receiver::Quic)
    }

    pub(super) fn datagram(&self, b: Vec<u8>) -> bool {
        self.conn.send_datagram(b.into()).is_ok()
    }

    pub(super) async fn next_datagram(&self) -> Option<Vec<u8>> {
        self.conn.read_datagram().await.ok().map(|b| b.to_vec())
    }

    pub(super) fn close(&self) {
        self.conn.close(0u32.into(), b"");
    }

    pub(super) async fn idle(&self) {
        tokio::time::timeout(Duration::from_millis(500), self.endpoint.wait_idle()).await.ok();
    }

    pub(super) fn is_open(&self) -> bool {
        self.conn.close_reason().is_none()
    }

    pub(super) async fn closed(&self) {
        self.conn.closed().await;
    }

    pub(super) fn rtt(&self) -> Duration {
        self.conn.rtt()
    }

    pub(super) fn exporter(&self) -> Option<[u8; 32]> {
        let mut b = [0; 32];
        self.conn.export_keying_material(&mut b, super::EXPORTER, b"").ok().map(|()| b)
    }
}

fn gone(e: ConnectionError) -> Fault {
    Fault::Lost(e.to_string())
}

pub(super) async fn write(s: &mut quinn::SendStream, b: &[u8]) -> Result<(), Fault> {
    s.write_all(b).await.map_err(|e| match e {
        WriteError::ConnectionLost(e) => gone(e),
        WriteError::ZeroRttRejected => Fault::Rejected,
        WriteError::Stopped(_) | WriteError::ClosedStream => Fault::Reset(e.to_string()),
    })
}

pub(super) async fn read(s: &mut quinn::RecvStream, b: &mut [u8]) -> Result<usize, Fault> {
    match s.read(b).await {
        Ok(n) => Ok(n.unwrap_or(0)),
        Err(ReadError::ConnectionLost(e)) => Err(gone(e)),
        Err(ReadError::ZeroRttRejected) => Err(Fault::Rejected),
        Err(e) => Err(Fault::Reset(e.to_string())),
    }
}
