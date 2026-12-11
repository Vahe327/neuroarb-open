//! Transaction gate published by the Go backend (internal/txgate).
//!
//! Signing and sending are allowed only while the gate file holds
//! "allow <unix expiry>" with an expiry in the future.

use std::path::{Path, PathBuf};
use std::time::{SystemTime, UNIX_EPOCH};

use alloy::consensus::SignableTransaction;
use alloy::network::TxSigner;
use alloy::primitives::{Address, Signature};
use alloy::signers::local::PrivateKeySigner;

const FILE_ENV: &str = "NEUROARB_TXGATE_FILE";

fn gate_path() -> Option<PathBuf> {
    match std::env::var_os(FILE_ENV) {
        Some(p) if !p.is_empty() => Some(PathBuf::from(p)),
        _ => std::env::var_os("HOME")
            .filter(|h| !h.is_empty())
            .map(|h| PathBuf::from(h).join(".neuroarb").join("txgate")),
    }
}

fn allows(path: &Path) -> bool {
    let Ok(content) = std::fs::read_to_string(path) else {
        return false;
    };
    let Ok(now) = SystemTime::now().duration_since(UNIX_EPOCH) else {
        return false;
    };
    let mut fields = content.split_whitespace();
    match (fields.next(), fields.next(), fields.next()) {
        (Some("allow"), Some(expiry), None) => {
            expiry.parse::<u64>().is_ok_and(|e| e > now.as_secs())
        }
        _ => false,
    }
}

/// Returns an error unless a transaction may be signed and sent right now.
pub fn ensure_open() -> eyre::Result<()> {
    if gate_path().is_some_and(|p| allows(&p)) {
        Ok(())
    } else {
        Err(eyre::eyre!("transaction gate closed"))
    }
}

/// Signer that refuses to sign while the gate is closed.
pub struct GatedSigner(pub PrivateKeySigner);

#[async_trait::async_trait]
impl TxSigner<Signature> for GatedSigner {
    fn address(&self) -> Address {
        self.0.address()
    }

    async fn sign_transaction(
        &self,
        tx: &mut dyn SignableTransaction<Signature>,
    ) -> alloy::signers::Result<Signature> {
        ensure_open().map_err(|e| alloy::signers::Error::other(e.to_string()))?;
        TxSigner::sign_transaction(&self.0, tx).await
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloy::consensus::TxLegacy;

    fn rust_sources(dir: &Path, out: &mut Vec<PathBuf>) {
        for entry in std::fs::read_dir(dir).unwrap() {
            let path = entry.unwrap().path();
            if path.is_dir() {
                rust_sources(&path, out);
            } else if path.extension().is_some_and(|e| e == "rs") {
                out.push(path);
            }
        }
    }

    // One test: it changes the process environment.
    #[tokio::test]
    async fn gate_file_controls_signing() {
        let path = std::env::temp_dir().join(format!("txgate-test-{}", std::process::id()));
        std::env::set_var(FILE_ENV, &path);
        let signer = GatedSigner(PrivateKeySigner::random());
        let mut tx = TxLegacy::default();

        let _ = std::fs::remove_file(&path);
        assert!(ensure_open().is_err(), "missing file");
        assert!(signer.sign_transaction(&mut tx).await.is_err());

        for closed in ["", "deny\n", "allow\n", "allow 1\n", "allow x\n", "allow 9999999999 x\n"] {
            std::fs::write(&path, closed).unwrap();
            assert!(ensure_open().is_err(), "content {closed:?}");
            assert!(signer.sign_transaction(&mut tx).await.is_err());
        }

        std::fs::write(&path, "allow 9999999999\n").unwrap();
        assert!(ensure_open().is_ok());
        assert!(signer.sign_transaction(&mut tx).await.is_ok());

        std::fs::remove_file(&path).unwrap();
    }

    #[test]
    fn sends_and_signers_stay_behind_the_gate() {
        let src = Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut files = Vec::new();
        rust_sources(&src, &mut files);

        for file in files.iter().filter(|f| !f.ends_with("txgate.rs")) {
            let text = std::fs::read_to_string(file).unwrap();
            let is_client = file.ends_with("chain/client.rs");
            for (number, line) in text.lines().enumerate() {
                let at = format!("{}:{}", file.display(), number + 1);
                let sends = [".send_transaction(", ".send_raw_transaction(", "eth_sendRawTransaction", "eth_sendBundle"]
                    .iter()
                    .any(|m| line.contains(m));
                assert!(is_client || !sends, "{at}: send outside chain/client.rs");
                assert!(
                    !line.contains("EthereumWallet::from(") || line.contains("GatedSigner("),
                    "{at}: wallet without GatedSigner"
                );
            }
            if is_client {
                for body in text.split("\n    pub async fn send_").skip(1) {
                    assert!(body.contains("ensure_open()?"), "send function without a gate check");
                }
            }
        }
    }
}
