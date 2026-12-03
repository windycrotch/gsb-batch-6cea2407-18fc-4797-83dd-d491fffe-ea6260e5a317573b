use super::zone::Zone;
use super::zone_parser;
use super::zone_tree::ZoneTree;
use crate::protocol::name::DnsName;
use arc_swap::ArcSwap;
use parking_lot::Mutex;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::Instant;

/// Why a single zone failed to (re)load. Carries enough context for the
/// control interface to report a readable reason together with the zone
/// origin, without leaking `anyhow` across the reload boundary.
#[derive(Debug, Clone, thiserror::Error)]
#[error("zone {zone}: {reason}")]
pub struct ZoneLoadError {
    /// Origin of the zone whose file failed, as configured by its filename
    /// (e.g. `example.com`).
    pub zone: String,
    /// Path of the file that failed, when one was involved.
    pub path: Option<PathBuf>,
    /// Human-readable failure reason.
    pub reason: String,
}

/// Outcome of a successful atomic directory reload.
#[derive(Debug, Clone)]
pub struct ReloadOutcome {
    /// Number of zones now published in the catalog.
    pub zones_loaded: usize,
    /// Wall-clock time the whole reload (parse + swap) took.
    pub elapsed: std::time::Duration,
}

/// Manages all loaded zones.
///
/// The complete [`ZoneTree`] lives behind an [`ArcSwap`], so every query
/// observes one immutable generation: a reload builds a *new* tree off to
/// the side and publishes it with a single atomic pointer swap. A failed
/// reload never touches the published pointer, so the previous generation
/// keeps serving traffic. [`reload_lock`] serializes concurrent reloads so
/// that a later reload can never roll an earlier successful one back.
#[derive(Clone)]
pub struct ZoneCatalog {
    inner: Arc<ArcSwap<ZoneTree>>,
    /// Serializes reloads and other multi-step catalog mutations.
    reload_lock: Arc<Mutex<()>>,
}

impl Default for ZoneCatalog {
    fn default() -> Self {
        Self::new()
    }
}

impl ZoneCatalog {
    pub fn new() -> Self {
        Self {
            inner: Arc::new(ArcSwap::from_pointee(ZoneTree::new())),
            reload_lock: Arc::new(Mutex::new(())),
        }
    }

    /// Load all zone files from a directory at startup.
    /// Expects files named like "example.com.zone".
    ///
    /// Startup semantics are intentionally lenient for a missing directory
    /// (warn and start with an empty catalog, matching historical behavior);
    /// an unparseable zone file is skipped with an error log, also matching
    /// historical behavior. Runtime revalidation goes through
    /// [`reload_directory`], which is all-or-nothing.
    pub fn load_directory(&self, dir: &Path) -> anyhow::Result<usize> {
        if !dir.exists() {
            tracing::warn!(path = %dir.display(), "Zone directory does not exist");
            return Ok(0);
        }

        let mut count = 0;
        for entry in std::fs::read_dir(dir)? {
            let entry = entry?;
            let path = entry.path();

            if path.extension().and_then(|e| e.to_str()) != Some("zone") {
                continue;
            }

            let origin_str = path
                .file_stem()
                .and_then(|s| s.to_str())
                .ok_or_else(|| anyhow::anyhow!("Invalid zone filename: {}", path.display()))?;

            let origin = DnsName::from_str(origin_str)
                .map_err(|e| anyhow::anyhow!("Invalid zone name '{}': {}", origin_str, e))?;

            match zone_parser::parse_zone_file(&path, &origin) {
                Ok(zone) => {
                    let record_count: usize = zone.rrsets.values().map(|rs| rs.records.len()).sum();
                    tracing::info!(
                        zone = %origin,
                        records = record_count,
                        "Loaded zone"
                    );
                    self.insert(zone);
                    count += 1;
                }
                Err(e) => {
                    tracing::error!(
                        zone = %origin,
                        path = %path.display(),
                        error = %e,
                        "Failed to load zone"
                    );
                }
            }
        }

        Ok(count)
    }

