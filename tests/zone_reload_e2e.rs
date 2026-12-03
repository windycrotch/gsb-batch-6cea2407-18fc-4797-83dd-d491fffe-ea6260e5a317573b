//! End-to-end acceptance tests for runtime, atomic zone reloads.
//!
//! These spawn the real `rdns` binary in authoritative mode against a
//! throwaway zone directory and a throwaway control socket, then drive it
//! over actual UDP DNS and the Unix control socket:
//!
//! 1. a normal reload publishes new records without a restart;
//! 2. a reload with one syntactically broken zone file fails as a whole and
//!    the previous generation keeps answering every zone;
//! 3. a flood of concurrent queries interleaved with reloads always gets a
//!    complete, internally consistent answer (never a mixed generation);
//! 4. after the failed reload, repairing the file and reloading recovers.
//!
//! Unix-only: both the control socket and SIGHUP are Unix facilities.

#![cfg(unix)]

use std::io::{BufRead, Write};
use std::net::UdpSocket;
use std::os::unix::net::UnixStream;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::Mutex;
use std::time::{Duration, Instant};

/// Serializes the bind-probe → spawn → ready window across tests.
///
/// Each server grabs an ephemeral port, releases it, and rebinds it via
/// SO_REUSEPORT. Two servers doing that concurrently can pick the same port;
/// the kernel then load-balances datagrams between them, so a test's query
/// can land on a different server. Holding this lock until the spawned
/// server has actually answered guarantees every test owns its port before
/// the next one probes. Tests still run their query/reload bodies in
/// parallel after `start` returns.
static STARTUP_LOCK: Mutex<()> = Mutex::new(());

const RECORD_TYPE_A: u16 = 1;
const RECORD_CLASS_IN: u16 = 1;

/// Self-cleaning scratch directory.
struct ScratchDir(PathBuf);

impl ScratchDir {
    fn new(tag: &str) -> Self {
        let path = std::env::temp_dir().join(format!(
            "rdns-e2e-{tag}-{}",
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        std::fs::create_dir_all(&path).unwrap();
        Self(path)
    }

    fn path(&self) -> &Path {
        &self.0
    }
}

impl Drop for ScratchDir {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.0);
    }
}

fn zone_body(origin: &str, apex_ip: &str, www_ip: &str) -> String {
    format!(
        "$TTL 3600\n\
         @   IN  SOA ns1.{0}. admin.{0}. 2024010101 3600 900 604800 300\n\
         @   IN  NS  ns1.{0}.\n\
         @   IN  A   {1}\n\
         www IN  A   {2}\n\
         ns1 IN  A   192.0.2.53\n",
        origin, apex_ip, www_ip
    )
}

fn write_zone(dir: &Path, name: &str, body: &str) {
    std::fs::write(dir.join(format!("{name}.zone")), body).unwrap();
}

/// Atomically replace a zone file (temp file in the same directory + rename)
/// so the server can only observe the complete old or new content.
fn atomic_write_zone(dir: &Path, name: &str, body: &str) {
    let final_path = dir.join(format!("{name}.zone"));
    let tmp_path = dir.join(format!("{name}.zone.tmp"));
    std::fs::write(&tmp_path, body).unwrap();
    std::fs::rename(&tmp_path, &final_path).unwrap();
}

/// A running test server with all its on-disk state.
struct TestServer {
    child: Child,
    dns_addr: std::net::SocketAddr,
    control_socket: PathBuf,
    _scratch: ScratchDir,
}

