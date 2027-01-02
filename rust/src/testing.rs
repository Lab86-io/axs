//! Helpers for unit tests.

use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::time::Duration;

use quinn::crypto::rustls::QuicServerConfig;

use crate::{Address, Client, Identity, Options, Transport, wire};

/// A folder that is removed at the end.
pub(crate) struct Dir(PathBuf);

impl Dir {
    pub(crate) fn new() -> Dir {
        let dir = std::env::temp_dir().join(format!("access-client-{}", crate::wire::new_id()));
        std::fs::create_dir(&dir).unwrap();
        Dir(dir)
    }

    pub(crate) fn path(&self) -> &Path {
        &self.0
    }
}

impl Drop for Dir {
    fn drop(&mut self) {
        std::fs::remove_dir_all(&self.0).ok();
    }
}

/// A request as a [`Fake`] host sees it.
pub(crate) struct Asked {
    /// How many requests came before.
    pub n: usize,
    pub op: String,
    pub params: serde_json::Value,
    pub conn: quinn::Connection,
    pub tx: quinn::SendStream,
    pub rx: quinn::RecvStream,
}

impl Asked {
    pub(crate) async fn frame(&mut self, kind: u8, b: &[u8]) {
        self.tx.write_all(&[&[kind][..], &(b.len() as u32).to_be_bytes(), b].concat()).await.ok();
    }

    /// Sends a screen frame on a stream of its own.
    pub(crate) async fn push(&self, frame: &[u8]) {
        let tag = self.params["tag"].as_u64().unwrap();
        let Ok(mut s) = self.conn.open_uni().await else { return };
        s.write_all(&[&tag.to_be_bytes()[..], frame].concat()).await.ok();
        s.finish().ok();
    }
}

/// A host that says whatever a test wants, over QUIC.
pub(crate) struct Fake {
    pub address: Address,
    pub requests: Arc<AtomicUsize>,
    _endpoint: quinn::Endpoint,
}

impl Fake {
    pub(crate) fn start<F: Future<Output = ()> + Send + 'static>(
        answer: impl Fn(Asked) -> F + Send + Sync + 'static,
    ) -> Fake {
        let id = Identity::generate().unwrap();
        let (cert, key) = id.certificate();
        let provider = Arc::new(rustls::crypto::aws_lc_rs::default_provider());
        let mut tls = rustls::ServerConfig::builder_with_provider(provider)
            .with_protocol_versions(&[&rustls::version::TLS13])
            .unwrap()
            .with_no_client_auth()
            .with_single_cert(vec![cert], key.into())
            .unwrap();
        tls.alpn_protocols = vec![wire::ALPN.to_vec()];
        let conf = quinn::ServerConfig::with_crypto(Arc::new(QuicServerConfig::try_from(tls).unwrap()));
        let endpoint = quinn::Endpoint::server(conf, "127.0.0.1:0".parse().unwrap()).unwrap();
        let address = Address::new(id.public_key(), &endpoint.local_addr().unwrap().to_string()).unwrap();
        let requests = Arc::new(AtomicUsize::new(0));
        let (accept, answer, count) = (endpoint.clone(), Arc::new(answer), requests.clone());
        tokio::spawn(async move {
            while let Some(incoming) = accept.accept().await {
                let (answer, count) = (answer.clone(), count.clone());
                tokio::spawn(async move {
                    let Ok(conn) = incoming.await else { return };
                    while let Ok((tx, mut rx)) = conn.accept_bi().await {
                        let mut head = [0; 5];
                        rx.read_exact(&mut head).await.unwrap();
                        let mut b = vec![0; u32::from_be_bytes([head[1], head[2], head[3], head[4]]) as usize];
                        rx.read_exact(&mut b).await.unwrap();
                        let mut r: serde_json::Value = serde_json::from_slice(&b).unwrap();
                        let (op, params) = (r["op"].as_str().unwrap().to_owned(), r["params"].take());
                        let n = count.fetch_add(1, Ordering::SeqCst);
                        tokio::spawn(answer(Asked { n, op, params, conn: conn.clone(), tx, rx }));
                    }
                });
            }
        });
        Fake { address, requests, _endpoint: endpoint }
    }

    pub(crate) fn client(&self) -> Client {
        let options =
            Options { transport: Transport::Quic, retry_for: Duration::from_millis(300), ..Options::default() };
        Client::new(Identity::generate().unwrap(), self.address.clone(), options)
    }
}
