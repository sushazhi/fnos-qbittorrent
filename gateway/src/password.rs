//! qBittorrent-compatible password hashing.

use base64::{Engine as _, engine::general_purpose::STANDARD};
use pbkdf2::pbkdf2_hmac;
use rand::{RngCore, rngs::OsRng};
use sha2::Sha512;
use subtle::ConstantTimeEq;

pub const PBKDF2_ITERATIONS: u32 = 100_000;
pub const SALT_BYTES: usize = 12;
pub const DK_LEN: usize = 64;
const PREFIX: &str = "@ByteArray(";

/// Generate a qBittorrent 5.x password hash.
pub fn generate_hash(password: &str) -> String {
    let mut salt = [0_u8; SALT_BYTES];
    OsRng.fill_bytes(&mut salt);

    let mut derived_key = [0_u8; DK_LEN];
    pbkdf2_hmac::<Sha512>(
        password.as_bytes(),
        &salt,
        PBKDF2_ITERATIONS,
        &mut derived_key,
    );

    format!(
        "{PREFIX}{}:{})",
        STANDARD.encode(salt),
        STANDARD.encode(derived_key)
    )
}

/// Compatibility alias for the original module interface.
pub fn generate(password: &str) -> String {
    generate_hash(password)
}

/// Verify a password against a qBittorrent password hash.
///
/// Malformed hashes fail closed. The derived key comparison is constant-time.
pub fn verify_password(password: &str, stored: &str) -> bool {
    let Some(inner) = stored
        .strip_prefix(PREFIX)
        .and_then(|value| value.strip_suffix(')'))
    else {
        return false;
    };
    let Some((salt_encoded, hash_encoded)) = inner.split_once(':') else {
        return false;
    };

    let Ok(salt) = STANDARD.decode(salt_encoded) else {
        return false;
    };
    let Ok(expected) = STANDARD.decode(hash_encoded) else {
        return false;
    };
    if salt.len() != SALT_BYTES || expected.len() != DK_LEN {
        return false;
    }

    let mut derived_key = [0_u8; DK_LEN];
    pbkdf2_hmac::<Sha512>(
        password.as_bytes(),
        &salt,
        PBKDF2_ITERATIONS,
        &mut derived_key,
    );
    derived_key.ct_eq(&expected).into()
}

/// Compatibility alias for the original module interface.
pub fn verify(password: &str, stored: &str) -> bool {
    verify_password(password, stored)
}

/// Remove only trailing CR/LF characters, preserving intentional spaces and tabs.
pub fn strip_trailing_newlines(input: &str) -> &str {
    input.trim_end_matches(['\r', '\n'])
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn generate_uses_qbittorrent_format_and_parameters() {
        let hash = generate("correct horse battery staple");
        assert!(hash.starts_with(PREFIX));
        assert!(hash.ends_with(')'));

        let inner = hash
            .strip_prefix(PREFIX)
            .unwrap()
            .strip_suffix(')')
            .unwrap();
        let (salt, derived_key) = inner.split_once(':').unwrap();
        assert_eq!(STANDARD.decode(salt).unwrap().len(), SALT_BYTES);
        assert_eq!(STANDARD.decode(derived_key).unwrap().len(), DK_LEN);
        assert!(verify("correct horse battery staple", &hash));
        assert!(!verify("wrong password", &hash));
    }

    #[test]
    fn generate_uses_a_fresh_salt() {
        assert_ne!(generate("same password"), generate("same password"));
    }

    #[test]
    fn verify_rejects_malformed_hashes() {
        let malformed = [
            String::new(),
            "@ByteArray()".to_string(),
            "@ByteArray(abc)".to_string(),
            "@ByteArray(:)".to_string(),
            "@ByteArray(!!!!:!!!!)".to_string(),
            "@ByteArray(YWJj:ZGVm)".to_string(),
            "@ByteArray(YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXphYmNkZWY=:YWJj)".to_string(),
            "@ByteArray(YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXphYmNkZWY=:AAAA)".to_string(),
        ];
        for hash in malformed {
            assert!(
                !verify("password", &hash),
                "accepted malformed hash: {hash}"
            );
        }
    }

    #[test]
    fn stdin_cleanup_preserves_spaces_and_tabs() {
        assert_eq!(strip_trailing_newlines("  secret\t\r\n"), "  secret\t");
        assert_eq!(strip_trailing_newlines("secret\n\n"), "secret");
        assert_eq!(strip_trailing_newlines("secret"), "secret");
    }
}