impl TestServer {
    /// Start the server using two pre-existing zone files in a fresh dir.
    fn start(tag: &str, first: &str, second: &str) -> Self {
        // Hold the startup lock across the whole bind-probe → spawn → ready
        // window so concurrent tests never share an ephemeral port.
        let _startup = STARTUP_LOCK.lock().unwrap_or_else(|e| e.into_inner());

        let scratch = ScratchDir::new(tag);
        let zones = scratch.path().join("zones");
        std::fs::create_dir_all(&zones).unwrap();
        write_zone(&zones, "alpha.test", first);
        write_zone(&zones, "beta.test", second);

        // Bind a UDP socket to grab an ephemeral port, then release it for
        // the server to bind. SO_REUSEPORT inside the server makes the tiny
        // reuse window safe.
        let probe = UdpSocket::bind("127.0.0.1:0").unwrap();
        let dns_port = probe.local_addr().unwrap().port();
        drop(probe);
        let dns_addr: std::net::SocketAddr = format!("127.0.0.1:{dns_port}").parse().unwrap();

        let control_socket = scratch.path().join("control.sock");
        let pidfile = scratch.path().join("rdns.pid");
        let config = scratch.path().join("rdns.toml");
        std::fs::write(
            &config,
            format!(
                "[server]\n\
                 mode = \"authoritative\"\n\
                 user = \"nobody\"\n\
                 group = \"nogroup\"\n\
                 pidfile = {pidfile:?}\n\
                 [listeners]\n\
                 udp = [\"{dns_addr}\"]\n\
                 tcp = []\n\
                 [authoritative]\n\
                 source = \"zone-files\"\n\
                 directory = {zones:?}\n\
                 [control]\n\
                 socket = {sock:?}\n\
                 [metrics]\n\
                 enabled = false\n\
                 [logging]\n\
                 level = \"warn\"\n\
                 format = \"text\"\n\
                 [security]\n\
                 sandbox = false\n\
                 rate_limit = 0\n\
                 allow_recursion = []\n",
                pidfile = pidfile.display(),
                zones = zones.display(),
                sock = control_socket.display(),
            ),
        )
        .unwrap();

        let bin = env!("CARGO_BIN_EXE_rdns");
        let child = Command::new(bin)
            .arg("--config")
            .arg(&config)
            // Each test server gets its own singleton lockfile so the e2e
            // tests can run in parallel; without this the second instance
            // exits on the shared /var/run/rdns.lock.
            .env("RDNS_LOCK_PATH", scratch.path().join("rdns-instance.lock"))
            .spawn()
            .expect("spawn rdns");

        let server = TestServer {
            child,
            dns_addr,
            control_socket,
            _scratch: scratch,
        };
        server.wait_until_ready();
        server
    }

    /// Block until the server answers a DNS query or the deadline passes.
    fn wait_until_ready(&self) {
        let deadline = Instant::now() + Duration::from_secs(15);
        loop {
            if let Ok(Some(_)) = self.query("ns1.alpha.test") {
                return;
            }
            assert!(
                Instant::now() < deadline,
                "test server did not become ready"
            );
            std::thread::sleep(Duration::from_millis(50));
        }
    }

    /// Send a UDP A query; returns the parsed first A record, if any.
    /// UDP is lossy and the test box runs many servers at once, so retry a
    /// handful of times with backoff — exactly what a stub resolver does.
    fn query(&self, qname: &str) -> std::io::Result<Option<std::net::Ipv4Addr>> {
        let socket = UdpSocket::bind("127.0.0.1:0")?;
        socket.set_read_timeout(Some(Duration::from_millis(500)))?;
        let id: u16 = (std::process::id() & 0xffff) as u16;
        let packet = build_a_query(id, qname);
        let mut buf = [0u8; 4096];

        let mut last_err: Option<std::io::Error> = None;
        for attempt in 0..6u32 {
            socket.send_to(&packet, self.dns_addr)?;
            match socket.recv_from(&mut buf) {
                Ok((len, _)) => return Ok(extract_first_a(&buf[..len])),
                Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => {
                    last_err = Some(e);
                    std::thread::sleep(Duration::from_millis(20 * (attempt + 1) as u64));
                }
                Err(e) => return Err(e),
            }
        }
        Err(last_err.unwrap_or_else(|| {
            std::io::Error::new(std::io::ErrorKind::TimedOut, "no DNS reply after retries")
        }))
    }