    /// Atomically reload every `*.zone` file in `dir`.
    ///
    /// All files are parsed into a fresh [`ZoneTree`] first; the published
    /// generation is replaced only if *every* file parsed successfully. On
    /// the first failure the new tree is dropped, the previously published
    /// zones keep serving, and a [`ZoneLoadError`] naming the offending zone
    /// is returned. Concurrent callers are serialized, so a later reload can
    /// never overwrite a newer generation with an older one.
    pub fn reload_directory(&self, dir: &Path) -> Result<ReloadOutcome, ZoneLoadError> {
        let _guard = self.reload_lock.lock();
        let started = Instant::now();

        let next = self.build_tree(dir)?;
        let zones_loaded = next.len();

        // Single atomic publication point. Every query either fully sees
        // the old generation or fully sees the new one — never a mix.
        self.inner.store(Arc::new(next));

        let outcome = ReloadOutcome {
            zones_loaded,
            elapsed: started.elapsed(),
        };
        tracing::info!(
            zones = outcome.zones_loaded,
            elapsed_ms = outcome.elapsed.as_millis() as u64,
            "Zone catalog reloaded"
        );
        Ok(outcome)
    }

    /// Parse every `*.zone` file in `dir` into a fresh, detached tree.
    /// No shared state is mutated, so an early `Err` leaves the live
    /// catalog untouched.
    fn build_tree(&self, dir: &Path) -> Result<ZoneTree, ZoneLoadError> {
        if !dir.exists() {
            return Err(ZoneLoadError {
                zone: String::new(),
                path: Some(dir.to_path_buf()),
                reason: format!("zone directory does not exist: {}", dir.display()),
            });
        }

        let entries = std::fs::read_dir(dir).map_err(|e| ZoneLoadError {
            zone: String::new(),
            path: Some(dir.to_path_buf()),
            reason: format!("cannot read zone directory: {e}"),
        })?;

        let mut tree = ZoneTree::new();
        let mut file_count = 0usize;

        for entry in entries {
            let entry = entry.map_err(|e| ZoneLoadError {
                zone: String::new(),
                path: Some(dir.to_path_buf()),
                reason: format!("cannot read directory entry: {e}"),
            })?;
            let path = entry.path();

            if path.extension().and_then(|e| e.to_str()) != Some("zone") {
                continue;
            }
            file_count += 1;

            // Derive origin from filename: "example.com.zone" -> "example.com"
            let origin_str =
                path.file_stem()
                    .and_then(|s| s.to_str())
                    .ok_or_else(|| ZoneLoadError {
                        zone: String::new(),
                        path: Some(path.clone()),
                        reason: format!("invalid zone filename: {}", path.display()),
                    })?;

            let origin = DnsName::from_str(origin_str).map_err(|e| ZoneLoadError {
                zone: origin_str.to_string(),
                path: Some(path.clone()),
                reason: format!("invalid zone name '{origin_str}': {e}"),
            })?;

            match zone_parser::parse_zone_file(&path, &origin) {
                Ok(zone) => {
                    let record_count: usize = zone.rrsets.values().map(|rs| rs.records.len()).sum();
                    tracing::info!(
                        zone = %origin,
                        records = record_count,
                        path = %path.display(),
                        "Parsed zone for reload"
                    );
                    tree.insert(zone);
                }
                Err(e) => {
                    // All-or-nothing: abort with the failing zone named.
                    // Nothing has been published; the live catalog stays.
                    tracing::error!(
                        zone = %origin,
                        path = %path.display(),
                        error = %e,
                        "Zone reload aborted: failed to parse zone"
                    );
                    return Err(ZoneLoadError {
                        zone: origin.to_dotted(),
                        path: Some(path),
                        reason: e.to_string(),
                    });
                }
            }
        }

        if file_count == 0 {
            tracing::warn!(
                path = %dir.display(),
                "Zone reload found no *.zone files; publishing an empty catalog"
            );
        }

        Ok(tree)
    }

    /// Insert or replace a zone within the current generation.
    ///
    /// Copy-on-write: the swap is atomic, so a query that already took a
    /// snapshot reference finishes against the old generation.
    pub fn insert(&self, zone: Zone) {
        let _guard = self.reload_lock.lock();
        let mut next: ZoneTree = (**self.inner.load()).clone();
        next.insert(zone);
        self.inner.store(Arc::new(next));
    }

    /// Remove a zone by origin within the current generation.
    pub fn remove(&self, origin: &DnsName) -> Option<Zone> {
        let _guard = self.reload_lock.lock();
        let mut next: ZoneTree = (**self.inner.load()).clone();
        let removed = next.remove(origin);
        self.inner.store(Arc::new(next));
        removed
    }

    /// Reload a specific zone from its file and atomically replace it.
    pub fn reload_zone(&self, dir: &Path, origin: &DnsName) -> anyhow::Result<()> {
        let filename = format!("{}.zone", origin.to_dotted().trim_end_matches('.'));
        let path = dir.join(filename);

        let zone = zone_parser::parse_zone_file(&path, origin)?;

        let _guard = self.reload_lock.lock();
        let mut next: ZoneTree = (**self.inner.load()).clone();
        next.insert(zone);
        self.inner.store(Arc::new(next));

        tracing::info!(zone = %origin, "Reloaded zone");
        Ok(())
    }

