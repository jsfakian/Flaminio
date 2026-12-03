//! The supported volume geometry and conservative full-metadata-reply budget.

pub const BLOCK_BYTES: u64 = 4096;
pub const MIN_CHUNK_BYTES: u64 = 1 << 20;
pub const MAX_CHUNK_BYTES: u64 = 1 << 30;
pub const MAX_CHUNKS: u64 = 1 << 16;
pub const METADATA_BYTES: u64 = 4 << 20;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Geometry {
    pub chunks: u32,
    pub blocks_per_chunk: u32,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct GeometryError(pub &'static str);

impl std::fmt::Display for GeometryError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(self.0)
    }
}

impl std::error::Error for GeometryError {}

/// Checks the scalar envelope carried by a replica Hello, which has no replication factor.
pub fn validate_scalar(size: u64, chunk_size: u64) -> Result<Geometry, GeometryError> {
    if !(MIN_CHUNK_BYTES..=MAX_CHUNK_BYTES).contains(&chunk_size) || !chunk_size.is_power_of_two() {
        return Err(GeometryError(
            "chunk size must be a power of two from 1 MiB through 1 GiB",
        ));
    }
    if size == 0 || !size.is_multiple_of(chunk_size) {
        return Err(GeometryError(
            "volume size must be a positive whole number of chunks",
        ));
    }
    let chunks = size / chunk_size;
    if chunks > MAX_CHUNKS {
        return Err(GeometryError("volume exceeds the 65,536 chunk limit"));
    }
    Ok(Geometry {
        chunks: u32::try_from(chunks).map_err(|_| GeometryError("chunk count overflow"))?,
        blocks_per_chunk: u32::try_from(chunk_size / BLOCK_BYTES)
            .map_err(|_| GeometryError("block count overflow"))?,
    })
}

/// Worst metadata size, including permanent use authority and temporary move membership.
pub fn metadata_bound(chunks: u64, replicas: u32) -> Result<u64, GeometryError> {
    if !(1..=5).contains(&replicas) {
        return Err(GeometryError("replication factor must be from 1 through 5"));
    }
    chunks
        .checked_mul(288 + 264 * (u64::from(replicas) + 1))
        .and_then(|bytes| bytes.checked_add(3072))
        .ok_or(GeometryError("metadata size overflow"))
}

/// Admission shared by metadata and targets; session-only validation uses `validate_scalar`.
pub fn validate(
    size: u64,
    chunk_size: u64,
    replicas: u32,
    min_isr: u32,
) -> Result<Geometry, GeometryError> {
    let geometry = validate_scalar(size, chunk_size)?;
    let bytes = metadata_bound(u64::from(geometry.chunks), replicas)?;
    if min_isr == 0 || min_isr > replicas {
        return Err(GeometryError(
            "minimum ISR must be from 1 through the replication factor",
        ));
    }
    if bytes > METADATA_BYTES {
        return Err(GeometryError(
            "volume exceeds the 4 MiB metadata reply budget",
        ));
    }
    Ok(geometry)
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde::Deserialize;

    #[derive(Deserialize)]
    struct Vectors {
        version: u32,
        cases: Vec<Vector>,
    }

    #[derive(Deserialize)]
    struct Vector {
        id: String,
        size_bytes: String,
        chunk_bytes: String,
        chunks: String,
        replicas: u32,
        min_isr: u32,
        scalar_ok: bool,
        admission_ok: bool,
    }

    #[test]
    fn shared_vectors() {
        let vectors: Vectors =
            serde_json::from_str(include_str!("../../../../meta/testdata/geometry-v1.json"))
                .unwrap();
        assert_eq!(vectors.version, 1);
        assert!(!vectors.cases.is_empty());
        for v in vectors.cases {
            let size = v.size_bytes.parse().unwrap();
            let chunk = v.chunk_bytes.parse().unwrap();
            let scalar = validate_scalar(size, chunk);
            assert_eq!(scalar.is_ok(), v.scalar_ok, "{}", v.id);
            assert_eq!(
                validate(size, chunk, v.replicas, v.min_isr).is_ok(),
                v.admission_ok,
                "{}",
                v.id
            );
            if let Ok(shape) = scalar {
                assert_eq!(u64::from(shape.chunks), v.chunks.parse::<u64>().unwrap());
                assert_eq!(u64::from(shape.blocks_per_chunk), chunk / BLOCK_BYTES);
                assert_eq!(u64::from(shape.chunks) * chunk, size);
            }
        }
    }

    #[test]
    fn checked_bound_and_narrowing_at_every_chunk_size() {
        for power in 20..=30 {
            let chunk = 1u64 << power;
            let shape = validate_scalar(MAX_CHUNKS * chunk, chunk).unwrap();
            assert_eq!(shape.chunks, 65_536);
            assert_eq!(shape.blocks_per_chunk, 1u32 << (power - 12));
            assert!(validate_scalar((MAX_CHUNKS + 1) * chunk, chunk).is_err());
        }
        for rf in 1..=5 {
            assert!(metadata_bound(u64::MAX, rf).is_err());
        }
        for rf in [0, 6, u32::MAX] {
            assert!(metadata_bound(0, rf).is_err());
            assert!(metadata_bound(u64::MAX, rf).is_err());
        }
    }
}

#[cfg(test)]
mod initialization_budget_tests {
    use super::*;

    #[test]
    fn initialization_budget_caps_and_prior_maxima_at_every_chunk_size() {
        for (rf, n, one, bound, next) in [
            (1, 5136, 3888, 4194048, 4194864),
            (2, 3880, 4152, 4193472, 4194552),
            (3, 3118, 4416, 4193664, 4195008),
            (4, 2606, 4680, 4193520, 4195128),
            (5, 2238, 4944, 4192608, 4194480),
        ] {
            for (chunks, expected) in [(1, one), (n, bound), (n + 1, next)] {
                assert_eq!(metadata_bound(chunks, rf).unwrap(), expected);
            }
            assert!(bound <= 4194304 && next > 4194304);
            for power in 20..=30 {
                let chunk = 1u64 << power;
                for min_isr in [1, rf] {
                    let g = validate(n * chunk, chunk, rf, min_isr).unwrap();
                    assert_eq!(u64::from(g.chunks), n);
                    assert_eq!(u64::from(g.blocks_per_chunk), chunk / 4096);
                    assert!(validate((n + 1) * chunk, chunk, rf, min_isr).is_err());
                }
                assert_eq!(
                    u64::from(validate_scalar((n + 1) * chunk, chunk).unwrap().chunks),
                    n + 1
                );
                assert_eq!(validate_scalar(65536 * chunk, chunk).unwrap().chunks, 65536);
            }
        }
    }
}