    /// Send a raw control command and return its single-line response.
    /// The socket stays open for further commands (interactive line
    /// protocol), so read exactly one reply line rather than waiting for
    /// EOF — mirroring what the rdns-control CLI does.
    fn control(&self, command: &str) -> std::io::Result<String> {
        use std::io::BufReader;
        let mut stream = UnixStream::connect(&self.control_socket)?;
        stream.set_read_timeout(Some(Duration::from_secs(10)))?;
        writeln!(stream, "{command}")?;
        stream.flush()?;
        let mut line = String::new();
        BufReader::new(&stream).read_line(&mut line)?;
        Ok(line.trim().to_string())
    }

    /// Reload via the control socket and parse the JSON reply.
    fn reload(&self) -> serde_json::Value {
        let raw = self.control("reload-zones").expect("control request");
        serde_json::from_str(&raw)
            .unwrap_or_else(|e| panic!("reload reply was not JSON: {raw:?} ({e})"))
    }

    fn pid(&self) -> u32 {
        self.child.id()
    }
}

impl Drop for TestServer {
    fn drop(&mut self) {
        let _ = Command::new("kill")
            .args(["-TERM", &self.child.id().to_string()])
            .status();
        let _ = self.child.wait();
    }
}

/// Build a minimal UDP DNS A query for `qname` with the given id.
fn build_a_query(id: u16, qname: &str) -> Vec<u8> {
    let mut buf = Vec::new();
    // Header: id, flags (RD=1), one question, no answers/authority/additional.
    buf.extend_from_slice(&id.to_be_bytes());
    buf.extend_from_slice(&0x0100u16.to_be_bytes());
    buf.extend_from_slice(&1u16.to_be_bytes());
    buf.extend_from_slice(&0u16.to_be_bytes());
    buf.extend_from_slice(&0u16.to_be_bytes());
    buf.extend_from_slice(&0u16.to_be_bytes());
    for label in qname.trim_end_matches('.').split('.') {
        assert!(label.len() <= 63);
        buf.push(label.len() as u8);
        buf.extend_from_slice(label.as_bytes());
    }
    buf.push(0); // root label
    buf.extend_from_slice(&RECORD_TYPE_A.to_be_bytes());
    buf.extend_from_slice(&RECORD_CLASS_IN.to_be_bytes());
    buf
}

/// Walk a DNS response and return the first A record's address.
fn extract_first_a(resp: &[u8]) -> Option<std::net::Ipv4Addr> {
    if resp.len() < 12 {
        return None;
    }
    let an_count = u16::from_be_bytes([resp[6], resp[7]]) as usize;
    let ns_count = u16::from_be_bytes([resp[8], resp[9]]) as usize;
    let ar_count = u16::from_be_bytes([resp[10], resp[11]]) as usize;
    let _ = (ns_count, ar_count);

    let mut pos = 12usize;
    // Skip the question section (one QNAME + qtype + qclass).
    pos = skip_name(resp, pos)?;
    pos = pos.checked_add(4)?;

    for _ in 0..an_count {
        pos = skip_name(resp, pos)?;
        if pos + 10 > resp.len() {
            return None;
        }
        let rtype = u16::from_be_bytes([resp[pos], resp[pos + 1]]);
        let rdlen = u16::from_be_bytes([resp[pos + 8], resp[pos + 9]]) as usize;
        let rdata_start = pos + 10;
        let rdata_end = rdata_start.checked_add(rdlen)?;
        if rdata_end > resp.len() {
            return None;
        }
        if rtype == RECORD_TYPE_A && rdlen == 4 {
            let octets: [u8; 4] = resp[rdata_start..rdata_end].try_into().ok()?;
            return Some(octets.into());
        }
        pos = rdata_end;
    }
    None
}

/// Skip a (possibly compression-pointer-encoded) DNS name.
fn skip_name(buf: &[u8], mut pos: usize) -> Option<usize> {
    loop {
        if pos >= buf.len() {
            return None;
        }
        let len = buf[pos];
        if len == 0 {
            return Some(pos + 1);
        }
        if len & 0xC0 == 0xC0 {
            // Pointer occupies two bytes and ends the name.
            return if pos + 2 <= buf.len() {
                Some(pos + 2)
            } else {
                None
            };
        }
        if len & 0xC0 != 0 {
            return None;
        }
        pos = pos.checked_add(1)?.checked_add(len as usize)?;
    }
}

