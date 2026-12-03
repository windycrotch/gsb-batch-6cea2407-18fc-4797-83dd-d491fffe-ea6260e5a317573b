package server

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func globRecordings(t testing.TB, dir, pattern string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "[0-9][0-9][0-9][0-9]", "[0-9][0-9]", "[0-9][0-9]", pattern))
	if err != nil {
		t.Fatalf("failed to glob recordings: %v", err)
	}
	return files
}

// readGzipPartial reads a gzip file that may still be growing, returning the
// content decompressed so far without failing on a truncated stream.
func readGzipPartial(path string) ([]byte, error) {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()

	reader, err := gzip.NewReader(file)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()

	content, err := io.ReadAll(reader)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return content, err
	}
	return content, nil
}

func writeStaleRecording(t testing.TB, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatalf("failed to create recordings dir: %v", err)
	}
	file, err := os.Create(filepath.Clean(path))
	if err != nil {
		t.Fatalf("failed to create stale recording: %v", err)
	}
	writer := gzip.NewWriter(file)
	for _, line := range lines {
		if _, err := writer.Write([]byte(line + "\n")); err != nil {
			t.Fatalf("failed to write stale recording: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("failed to flush stale recording: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("failed to close stale recording: %v", err)
	}
}

func TestRecordingLifecycle(t *testing.T) {
	mockSrv, err := setupMockServer(t)
	if err != nil {
		t.Fatalf("failed to setup mock server: %v", err)
	}
	mockAddr := mockSrv.Address()
	mockAuthorizedKeyStr := marshalAuthorizedKey(mockSrv.Signer().PublicKey())

	t.Run("shutdown_finalizes_active_recordings", func(t *testing.T) {
		cli, cliPublicKey, err := setupClient(t)
		if err != nil {
			t.Fatalf("failed to setup client: %v", err)
		}
		cli.User = fmt.Sprintf("alice@%s", mockAddr)
		cliAuthorizedKeyStr := marshalAuthorizedKey(cliPublicKey)

		recordingsDir := t.TempDir()
		bastionSrv, err := setupBastionServer(t,
			fmt.Sprintf(`permitconnect="alice@%s" %s`, mockAddr, cliAuthorizedKeyStr),
			fmt.Sprintf("%s %s", mockAddr, mockAuthorizedKeyStr),
			func(srv *Server) error {
				srv.config.RecordingsDir = recordingsDir
				return nil
			},
		)
		if err != nil {
			t.Fatalf("failed to setup bastion server: %v", err)
		}

		bastionConn, err := connectToServer(t, cli, bastionSrv)
		if err != nil {
			t.Fatalf("failed to connect to server: %v", err)
		}

		session, stdin, stdout, err := createShellSession(t, bastionConn)
		if err != nil {
			t.Fatalf("failed to create shell session: %v", err)
		}
		if err := waitForInitialPrompt(2*time.Second, t, stdout); err != nil {
			t.Fatalf("failed to wait for initial prompt: %v", err)
		}
		if _, err := executeShellCommand(t, stdin, stdout, "echo before-shutdown"); err != nil {
			t.Fatalf("failed to execute command: %v", err)
		}

		// While the session is running, the recording must be continuously
		// visible as a temporary file with identifiable content
		var tmpFiles []string
		if err := waitFor(5*time.Second, func() error {
			tmpFiles = globRecordings(t, recordingsDir, "*.cast.gz.tmp")
			if len(tmpFiles) != 1 {
				return fmt.Errorf("expected 1 temporary recording, got %d", len(tmpFiles))
			}
			content, err := readGzipPartial(tmpFiles[0])
			if err != nil {
				return fmt.Errorf("temporary recording is not readable: %w", err)
			}
			if !strings.Contains(string(content), `"session_id"`) {
				return fmt.Errorf("temporary recording does not contain attribution metadata yet: %q", string(content))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Stop the server while the session is still running
		if err := bastionSrv.Stop(); err != nil {
			t.Fatalf("failed to stop bastion server: %v", err)
		}

		// The in-progress session must have been finalized into a readable
		// formal recording, and no temporary residue may remain
		formalFiles := globRecordings(t, recordingsDir, "*.cast.gz")
		if len(formalFiles) != 1 {
			t.Fatalf("expected 1 formal recording after shutdown, got %d", len(formalFiles))
		}
		if tmpFiles := globRecordings(t, recordingsDir, "*.cast.gz.tmp"); len(tmpFiles) != 0 {
			t.Fatalf("expected no temporary recordings after shutdown, got %d", len(tmpFiles))
		}

		content, err := readGzipFile(formalFiles[0])
		if err != nil {
			t.Fatalf("formal recording is not readable: %v", err)
		}
		if !strings.Contains(string(content), `"session_id"`) ||
			!strings.Contains(string(content), `"fingerprint"`) ||
			!strings.Contains(string(content), `"session_seq":1`) {
			t.Fatalf("formal recording misses attribution metadata: %q", string(content))
		}
		if !strings.Contains(string(content), "before-shutdown") {
			t.Fatalf("formal recording misses session output: %q", string(content))
		}
		if !strings.Contains(string(content), `,"x","`) {
			t.Fatalf("formal recording misses exit event: %q", string(content))
		}

		_ = session.Close()
	})

	t.Run("startup_recovers_stale_recordings", func(t *testing.T) {
		recordingsDir := t.TempDir()
		dayPath := filepath.Join("2026", "12", "03")

		// A stale temporary recording from a previous run
		staleTmp := filepath.Join(recordingsDir, dayPath, "120000-aaaaaaaaaaaaaaaaaaaa_1-node-a.cast.gz.tmp")
		writeStaleRecording(t, staleTmp, `{"version":3,"term":{"cols":80,"rows":24},"timestamp":1}`)

		// A stale temporary recording conflicting with an existing formal one
		conflictFormal := filepath.Join(recordingsDir, dayPath, "120001-bbbbbbbbbbbbbbbbbbbb_2-node-a.cast.gz")
		writeStaleRecording(t, conflictFormal, `{"version":3,"term":{"cols":80,"rows":24},"timestamp":2,"title":"existing"}`)
		writeStaleRecording(t, conflictFormal+".tmp", `{"version":3,"term":{"cols":80,"rows":24},"timestamp":3}`)

		// An empty temporary file carries no information and must be removed
		emptyTmp := filepath.Join(recordingsDir, dayPath, "120002-cccccccccccccccccccc_3-node-a.cast.gz.tmp")
		writeStaleRecording(t, emptyTmp)
		if err := os.WriteFile(emptyTmp, nil, 0600); err != nil {
			t.Fatalf("failed to truncate empty recording: %v", err)
		}

		// A temporary recording of another node must be left untouched
		otherNodeTmp := filepath.Join(recordingsDir, dayPath, "120003-dddddddddddddddddddd_4-node-b.cast.gz.tmp")
		writeStaleRecording(t, otherNodeTmp, `{"version":3,"term":{"cols":80,"rows":24},"timestamp":4}`)

		_, err := setupBastionServer(t, "", "", func(srv *Server) error {
			srv.config.RecordingsDir = recordingsDir
			srv.config.NodeID = "node-a"
			return nil
		})
		if err != nil {
			t.Fatalf("failed to setup bastion server: %v", err)
		}

		// The stale recording must have been finalized
		if _, err := os.Stat(filepath.Join(recordingsDir, dayPath, "120000-aaaaaaaaaaaaaaaaaaaa_1-node-a.cast.gz")); err != nil {
			t.Fatalf("expected stale recording to be finalized: %v", err)
		}
		if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
			t.Fatal("expected stale temporary recording to be gone")
		}

		// The conflicting temporary recording must have been finalized
		// without overwriting the existing formal recording
		content, err := readGzipFile(conflictFormal)
		if err != nil {
			t.Fatalf("failed to read existing formal recording: %v", err)
		}
		if !strings.Contains(string(content), `"title":"existing"`) {
			t.Fatalf("existing formal recording was overwritten: %q", string(content))
		}
		recoveredConflict := filepath.Join(recordingsDir, dayPath, "120001-bbbbbbbbbbbbbbbbbbbb_2~1-node-a.cast.gz")
		if _, err := os.Stat(recoveredConflict); err != nil {
			t.Fatalf("expected conflicting recording to be recovered under a unique name: %v", err)
		}
		if _, err := os.Stat(conflictFormal + ".tmp"); !os.IsNotExist(err) {
			t.Fatal("expected conflicting temporary recording to be gone")
		}

		// The empty temporary file must have been removed
		if _, err := os.Stat(emptyTmp); !os.IsNotExist(err) {
			t.Fatal("expected empty temporary recording to be removed")
		}

		// The other node's temporary recording must remain untouched
		if _, err := os.Stat(otherNodeTmp); err != nil {
			t.Fatalf("expected other node's temporary recording to remain: %v", err)
		}
	})

	t.Run("cleanup_skips_active_recordings", func(t *testing.T) {
		cli, cliPublicKey, err := setupClient(t)
		if err != nil {
			t.Fatalf("failed to setup client: %v", err)
		}
		cli.User = fmt.Sprintf("alice@%s", mockAddr)
		cliAuthorizedKeyStr := marshalAuthorizedKey(cliPublicKey)

		recordingsDir := t.TempDir()
		bastionSrv, err := setupBastionServer(t,
			fmt.Sprintf(`permitconnect="alice@%s" %s`, mockAddr, cliAuthorizedKeyStr),
			fmt.Sprintf("%s %s", mockAddr, mockAuthorizedKeyStr),
			func(srv *Server) error {
				srv.config.RecordingsDir = recordingsDir
				srv.config.RecordingsRetentionTime = time.Hour
				srv.config.RecordingsMaxDiskUsage = "0"
				return nil
			},
		)
		if err != nil {
			t.Fatalf("failed to setup bastion server: %v", err)
		}

		// An expired formal recording that the cleanup must remove
		expiredDay := time.Now().AddDate(0, 0, -3)
		expiredPath := filepath.Join(recordingsDir,
			expiredDay.Format("2006"), expiredDay.Format("01"), expiredDay.Format("02"),
			"120000-eeeeeeeeeeeeeeeeeeee_1.cast.gz")
		writeStaleRecording(t, expiredPath, `{"version":3,"term":{"cols":80,"rows":24},"timestamp":5}`)
		if err := os.Chtimes(expiredPath, expiredDay, expiredDay); err != nil {
			t.Fatalf("failed to set file time: %v", err)
		}

		bastionConn, err := connectToServer(t, cli, bastionSrv)
		if err != nil {
			t.Fatalf("failed to connect to server: %v", err)
		}

		session, stdin, stdout, err := createShellSession(t, bastionConn)
		if err != nil {
			t.Fatalf("failed to create shell session: %v", err)
		}
		if err := waitForInitialPrompt(2*time.Second, t, stdout); err != nil {
			t.Fatalf("failed to wait for initial prompt: %v", err)
		}

		var tmpFiles []string
		if err := waitFor(5*time.Second, func() error {
			tmpFiles = globRecordings(t, recordingsDir, "*.cast.gz.tmp")
			if len(tmpFiles) != 1 {
				return fmt.Errorf("expected 1 temporary recording, got %d", len(tmpFiles))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Backdate the active temporary recording so that the retention
		// policy would delete it if it were not still being written
		old := time.Now().AddDate(0, 0, -3)
		if err := os.Chtimes(tmpFiles[0], old, old); err != nil {
			t.Fatalf("failed to backdate active recording: %v", err)
		}

		if _, _, err := bastionSrv.diskCleanup(); err != nil {
			t.Fatalf("failed to clean recordings: %v", err)
		}

		if _, err := os.Stat(expiredPath); !os.IsNotExist(err) {
			t.Fatal("expected expired formal recording to be removed")
		}
		if _, err := os.Stat(tmpFiles[0]); err != nil {
			t.Fatalf("expected active recording to survive cleanup: %v", err)
		}

		// The session must still be usable and still recording
		if _, err := executeShellCommand(t, stdin, stdout, "echo after-cleanup"); err != nil {
			t.Fatalf("failed to execute command after cleanup: %v", err)
		}
		_ = session.Close()
	})

	t.Run("reload_disables_recording", func(t *testing.T) {
		cli, cliPublicKey, err := setupClient(t)
		if err != nil {
			t.Fatalf("failed to setup client: %v", err)
		}
		cli.User = fmt.Sprintf("alice@%s", mockAddr)
		cliAuthorizedKeyStr := marshalAuthorizedKey(cliPublicKey)

		recordingsDir := t.TempDir()
		bastionSrv, err := setupBastionServer(t,
			fmt.Sprintf(`permitconnect="alice@%s" %s`, mockAddr, cliAuthorizedKeyStr),
			fmt.Sprintf("%s %s", mockAddr, mockAuthorizedKeyStr),
			func(srv *Server) error {
				srv.config.RecordingsDir = recordingsDir
				return nil
			},
		)
		if err != nil {
			t.Fatalf("failed to setup bastion server: %v", err)
		}
		bastionCfg := bastionSrv.Config()

		bastionConn, err := connectToServer(t, cli, bastionSrv)
		if err != nil {
			t.Fatalf("failed to connect to server: %v", err)
		}

		session, stdin, stdout, err := createShellSession(t, bastionConn)
		if err != nil {
			t.Fatalf("failed to create shell session: %v", err)
		}
		if err := waitForInitialPrompt(2*time.Second, t, stdout); err != nil {
			t.Fatalf("failed to wait for initial prompt: %v", err)
		}
		if _, err := executeShellCommand(t, stdin, stdout, "echo recorded"); err != nil {
			t.Fatalf("failed to execute command: %v", err)
		}

		if err := waitFor(5*time.Second, func() error {
			if tmpFiles := globRecordings(t, recordingsDir, "*.cast.gz.tmp"); len(tmpFiles) != 1 {
				return fmt.Errorf("expected 1 temporary recording, got %d", len(tmpFiles))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Disable recording for the key and wait for the active recording
		// to be finalized
		authorizedKeysContent := fmt.Sprintf(`permitconnect="alice@%s",no-recording %s`, mockAddr, cliAuthorizedKeyStr)
		if err := os.WriteFile(bastionCfg.AuthorizedKeysFile, []byte(authorizedKeysContent), 0600); err != nil {
			t.Fatal(err)
		}

		var formalFiles []string
		if err := waitFor(30*time.Second, func() error {
			formalFiles = globRecordings(t, recordingsDir, "*.cast.gz")
			if len(formalFiles) != 1 {
				return fmt.Errorf("expected 1 formal recording, got %d", len(formalFiles))
			}
			if tmpFiles := globRecordings(t, recordingsDir, "*.cast.gz.tmp"); len(tmpFiles) != 0 {
				return fmt.Errorf("expected no temporary recordings, got %d", len(tmpFiles))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		content, err := readGzipFile(formalFiles[0])
		if err != nil {
			t.Fatalf("finalized recording is not readable: %v", err)
		}
		if !strings.Contains(string(content), "recorded") {
			t.Fatalf("finalized recording misses session output: %q", string(content))
		}

		// The connection must still be usable under the new rules
		if _, err := executeShellCommand(t, stdin, stdout, "echo not-recorded"); err != nil {
			t.Fatalf("failed to execute command after reload: %v", err)
		}

		// New sessions on the same connection must not be recorded either
		secondSession, err := bastionConn.NewSession()
		if err != nil {
			t.Fatalf("failed to create second session: %v", err)
		}
		if _, err := secondSession.Output("echo also-not-recorded"); err != nil {
			t.Fatalf("failed to execute command in second session: %v", err)
		}
		_ = secondSession.Close()
		_ = session.Close()

		// No new recordings may appear
		if err := waitFor(2*time.Second, func() error {
			if formalFiles := globRecordings(t, recordingsDir, "*.cast.gz"); len(formalFiles) != 1 {
				return fmt.Errorf("expected still 1 formal recording, got %d", len(formalFiles))
			}
			if tmpFiles := globRecordings(t, recordingsDir, "*.cast.gz.tmp"); len(tmpFiles) != 0 {
				return fmt.Errorf("expected no temporary recordings, got %d", len(tmpFiles))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("reload_revoked_finalizes_recording", func(t *testing.T) {
		cli, cliPublicKey, err := setupClient(t)
		if err != nil {
			t.Fatalf("failed to setup client: %v", err)
		}
		cli.User = fmt.Sprintf("alice@%s", mockAddr)
		cliAuthorizedKeyStr := marshalAuthorizedKey(cliPublicKey)

		recordingsDir := t.TempDir()
		bastionSrv, err := setupBastionServer(t,
			fmt.Sprintf(`permitconnect="alice@%s" %s`, mockAddr, cliAuthorizedKeyStr),
			fmt.Sprintf("%s %s", mockAddr, mockAuthorizedKeyStr),
			func(srv *Server) error {
				srv.config.RecordingsDir = recordingsDir
				return nil
			},
		)
		if err != nil {
			t.Fatalf("failed to setup bastion server: %v", err)
		}
		bastionCfg := bastionSrv.Config()

		bastionConn, err := connectToServer(t, cli, bastionSrv)
		if err != nil {
			t.Fatalf("failed to connect to server: %v", err)
		}

		session, stdin, stdout, err := createShellSession(t, bastionConn)
		if err != nil {
			t.Fatalf("failed to create shell session: %v", err)
		}
		if err := waitForInitialPrompt(2*time.Second, t, stdout); err != nil {
			t.Fatalf("failed to wait for initial prompt: %v", err)
		}
		if _, err := executeShellCommand(t, stdin, stdout, "echo before-revoke"); err != nil {
			t.Fatalf("failed to execute command: %v", err)
		}

		if err := waitFor(5*time.Second, func() error {
			if tmpFiles := globRecordings(t, recordingsDir, "*.cast.gz.tmp"); len(tmpFiles) != 1 {
				return fmt.Errorf("expected 1 temporary recording, got %d", len(tmpFiles))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Revoke the key; the connection must be closed and its recording
		// gracefully finalized instead of truncated
		if err := os.WriteFile(bastionCfg.AuthorizedKeysFile, []byte(""), 0600); err != nil {
			t.Fatal(err)
		}

		if err := waitForSessionEnd(30*time.Second, t, session); err != nil {
			t.Fatal(err)
		}

		if err := waitFor(5*time.Second, func() error {
			formalFiles := globRecordings(t, recordingsDir, "*.cast.gz")
			if len(formalFiles) != 1 {
				return fmt.Errorf("expected 1 formal recording, got %d", len(formalFiles))
			}
			if tmpFiles := globRecordings(t, recordingsDir, "*.cast.gz.tmp"); len(tmpFiles) != 0 {
				return fmt.Errorf("expected no temporary recordings, got %d", len(tmpFiles))
			}
			content, err := readGzipFile(formalFiles[0])
			if err != nil {
				return fmt.Errorf("finalized recording is not readable: %w", err)
			}
			if !strings.Contains(string(content), "before-revoke") {
				return fmt.Errorf("finalized recording misses session output: %q", string(content))
			}
			if !strings.Contains(string(content), `,"x","`) {
				return fmt.Errorf("finalized recording misses exit event: %q", string(content))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("denied_connection_leaves_no_recording", func(t *testing.T) {
		cli, _, err := setupClient(t)
		if err != nil {
			t.Fatalf("failed to setup client: %v", err)
		}
		cli.User = fmt.Sprintf("alice@%s", mockAddr)

		_, otherPublicKey, err := setupClient(t)
		if err != nil {
			t.Fatalf("failed to setup other client: %v", err)
		}

		recordingsDir := t.TempDir()
		bastionSrv, err := setupBastionServer(t,
			fmt.Sprintf(`permitconnect="alice@%s" %s`, mockAddr, marshalAuthorizedKey(otherPublicKey)),
			fmt.Sprintf("%s %s", mockAddr, mockAuthorizedKeyStr),
			func(srv *Server) error {
				srv.config.RecordingsDir = recordingsDir
				return nil
			},
		)
		if err != nil {
			t.Fatalf("failed to setup bastion server: %v", err)
		}

		if _, err := ssh.Dial("tcp", bastionSrv.Address().String(), cli); err == nil {
			t.Fatal("expected connection to be denied")
		}

		if files := globRecordings(t, recordingsDir, "*.cast.gz"); len(files) != 0 {
			t.Fatalf("expected no formal recordings, got %d", len(files))
		}
		if files := globRecordings(t, recordingsDir, "*.cast.gz.tmp"); len(files) != 0 {
			t.Fatalf("expected no temporary recordings, got %d", len(files))
		}
	})

	t.Run("concurrent_sessions_are_independent", func(t *testing.T) {
		cli, cliPublicKey, err := setupClient(t)
		if err != nil {
			t.Fatalf("failed to setup client: %v", err)
		}
		cli.User = fmt.Sprintf("alice@%s", mockAddr)
		cliAuthorizedKeyStr := marshalAuthorizedKey(cliPublicKey)

		recordingsDir := t.TempDir()
		bastionSrv, err := setupBastionServer(t,
			fmt.Sprintf(`permitconnect="alice@%s" %s`, mockAddr, cliAuthorizedKeyStr),
			fmt.Sprintf("%s %s", mockAddr, mockAuthorizedKeyStr),
			func(srv *Server) error {
				srv.config.RecordingsDir = recordingsDir
				return nil
			},
		)
		if err != nil {
			t.Fatalf("failed to setup bastion server: %v", err)
		}

		bastionConn, err := connectToServer(t, cli, bastionSrv)
		if err != nil {
			t.Fatalf("failed to connect to server: %v", err)
		}

		exitCodes := []int{11, 22, 33}
		var wg sync.WaitGroup
		errs := make([]error, len(exitCodes))
		for i, code := range exitCodes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				session, err := bastionConn.NewSession()
				if err != nil {
					errs[i] = err
					return
				}
				defer func() { _ = session.Close() }()
				err = session.Run(fmt.Sprintf("exit %d", code))
				if exitErr, ok := err.(*ssh.ExitError); !ok || exitErr.ExitStatus() != code {
					errs[i] = fmt.Errorf("expected exit status %d, got %v", code, err)
				}
			}()
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}

		if err := waitFor(5*time.Second, func() error {
			formalFiles := globRecordings(t, recordingsDir, "*.cast.gz")
			if len(formalFiles) != len(exitCodes) {
				return fmt.Errorf("expected %d formal recordings, got %d", len(exitCodes), len(formalFiles))
			}
			if tmpFiles := globRecordings(t, recordingsDir, "*.cast.gz.tmp"); len(tmpFiles) != 0 {
				return fmt.Errorf("expected no temporary recordings, got %d", len(tmpFiles))
			}

			seenSeqs := map[string]bool{}
			seenPairs := map[string]bool{}
			for _, file := range formalFiles {
				content, err := readGzipFile(file)
				if err != nil {
					return fmt.Errorf("recording is not readable: %w", err)
				}
				lines := strings.Split(string(content), "\n")
				if len(lines) < 2 {
					return fmt.Errorf("recording has too few lines: %q", string(content))
				}
				header := lines[0]
				if !strings.Contains(header, `"session_id"`) || !strings.Contains(header, `"fingerprint"`) {
					return fmt.Errorf("recording misses attribution metadata: %q", header)
				}
				var seq string
				for _, marker := range []string{`"session_seq":1`, `"session_seq":2`, `"session_seq":3`} {
					if strings.Contains(header, marker) {
						seq = marker
					}
				}
				if seq == "" {
					return fmt.Errorf("recording misses session sequence: %q", header)
				}
				seenSeqs[seq] = true

				// The exit status of each recording must match its own command
				matched := false
				for _, code := range exitCodes {
					if strings.Contains(header, fmt.Sprintf(`"command":"exit %d"`, code)) {
						if !strings.Contains(string(content), fmt.Sprintf(`,"x","%d"]`, code)) {
							return fmt.Errorf("recording of 'exit %d' has wrong exit event: %q", code, string(content))
						}
						seenPairs[fmt.Sprintf("exit %d", code)] = true
						matched = true
					}
				}
				if !matched {
					return fmt.Errorf("recording misses command metadata: %q", header)
				}
			}
			if len(seenSeqs) != len(exitCodes) {
				return fmt.Errorf("expected %d distinct session sequences, got %d", len(exitCodes), len(seenSeqs))
			}
			if len(seenPairs) != len(exitCodes) {
				return fmt.Errorf("expected %d distinct command/exit pairs, got %d", len(exitCodes), len(seenPairs))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}
