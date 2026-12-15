//! Operation-specific FLCI initialization tickets. These are never replica capabilities,
//! process handoffs or the one-shot permission to run a formatting tool.

use flaminio_repl::initialization::{Profile, valid_id, valid_operation};

use crate::token::TokenKey;

const SIGNATURE_LEN: usize = 64;
/// Maximum FLCI version 1 length, including both 128-byte IDs and the signature.
pub const MAX_LEN: usize = 4 + 1 + 2 + 128 + 8 + 8 + 2 + 128 + 16 + 1 + SIGNATURE_LEN;
const MIN_LEN: usize = MAX_LEN - 2 * 127;

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Claims {
    pub volume: String,
    pub first_epoch: u64,
    pub epoch: u64,
    pub node: String,
    pub operation: String,
    pub profile: Profile,
}

#[derive(Debug, thiserror::Error, PartialEq, Eq)]
pub enum Error {
    #[error("invalid initialization ticket")]
    Invalid,
}

/// Only successful signature and exact-encoding verification can construct this proof.
/// It contains no ticket bytes. Admission must additionally check authoritative use state,
/// the current process's purpose-2 handoff and all epoch/session lifetime fences.
#[derive(Debug, Clone)]
pub struct VerifiedInitialization {
    claims: Claims,
}

impl VerifiedInitialization {
    pub fn claims(&self) -> &Claims {
        &self.claims
    }

    /// Compare to the authenticated local node and the current metadata operation. A
    /// signature alone does not establish that the operation is still Reserved/Started.
    pub fn matches_operation(
        &self,
        volume: &str,
        first_epoch: u64,
        epoch: u64,
        node: &str,
        operation: &str,
        profile: Profile,
    ) -> bool {
        self.claims.volume == volume
            && self.claims.first_epoch == first_epoch
            && self.claims.epoch == epoch
            && self.claims.node == node
            && self.claims.operation == operation
            && self.claims.profile == profile
    }
}

impl TokenKey {
    /// Check the bounded, exact FLCI version 1 body and its metadata Ed25519 signature.
    /// No timestamp grants authority: current incarnation/epoch/operation checks belong
    /// to admission, before target allocation or replica sessions.
    pub fn verify_initialization(&self, ticket: &[u8]) -> Result<VerifiedInitialization, Error> {
        if !(MIN_LEN..=MAX_LEN).contains(&ticket.len()) {
            return Err(Error::Invalid);
        }
        let (body, signature) = ticket.split_at(ticket.len() - SIGNATURE_LEN);
        self.verify_signature(body, signature)
            .map_err(|_| Error::Invalid)?;
        Ok(VerifiedInitialization {
            claims: parse(body)?,
        })
    }
}

fn take<'a>(input: &mut &'a [u8], length: usize) -> Result<&'a [u8], Error> {
    if input.len() < length {
        return Err(Error::Invalid);
    }
    let (value, rest) = input.split_at(length);
    *input = rest;
    Ok(value)
}

fn u16_be(input: &mut &[u8]) -> Result<u16, Error> {
    let bytes = take(input, 2)?;
    Ok(u16::from_be_bytes([bytes[0], bytes[1]]))
}

fn u64_be(input: &mut &[u8]) -> Result<u64, Error> {
    let bytes = take(input, 8)?;
    Ok(u64::from_be_bytes([
        bytes[0], bytes[1], bytes[2], bytes[3], bytes[4], bytes[5], bytes[6], bytes[7],
    ]))
}

fn id(input: &mut &[u8]) -> Result<String, Error> {
    let length = usize::from(u16_be(input)?);
    if !(1..=128).contains(&length) {
        return Err(Error::Invalid);
    }
    let id = std::str::from_utf8(take(input, length)?).map_err(|_| Error::Invalid)?;
    if !valid_id(id) {
        return Err(Error::Invalid);
    }
    Ok(id.to_owned())
}

fn parse(mut body: &[u8]) -> Result<Claims, Error> {
    if take(&mut body, 4)? != b"FLCI" || take(&mut body, 1)? != [1] {
        return Err(Error::Invalid);
    }
    let volume = id(&mut body)?;
    let first_epoch = u64_be(&mut body)?;
    let epoch = u64_be(&mut body)?;
    if first_epoch == 0 || first_epoch >= epoch {
        return Err(Error::Invalid);
    }
    let node = id(&mut body)?;
    let uuid = take(&mut body, 16)?;
    if uuid[6] >> 4 != 4 || uuid[8] & 0xc0 != 0x80 {
        return Err(Error::Invalid);
    }
    let operation = format!(
        "{:02x}{:02x}{:02x}{:02x}-{:02x}{:02x}-{:02x}{:02x}-{:02x}{:02x}-{:02x}{:02x}{:02x}{:02x}{:02x}{:02x}",
        uuid[0],
        uuid[1],
        uuid[2],
        uuid[3],
        uuid[4],
        uuid[5],
        uuid[6],
        uuid[7],
        uuid[8],
        uuid[9],
        uuid[10],
        uuid[11],
        uuid[12],
        uuid[13],
        uuid[14],
        uuid[15]
    );
    if !valid_operation(&operation)
        || take(&mut body, 1)? != [Profile::Ext4 as u8]
        || !body.is_empty()
    {
        return Err(Error::Invalid);
    }
    Ok(Claims {
        volume,
        first_epoch,
        epoch,
        node,
        operation,
        profile: Profile::Ext4,
    })
}