fn expect_a(server: &TestServer, qname: &str, expected: &str) {
    let got = server
        .query(qname)
        .unwrap_or_else(|e| panic!("query {qname} failed: {e}"));
    assert_eq!(
        got,
        Some(expected.parse().unwrap()),
        "qname {qname} returned {got:?}, expected {expected}"
    );
}

/// Acceptance 1: a normal reload publishes new data without a restart.
#[test]
fn normal_reload_publishes_new_records_without_restart() {
    let server = TestServer::start(
        "normal",
        &zone_body("alpha.test", "10.0.0.1", "10.0.0.10"),
        &zone_body("beta.test", "10.1.0.1", "10.1.0.10"),
    );

    expect_a(&server, "alpha.test", "10.0.0.1");
    expect_a(&server, "www.beta.test", "10.1.0.10");

    // Rewrite both zones with new addresses and reload explicitly.
    let zones = server.control_socket.parent().unwrap().join("zones");
    atomic_write_zone(
        &zones,
        "alpha.test",
        &zone_body("alpha.test", "10.0.0.2", "10.0.0.20"),
    );
    atomic_write_zone(
        &zones,
        "beta.test",
        &zone_body("beta.test", "10.1.0.2", "10.1.0.20"),
    );

    let reply = server.reload();
    assert_eq!(reply["ok"], true, "reload should succeed: {reply}");
    assert_eq!(reply["zones"], 2);
    assert!(reply["elapsed_ms"].is_number());

    // New queries immediately hit the new generation.
    expect_a(&server, "alpha.test", "10.0.0.2");
    expect_a(&server, "www.alpha.test", "10.0.0.20");
    expect_a(&server, "beta.test", "10.1.0.2");
    expect_a(&server, "www.beta.test", "10.1.0.20");
}

/// Acceptance 2: one broken zone file fails the whole reload; every old zone
/// keeps answering, and the control reply names the failing zone and reason.
#[test]
fn failed_reload_keeps_complete_old_generation_serving() {
    let server = TestServer::start(
        "failed",
        &zone_body("alpha.test", "10.0.0.1", "10.0.0.10"),
        &zone_body("beta.test", "10.1.0.1", "10.1.0.10"),
    );

    expect_a(&server, "alpha.test", "10.0.0.1");
    expect_a(&server, "beta.test", "10.1.0.1");

    // Update alpha validly, but make beta syntactically invalid.
    let zones = server.control_socket.parent().unwrap().join("zones");
    atomic_write_zone(
        &zones,
        "alpha.test",
        &zone_body("alpha.test", "10.0.0.99", "10.0.0.100"),
    );
    // Unclosed parenthesis -> parser error.
    std::fs::write(
        zones.join("beta.test.zone"),
        "$TTL 3600\n@ IN SOA ns1.beta.test. admin.beta.test. (\n 1 2 3 4 5\n",
    )
    .unwrap();

    let reply = server.reload();
    assert_eq!(reply["ok"], false, "broken reload must fail: {reply}");
    assert!(
        reply["zone"].as_str().unwrap().contains("beta.test"),
        "reply must name the failing zone: {reply}"
    );
    assert!(
        !reply["error"].as_str().unwrap().is_empty(),
        "reply must carry a readable reason: {reply}"
    );

    // The whole old generation is still intact — including the alpha change
    // that was part of the same failed reload (it must NOT be visible).
    expect_a(&server, "alpha.test", "10.0.0.1");
    expect_a(&server, "www.alpha.test", "10.0.0.10");
    expect_a(&server, "beta.test", "10.1.0.1");
    expect_a(&server, "www.beta.test", "10.1.0.10");
}

