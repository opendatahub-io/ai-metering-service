mod client;
mod keys;
mod redis;
mod utils;

pub use client::{AdmissionClient, AdmissionResult};
pub use keys::{build_admission_keys, AdmissionKeys};
pub use redis::RedisKVStore;

use async_trait::async_trait;
use std::collections::HashMap;

pub struct Subject {
    pub kind: String,
    pub id: String,
}

pub struct Identity {
    pub tenant: String,
    pub subjects: Vec<Subject>,
}

/// One resource the caller wants to use, as label-like string pairs. The Go
/// service's api.UsageRecord.Resource has the same shape.
pub type Resource<'a> = HashMap<&'a str, &'a str>;

#[derive(Debug, thiserror::Error)]
pub enum AdmissionError {
    #[error("backend error: {0}")]
    Backend(String),
    #[error("timeout")]
    Timeout,
    #[error("unavailable: {0}")]
    Unavailable(String),
    #[error("corrupt flag: key={key} value={value}")]
    CorruptState { key: String, value: String },
}

#[async_trait]
pub trait KVStore {
    async fn get(&self, keys: &[String]) -> Result<Vec<Option<String>>, AdmissionError>;
}
