use super::catalog::{ReloadOutcome, ZoneCatalog, ZoneLoadError};
use parking_lot::RwLock;
use std::path::PathBuf;
use std::sync::Arc;

/// Shared entry point for every runtime zone reload, regardless of trigger.
///
/// The control socket's explicit `reload-zones` command and the SIGHUP
/// handler both call [`ZoneReloader::reload`], so they share one code path
/// and one set of all-or-nothing failure semantics. The configured zone
/// directory is held behind a lock only long enough to clone the path; the
/// reload itself is serialized inside [`ZoneCatalog`].
#[derive(Clone)]
pub struct ZoneReloader {
    inner: Arc<Inner>,
}

struct Inner {
    catalog: ZoneCatalog,
    directory: RwLock<PathBuf>,
}

impl ZoneReloader {
    pub fn new(catalog: ZoneCatalog, directory: PathBuf) -> Self {
        Self {
            inner: Arc::new(Inner {
                catalog,
                directory: RwLock::new(directory),
            }),
        }
    }

    /// Reload every zone file in the configured directory.
    ///
    /// See [`ZoneCatalog::reload_directory`]: either a complete new
    /// generation is published, or the previously served generation remains
    /// untouched and the failing zone is named in the error.
    pub fn reload(&self) -> Result<ReloadOutcome, ZoneLoadError> {
        let directory = self.inner.directory.read().clone();
        self.inner.catalog.reload_directory(&directory)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::protocol::name::DnsName;
    use crate::protocol::rdata::RData;
    use crate::protocol::record::RecordType;

    fn zone_body(origin: &str, ip: &str) -> String {
        format!(
            "$TTL 3600\n\
             @ IN SOA ns1.{0}. admin.{0}. 1 3600 900 604800 300\n\
             @ IN NS ns1.{0}.\n\
             @ IN A {1}\n\
             ns1 IN A 192.0.2.1\n",
            origin, ip
        )
    }

    fn tempdir(tag: &str) -> PathBuf {
        let p = std::env::temp_dir().join(format!(
            "rdns-reloader-test-{tag}-{}",
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        std::fs::create_dir_all(&p).unwrap();
        p
    }

    #[test]
    fn reload_path_is_shared_and_atomic() {
        let dir = tempdir("shared");
        std::fs::write(
            dir.join("example.com.zone"),
            zone_body("example.com", "1.1.1.1"),
        )
        .unwrap();

        let catalog = ZoneCatalog::new();
        let reloader = ZoneReloader::new(catalog.clone(), dir.clone());

        let outcome = reloader.reload().expect("initial reload");
        assert_eq!(outcome.zones_loaded, 1);
        assert_eq!(catalog.zone_count(), 1);

        // The reloader and the query-side catalog are the same store.
        std::fs::write(
            dir.join("example.com.zone"),
            zone_body("example.com", "2.2.2.2"),
        )
        .unwrap();
        reloader.reload().expect("second reload");

        let zone = catalog
            .find_zone(&DnsName::from_str("example.com").unwrap())
            .unwrap();
        let rr = zone
            .lookup(&DnsName::from_str("example.com").unwrap(), RecordType::A)
            .unwrap();
        match &rr.records.first().unwrap().rdata {
            RData::A(ip) => assert_eq!(*ip, "2.2.2.2".parse::<std::net::Ipv4Addr>().unwrap()),
            other => panic!("expected A record, got {other:?}"),
        }

        // A broken file fails through the same path and names the zone.
        std::fs::write(dir.join("example.com.zone"), "not a zone file at all\n").unwrap();
        let err = reloader.reload().expect_err("must fail");
        assert!(err.zone.contains("example.com"));
        assert_eq!(catalog.zone_count(), 1, "old generation stays published");

        std::fs::remove_dir_all(dir).ok();
    }
}