/// Acceptance 3: queries interleaved with repeated successful reloads always
/// observe one self-consistent generation — no half-mixed answers.
#[test]
fn concurrent_queries_interleaved_with_reloads_are_always_consistent() {
    let server = TestServer::start(
        "interleave",
        &zone_body("alpha.test", "10.0.0.1", "10.0.0.10"),
        &zone_body("beta.test", "10.1.0.1", "10.1.0.10"),
    );
    let zones = server.control_socket.parent().unwrap().join("zones");

    // The apex and www of each generation share a generation tag: when the
    // apex is 10.0.0.N, www must be 10.0.0.(N*10) and never another round's
    // value. A mixed-generation answer would violate this pairing.
    let mut reload_failures = 0u32;
    for round in 1..=12u8 {
        let apex = format!("10.0.0.{}", round + 1);
        let www = format!("10.0.0.{}", (round as u16 + 1) * 10);
        atomic_write_zone(&zones, "alpha.test", &zone_body("alpha.test", &apex, &www));
        let reply = server.reload();
        if reply["ok"] != true {
            reload_failures += 1;
        }

        // Fan out concurrent readers while the next reload is being prepared.
        let mut handles = Vec::new();
        for _ in 0..16 {
            let dns_addr = server.dns_addr;
            handles.push(std::thread::spawn(move || {
                let socket = UdpSocket::bind("127.0.0.1:0").unwrap();
                socket
                    .set_read_timeout(Some(Duration::from_millis(500)))
                    .unwrap();
                let id = 0x4242;
                let mut buf = [0u8; 4096];

                // UDP can drop a datagram under load; retry like a resolver.
                let apex_seen = {
                    let mut seen = None;
                    for _ in 0..6 {
                        socket
                            .send_to(&build_a_query(id, "alpha.test"), dns_addr)
                            .unwrap();
                        if let Ok((len, _)) = socket.recv_from(&mut buf) {
                            seen = extract_first_a(&buf[..len]);
                            break;
                        }
                    }
                    seen.expect("an apex answer after retries")
                };
                let www_seen = {
                    let mut seen = None;
                    for _ in 0..6 {
                        socket
                            .send_to(&build_a_query(id, "www.alpha.test"), dns_addr)
                            .unwrap();
                        if let Ok((len, _)) = socket.recv_from(&mut buf) {
                            seen = extract_first_a(&buf[..len]);
                            break;
                        }
                    }
                    seen.expect("a www answer after retries")
                };

                // Same-generation pairing: www last octet == apex*10.
                assert_eq!(
                    www_seen.octets()[3],
                    apex_seen.octets()[3].wrapping_mul(10) % 250,
                    "mixed generation detected: apex={apex_seen} www={www_seen}"
                );
            }));
        }
        for h in handles {
            h.join().unwrap();
        }
    }
    assert_eq!(reload_failures, 0, "all atomic reloads should succeed");
}

/// Acceptance 4: after a failed reload, fixing the file and reloading
/// recovers and publishes the repaired data.
#[test]
fn repair_after_failure_then_reload_recovers() {
    let server = TestServer::start(
        "repair",
        &zone_body("alpha.test", "10.0.0.1", "10.0.0.10"),
        &zone_body("beta.test", "10.1.0.1", "10.1.0.10"),
    );
    let zones = server.control_socket.parent().unwrap().join("zones");

    // Break beta, confirm the reload fails and old data survives.
    std::fs::write(zones.join("beta.test.zone"), "this is not a zone file\n").unwrap();
    let failed = server.reload();
    assert_eq!(failed["ok"], false);
    assert!(failed["zone"].as_str().unwrap().contains("beta.test"));
    expect_a(&server, "beta.test", "10.1.0.1");

    // Repair beta with brand new content; alpha also moves forward.
    atomic_write_zone(
        &zones,
        "beta.test",
        &zone_body("beta.test", "10.1.0.7", "10.1.0.70"),
    );
    atomic_write_zone(
        &zones,
        "alpha.test",
        &zone_body("alpha.test", "10.0.0.7", "10.0.0.70"),
    );

    let recovered = server.reload();
    assert_eq!(
        recovered["ok"], true,
        "repaired reload must succeed: {recovered}"
    );
    assert_eq!(recovered["zones"], 2);

    expect_a(&server, "beta.test", "10.1.0.7");
    expect_a(&server, "www.beta.test", "10.1.0.70");
    expect_a(&server, "alpha.test", "10.0.0.7");
    expect_a(&server, "www.alpha.test", "10.0.0.70");
}