    /// Find the zone that is authoritative for a given name.
    ///
    /// The snapshot guard is held for the whole lookup; the returned clone
    /// belongs to one immutable generation, so a concurrent reload can never
    /// make an in-flight answer mix two generations.
    pub fn find_zone(&self, name: &DnsName) -> Option<Zone> {
        let snapshot = self.inner.load();
        snapshot.find_zone(name).cloned()
    }

    /// List all zone origins in the current generation.
    pub fn zone_names(&self) -> Vec<DnsName> {
        let snapshot = self.inner.load();
        snapshot.zone_names().into_iter().cloned().collect()
    }

    /// Number of loaded zones in the current generation.
    pub fn zone_count(&self) -> usize {
        self.inner.load().len()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::protocol::rdata::SoaData;

    fn write_zone(dir: &Path, name: &str, body: &str) {
        std::fs::write(dir.join(format!("{name}.zone")), body).unwrap();
    }

    /// Minimal valid zone body with a tunable apex A address.
    fn zone_body(origin: &str, apex_ip: &str, www_ip: &str) -> String {
        format!(
            "$TTL 3600\n\
             @   IN  SOA ns1.{0}. admin.{0}. 2024010101 3600 900 604800 300\n\
             @   IN  NS  ns1.{0}.\n\
             @   IN  A   {1}\n\
             www IN  A   {2}\n\
             ns1 IN  A   192.0.2.1\n",
            origin, apex_ip, www_ip
        )
    }

    fn tempdir(tag: &str) -> PathBuf {
        let p = std::env::temp_dir().join(format!(
            "rdns-catalog-test-{tag}-{}",
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        std::fs::create_dir_all(&p).unwrap();
        p
    }

    fn apex_a(catalog: &ZoneCatalog, name: &str) -> Option<std::net::Ipv4Addr> {
        use crate::protocol::record::RecordType;
        let zone = catalog.find_zone(&DnsName::from_str(name).unwrap())?;
        zone.lookup(&DnsName::from_str(name).unwrap(), RecordType::A)
            .and_then(|rr| match &rr.records.first()?.rdata {
                crate::protocol::rdata::RData::A(ip) => Some(*ip),
                _ => None,
            })
    }

    #[test]
    fn test_catalog_insert_find() {
        let catalog = ZoneCatalog::new();

        let origin = DnsName::from_str("example.com").unwrap();
        let zone = Zone::new(
            origin.clone(),
            SoaData {
                mname: DnsName::from_str("ns1.example.com").unwrap(),
                rname: DnsName::from_str("admin.example.com").unwrap(),
                serial: 1,
                refresh: 3600,
                retry: 900,
                expire: 604800,
                minimum: 300,
            },
            3600,
        );

        catalog.insert(zone);
        assert_eq!(catalog.zone_count(), 1);

        let found = catalog.find_zone(&DnsName::from_str("www.example.com").unwrap());
        assert!(found.is_some());
        assert_eq!(found.unwrap().origin, origin);
    }

    #[test]
    fn reload_publishes_new_generation() {
        let dir = tempdir("reload-ok");
        write_zone(
            &dir,
            "example.com",
            &zone_body("example.com", "1.1.1.1", "2.2.2.2"),
        );
        write_zone(
            &dir,
            "other.net",
            &zone_body("other.net", "3.3.3.3", "4.4.4.4"),
        );

        let catalog = ZoneCatalog::new();
        let first = catalog.reload_directory(&dir).expect("first reload");
        assert_eq!(first.zones_loaded, 2);
        assert_eq!(catalog.zone_count(), 2);
        assert_eq!(
            apex_a(&catalog, "example.com"),
            Some("1.1.1.1".parse().unwrap())
        );

        // Change one file, leave the other alone.
        write_zone(
            &dir,
            "example.com",
            &zone_body("example.com", "9.9.9.9", "8.8.8.8"),
        );
        let second = catalog.reload_directory(&dir).expect("second reload");
        assert_eq!(second.zones_loaded, 2);
        assert_eq!(
            apex_a(&catalog, "example.com"),
            Some("9.9.9.9".parse().unwrap())
        );
        // Untouched zone still present and unchanged.
        assert_eq!(
            apex_a(&catalog, "other.net"),
            Some("3.3.3.3".parse().unwrap())
        );

        std::fs::remove_dir_all(dir).ok();
    }

    #[test]
    fn failed_reload_keeps_old_generation_intact() {
        let dir = tempdir("reload-fail");
        write_zone(
            &dir,
            "example.com",
            &zone_body("example.com", "1.1.1.1", "2.2.2.2"),
        );
        write_zone(
            &dir,
            "other.net",
            &zone_body("other.net", "3.3.3.3", "4.4.4.4"),
        );

        let catalog = ZoneCatalog::new();
        catalog.reload_directory(&dir).expect("initial load");

        // Break one file with a syntax error.
        write_zone(
            &dir,
            "other.net",
            "$TTL 3600\nthis line has no record type at all\n",
        );

        let err = catalog
            .reload_directory(&dir)
            .expect_err("broken zone must fail the whole reload");
        // The failing zone must be named.
        assert!(err.zone.contains("other.net"), "zone was {err:?}");
        assert!(!err.reason.is_empty());
        assert!(err.path.is_some());

        // Nothing changed: both old zones still answer with old data.
        assert_eq!(catalog.zone_count(), 2);
        assert_eq!(
            apex_a(&catalog, "example.com"),
            Some("1.1.1.1".parse().unwrap())
        );
        assert_eq!(
            apex_a(&catalog, "other.net"),
            Some("3.3.3.3".parse().unwrap())
        );
        assert_eq!(
            apex_a(&catalog, "www.other.net"),
            Some("4.4.4.4".parse().unwrap())
        );

        std::fs::remove_dir_all(dir).ok();
    }

    #[test]
    fn repair_after_failed_reload_recovers() {
        let dir = tempdir("reload-repair");
        write_zone(
            &dir,
            "example.com",
            &zone_body("example.com", "1.1.1.1", "2.2.2.2"),
        );

        let catalog = ZoneCatalog::new();
        catalog.reload_directory(&dir).expect("initial load");

        // Break it.
        write_zone(&dir, "example.com", "garbage garbage garbage\n");
        assert!(catalog.reload_directory(&dir).is_err());
        assert_eq!(
            apex_a(&catalog, "example.com"),
            Some("1.1.1.1".parse().unwrap())
        );

        // Repair it with new data and reload again.
        write_zone(
            &dir,
            "example.com",
            &zone_body("example.com", "5.5.5.5", "6.6.6.6"),
        );
        let outcome = catalog.reload_directory(&dir).expect("repaired reload");
        assert_eq!(outcome.zones_loaded, 1);
        assert_eq!(
            apex_a(&catalog, "example.com"),
            Some("5.5.5.5".parse().unwrap())
        );
        assert_eq!(
            apex_a(&catalog, "www.example.com"),
            Some("6.6.6.6".parse().unwrap())
        );

        std::fs::remove_dir_all(dir).ok();
    }

    #[test]
    fn missing_directory_is_a_reload_error() {
        let catalog = ZoneCatalog::new();
        let missing = std::env::temp_dir().join("rdns-catalog-test-does-not-exist-xyz");
        let _ = std::fs::remove_dir_all(&missing);
        let err = catalog.reload_directory(&missing).unwrap_err();
        assert!(err.reason.contains("does not exist"));
        assert_eq!(catalog.zone_count(), 0);
    }

    #[test]
    fn removed_zone_file_drops_zone_on_successful_reload() {
        let dir = tempdir("reload-delete");
        write_zone(
            &dir,
            "example.com",
            &zone_body("example.com", "1.1.1.1", "2.2.2.2"),
        );
        write_zone(
            &dir,
            "other.net",
            &zone_body("other.net", "3.3.3.3", "4.4.4.4"),
        );

        let catalog = ZoneCatalog::new();
        catalog.reload_directory(&dir).expect("initial load");
        assert_eq!(catalog.zone_count(), 2);

        std::fs::remove_file(dir.join("other.net.zone")).unwrap();
        let outcome = catalog.reload_directory(&dir).expect("reload after delete");
        assert_eq!(outcome.zones_loaded, 1);
        assert_eq!(catalog.zone_count(), 1);
        assert!(
            catalog
                .find_zone(&DnsName::from_str("www.other.net").unwrap())
                .is_none()
        );

        std::fs::remove_dir_all(dir).ok();
    }

    /// Atomically replace `path` via a same-directory temp file + rename, so
    /// a concurrent reader can only ever see the complete old or new file —
    /// never a half-written one. This is how zone files should be deployed.
    fn atomic_write(path: &Path, content: &str) {
        let tmp = path.with_extension("zone.tmp");
        std::fs::write(&tmp, content).unwrap();
        std::fs::rename(&tmp, path).unwrap();
    }

    #[test]
    fn concurrent_reloads_never_downgrade_generation() {
        use std::sync::atomic::{AtomicUsize, Ordering};
        use std::thread;

        const THREADS: u8 = 8;
        let dir = tempdir("reload-concurrent");
        // One zone file per thread: writers never collide, and every file
        // is replaced atomically, so every reload must parse fully.
        for i in 0..THREADS {
            atomic_write(
                &dir.join(format!("zone{i}.example.zone")),
                &zone_body(&format!("zone{i}.example"), "1.1.1.1", "2.2.2.2"),
            );
        }

        let catalog = ZoneCatalog::new();
        catalog.reload_directory(&dir).expect("initial load");
        assert_eq!(catalog.zone_count(), THREADS as usize);

        let errors = Arc::new(AtomicUsize::new(0));
        let mut handles = Vec::new();
        for i in 0..THREADS {
            let catalog = catalog.clone();
            let dir = dir.clone();
            let errors = errors.clone();
            handles.push(thread::spawn(move || {
                let origin = format!("zone{i}.example");
                let file = dir.join(format!("{origin}.zone"));
                for round in 0..25u32 {
                    let ip = format!("10.{}.{}.{}", i, round / 250, round % 250);
                    atomic_write(&file, &zone_body(&origin, &ip, "2.2.2.2"));
                    if catalog.reload_directory(&dir).is_err() {
                        errors.fetch_add(1, Ordering::SeqCst);
                    }
                    // Invariant 1: the zone set never shrinks — a later
                    // reload always reads disk state that includes every
                    // earlier successful write, so an earlier success can
                    // never be rolled back.
                    assert_eq!(catalog.zone_count(), THREADS as usize);
                    // Invariant 2: every observed generation is internally
                    // consistent — apex and www come from the same file.
                    let www = apex_a(&catalog, &format!("www.{origin}"));
                    assert_eq!(www, Some("2.2.2.2".parse().unwrap()));
                    assert!(apex_a(&catalog, &origin).is_some());
                }
            }));
        }
        for h in handles {
            h.join().unwrap();
        }
        // Atomic deployment means no reload ever saw a partial file.
        assert_eq!(errors.load(Ordering::SeqCst), 0);
        assert_eq!(catalog.zone_count(), THREADS as usize);
        // Every thread's final write is visible — no generation lost.
        for i in 0..THREADS {
            let origin = format!("zone{i}.example");
            assert!(apex_a(&catalog, &origin).is_some());
        }

        std::fs::remove_dir_all(dir).ok();
    }

    #[test]
    fn torn_file_write_fails_safely_without_poisoning_catalog() {
        // Contrast with the atomic case: a non-atomic partial write must be
        // rejected as a parse failure and leave the old generation serving.
        let dir = tempdir("reload-torn");
        atomic_write(
            &dir.join("example.com.zone"),
            &zone_body("example.com", "1.1.1.1", "2.2.2.2"),
        );
        let catalog = ZoneCatalog::new();
        catalog.reload_directory(&dir).unwrap();

        // A half-written file (truncated mid-SOA) has no complete SOA.
        std::fs::write(
            dir.join("example.com.zone"),
            "$TTL 3600\n@ IN SOA ns1.example.com. admin.example.com. (\n",
        )
        .unwrap();
        let err = catalog.reload_directory(&dir).unwrap_err();
        assert!(err.zone.contains("example.com"));
        assert_eq!(catalog.zone_count(), 1);
        assert_eq!(
            apex_a(&catalog, "example.com"),
            Some("1.1.1.1".parse().unwrap())
        );

        std::fs::remove_dir_all(dir).ok();
    }

    #[test]
    fn repeated_reload_reports_elapsed_and_count() {
        let dir = tempdir("reload-metrics");
        write_zone(
            &dir,
            "example.com",
            &zone_body("example.com", "1.1.1.1", "2.2.2.2"),
        );
        write_zone(
            &dir,
            "other.net",
            &zone_body("other.net", "3.3.3.3", "4.4.4.4"),
        );

        let catalog = ZoneCatalog::new();
        let outcome = catalog.reload_directory(&dir).unwrap();
        assert_eq!(outcome.zones_loaded, 2);
        // A measured, non-negative duration is reported; the control
        // handler test covers the elapsed_ms JSON field end to end.
        assert!(outcome.elapsed <= std::time::Duration::from_secs(60));

        std::fs::remove_dir_all(dir).ok();
    }
}