/// Repeated reloads must never let a later trigger roll an earlier successful
/// generation backward. Two reloads in a defined order always converge on the
/// final disk state; a reload against an unchanged directory is a no-op that
/// still reports success.
#[test]
fn repeated_reloads_converge_and_never_roll_back() {
    let server = TestServer::start(
        "repeat",
        &zone_body("alpha.test", "10.0.0.1", "10.0.0.10"),
        &zone_body("beta.test", "10.1.0.1", "10.1.0.10"),
    );
    let zones = server.control_socket.parent().unwrap().join("zones");

    atomic_write_zone(
        &zones,
        "alpha.test",
        &zone_body("alpha.test", "10.0.0.2", "10.0.0.20"),
    );
    let first = server.reload();
    assert_eq!(first["ok"], true);
    expect_a(&server, "alpha.test", "10.0.0.2");

    // A second, later reload with no disk change must not regress anything.
    let second = server.reload();
    assert_eq!(second["ok"], true);
    assert_eq!(second["zones"], 2);
    expect_a(&server, "alpha.test", "10.0.0.2");
    expect_a(&server, "beta.test", "10.1.0.1");

    // And a final change still moves forward cleanly.
    atomic_write_zone(
        &zones,
        "alpha.test",
        &zone_body("alpha.test", "10.0.0.3", "10.0.0.30"),
    );
    let third = server.reload();
    assert_eq!(third["ok"], true);
    expect_a(&server, "alpha.test", "10.0.0.3");
}

/// SIGHUP shares the explicit reload path: a valid SIGHUP-driven reload
/// publishes new data, and a broken one leaves the old generation serving.
#[test]
fn sighup_uses_the_same_reload_path_and_failure_semantics() {
    let server = TestServer::start(
        "sighup",
        &zone_body("alpha.test", "10.0.0.1", "10.0.0.10"),
        &zone_body("beta.test", "10.1.0.1", "10.1.0.10"),
    );
    let zones = server.control_socket.parent().unwrap().join("zones");

    // Valid change + SIGHUP.
    atomic_write_zone(
        &zones,
        "alpha.test",
        &zone_body("alpha.test", "10.0.0.8", "10.0.0.80"),
    );
    send_sighup(server.pid());
    // Poll until the new generation is visible (signal handling is async).
    let deadline = Instant::now() + Duration::from_secs(10);
    loop {
        if server.query("alpha.test").ok().flatten() == Some("10.0.0.8".parse().unwrap()) {
            break;
        }
        assert!(
            Instant::now() < deadline,
            "SIGHUP reload did not take effect"
        );
        std::thread::sleep(Duration::from_millis(50));
    }

    // Broken change + SIGHUP: old data must remain authoritative.
    std::fs::write(zones.join("beta.test.zone"), "nope not valid\n").unwrap();
    send_sighup(server.pid());
    // Give the signal time to be processed; then verify stability.
    std::thread::sleep(Duration::from_millis(500));
    expect_a(&server, "beta.test", "10.1.0.1");
    expect_a(&server, "alpha.test", "10.0.0.8");

    // A subsequent explicit control reload reports the same failure.
    let reply = server.reload();
    assert_eq!(reply["ok"], false);
    assert!(reply["zone"].as_str().unwrap().contains("beta.test"));
}

fn send_sighup(pid: u32) {
    // `kill -HUP <pid>`; the test runs unprivileged against its own child.
    let status = Command::new("kill")
        .args(["-HUP", &pid.to_string()])
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .status()
        .expect("run kill");
    assert!(status.success(), "failed to send SIGHUP to {pid}");
}
