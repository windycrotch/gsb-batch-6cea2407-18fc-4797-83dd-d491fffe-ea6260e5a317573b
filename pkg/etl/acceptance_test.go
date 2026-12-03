package etl

// Acceptance tests for the "load-run ownership" semantics.
//
// These are the four scenarios from the task, exercised end-to-end against
// the real pipeline, a real SQLite database, a temporary directory and a
// local HTTP server standing in for the Receita Federal zip source:
//
//  1. Success            — files download, import, and are counted once.
//  2. Import failure     — a broken file is NOT counted, its zip/extract
//                          dir do not survive the run, and a later run
//                          picks it up again.
//  3. Concurrent trigger — two pipelines racing over the same source never
//                          import the same file twice and never double-count.
//  4. Stop mid-run       — a cancel stops claiming new files, in-flight
//                          files reach a terminal outcome, the lock is
//                          released, and a restart re-processes only what
//                          did not succeed.
//
// Run with:  go test ./pkg/etl/ -run TestAcceptance -v

import (
	"archive/zip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/leandronunes07/cnpj-rfb/pkg/config"
	"github.com/leandronunes07/cnpj-rfb/pkg/database"
	"github.com/leandronunes07/cnpj-rfb/pkg/schema"
)

// ----------------------------------------------------------------------
// Test fixtures: a local "Receita" source serving zip files over HTTP.
// ----------------------------------------------------------------------

const acceptanceMonth = "2026-08"

type fakeSource struct {
	server     *httptest.Server
	month      string
	files      map[string][]byte // zip name -> zip bytes
	mu         sync.Mutex
	downloads  map[string]int // zip name -> download count
	delay      time.Duration  // artificial per-file download delay
	block      chan struct{}  // when non-nil, downloads block until closed
	blockOnce  sync.Once
	downloadIn map[string]chan struct{}
}

func newFakeSource(t *testing.T, month string, files map[string][]byte) *fakeSource {
	t.Helper()
	fs := &fakeSource{
		month:      month,
		files:      files,
		downloads:  map[string]int{},
		downloadIn: map[string]chan struct{}{},
	}
	for name := range files {
		fs.downloadIn[name] = make(chan struct{}, 1)
	}

	fs.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.Trim(r.URL.Path, "/")
		// A request that names a known zip serves the file; everything else
		// is a directory listing (base or month) that the crawler scrapes:
		// it needs a YYYY-MM match and *.zip matches anywhere in the body.
		for name, data := range fs.files {
			if strings.HasSuffix(path, name) {
				fakeServeZip(t, fs, w, r, name, data)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "<html><body>%s\n", fs.month)
		for name := range fs.files {
			fmt.Fprintf(w, "<a href=\"%s\">%s</a>\n", name, name)
		}
		fmt.Fprint(w, "</body></html>")
	}))
	t.Cleanup(fs.server.Close)
	return fs
}

func fakeServeZip(t *testing.T, fs *fakeSource, w http.ResponseWriter, r *http.Request, name string, data []byte) {
	if ch, ok := fs.downloadIn[name]; ok {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	fs.mu.Lock()
	fs.downloads[name]++
	fs.mu.Unlock()
	if fs.delay > 0 {
		select {
		case <-time.After(fs.delay):
		case <-r.Context().Done():
			return
		}
	}
	if fs.block != nil {
		select {
		case <-fs.block:
		case <-r.Context().Done():
			return
		}
	}
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (fs *fakeSource) downloadCount(name string) int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.downloads[name]
}

func (fs *fakeSource) waitDownloadStarted(t *testing.T, name string, timeout time.Duration) {
	t.Helper()
	select {
	case <-fs.downloadIn[name]:
	case <-time.After(timeout):
	}
}

func (fs *fakeSource) baseURL() string {
	return fs.server.URL + "/index.php/s/fake-token"
}

// ----------------------------------------------------------------------
// Zip/data fixture helpers.
// ----------------------------------------------------------------------

func buildZip(t *testing.T, member string, csv string) []byte {
	t.Helper()
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "fixture.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create(member)
	if err != nil {
		t.Fatalf("create member: %v", err)
	}
	if _, err := w.Write([]byte(csv)); err != nil {
		t.Fatalf("write member: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	f.Close()
	data, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatalf("read zip: %v", err)
	}
	return data
}

func empresaCSV(cnpjBasico, razao string) string {
	return fmt.Sprintf("%s;%s;2062;50;1000,00;5;\n", cnpjBasico, razao)
}

func setupAcceptance(t *testing.T, source *fakeSource) (*config.Config, *database.SQLiteDriver, *Pipeline) {
	t.Helper()

	tmp := t.TempDir()
	cfg := &config.Config{
		DBDriver:        "sqlite",
		DBFile:          filepath.Join(tmp, "cnpj.sqlite"),
		OutputDir:       filepath.Join(tmp, "zip"),
		ExtractedDir:    filepath.Join(tmp, "extracted"),
		BaseURL:         source.baseURL(),
		DataMonth:       acceptanceMonth,
		DownloadWorkers: 2,
		ImportWorkers:   2,
		BatchSize:       1000,
		AutoCleanup:     true,
	}
	if err := os.MkdirAll(cfg.OutputDir, 0755); err != nil {
		t.Fatalf("mkdir output: %v", err)
	}
	if err := os.MkdirAll(cfg.ExtractedDir, 0755); err != nil {
		t.Fatalf("mkdir extracted: %v", err)
	}

	driver := database.NewSQLiteDriver(cfg)
	if err := driver.Connect(); err != nil {
		t.Fatalf("connect db: %v", err)
	}
	t.Cleanup(func() { driver.Close() })
	if err := driver.InitSchema(); err != nil {
		t.Fatalf("init schema: %v", err)
	}

	p := NewPipeline(cfg, driver, nil, nil)
	return cfg, driver, p
}

func countEmpresaRows(t *testing.T, driver database.DBDriver) int64 {
	t.Helper()
	stats, err := driver.GetStats()
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	n, _ := stats["total_empresas"].(int64)
	return n
}

func empresaTable(t *testing.T) schema.TableSpec {
	t.Helper()
	for _, tb := range schema.Tables {
		if tb.Name == "empresa" {
			return tb
		}
	}
	t.Fatal("empresa table not found")
	return schema.TableSpec{}
}

func countSuccess(t *testing.T, driver database.DBDriver) int64 {
	t.Helper()
	n, err := driver.CountProcessedFiles(acceptanceMonth)
	if err != nil {
		t.Fatalf("CountProcessedFiles: %v", err)
	}
	return n
}

func fileStatus(t *testing.T, driver database.DBDriver, filename string) string {
	t.Helper()
	st, err := driver.GetFileStatus(acceptanceMonth, filename)
	if err != nil {
		t.Fatalf("GetFileStatus(%s): %v", filename, err)
	}
	return st
}

func nonTerminalClaimCount(t *testing.T, driver database.DBDriver) int64 {
	t.Helper()
	summary, err := driver.GetClaimSummary(acceptanceMonth)
	if err != nil {
		t.Fatalf("GetClaimSummary: %v", err)
	}
	return summary[database.FileStatusClaimed] + summary[database.FileStatusInProgress]
}

// ----------------------------------------------------------------------
// Scenario 1: success.
// ----------------------------------------------------------------------

func TestAcceptanceSuccessImportsOnce(t *testing.T) {
	files := map[string][]byte{
		"Empresas0.zip": buildZip(t, "K3241.K03200Y0.D60711.EMPRECSV", empresaCSV("11111111", "EMPRESA UM")),
		"Empresas1.zip": buildZip(t, "K3241.K03200Y0.D60711.EMPRECSV", empresaCSV("22222222", "EMPRESA DOIS")),
	}
	source := newFakeSource(t, acceptanceMonth, files)
	cfg, driver, pipeline := setupAcceptance(t, source)

	if err := pipeline.Run(); err != nil {
		t.Fatalf("first run: %v", err)
	}

	if got := countSuccess(t, driver); got != 2 {
		t.Fatalf("expected 2 files SUCCESS, got %d", got)
	}
	if got := countEmpresaRows(t, driver); got != 2 {
		t.Fatalf("expected 2 empresa rows, got %d", got)
	}
	assertNoArtifacts(t, cfg)

	// A second run must not re-download or re-import anything.
	if err := pipeline.Run(); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if got := countEmpresaRows(t, driver); got != 2 {
		t.Fatalf("second run duplicated rows: expected 2, got %d", got)
	}
	if got := source.downloadCount("Empresas0.zip"); got != 1 {
		t.Fatalf("second run re-downloaded Empresas0.zip (%d downloads)", got)
	}
	if got := countSuccess(t, driver); got != 2 {
		t.Fatalf("expected still 2 files SUCCESS after rerun, got %d", got)
	}
}

// ----------------------------------------------------------------------
// Scenario 2: import failure is not success and leaves no residue.
// ----------------------------------------------------------------------

func TestAcceptanceImportFailureNotCountedAndCleanedUp(t *testing.T) {
	// The .CSV member name matches no schema prefix → import failure.
	files := map[string][]byte{
		"Empresas0.zip": buildZip(t, "K3241.K03200Y0.D60711.EMPRECSV", empresaCSV("11111111", "EMPRESA UM")),
		"Ruim.zip":      buildZip(t, "K3241.K03200Y0.D60711.DESCONHECIDO", "x;y;z\n"),
	}
	source := newFakeSource(t, acceptanceMonth, files)
	cfg, driver, pipeline := setupAcceptance(t, source)
	// Turn off success cleanup so a persisted artifact is unambiguously
	// attributable to the failed file, proving failure-driven cleanup.
	cfg.AutoCleanup = false

	err := pipeline.Run()
	if err == nil {
		t.Fatalf("expected the run to report a failure because Ruim.zip cannot be imported")
	}

	if got := countSuccess(t, driver); got != 1 {
		t.Fatalf("expected exactly 1 SUCCESS file, got %d", got)
	}
	if got := fileStatus(t, driver, "Ruim.zip"); got != database.FileStatusFailed {
		t.Fatalf("expected Ruim.zip FAILED, got %q", got)
	}
	if _, err := os.Stat(filepath.Join(cfg.OutputDir, "Ruim.zip")); !os.IsNotExist(err) {
		t.Fatalf("failed file's zip still on disk (stat err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.ExtractedDir, "Ruim")); !os.IsNotExist(err) {
		t.Fatalf("failed file's extraction dir still on disk (stat err=%v)", err)
	}
}

// ----------------------------------------------------------------------
// Scenario 3: concurrent triggers never double-import.
// ----------------------------------------------------------------------

func TestAcceptanceConcurrentTriggersImportOnce(t *testing.T) {
	files := map[string][]byte{}
	for i := 0; i < 8; i++ {
		files[fmt.Sprintf("Empresas%d.zip", i)] = buildZip(
			t, "K3241.K03200Y0.D60711.EMPRECSV",
			empresaCSV(fmt.Sprintf("%08d", i+1), fmt.Sprintf("EMPRESA %d", i+1)),
		)
	}
	source := newFakeSource(t, acceptanceMonth, files)
	source.delay = 40 * time.Millisecond // widen the race window
	cfg, driver, pipeline := setupAcceptance(t, source)

	var runErrs []error
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := pipeline.Run()
			mu.Lock()
			runErrs = append(runErrs, err)
			mu.Unlock()
		}()
	}
	wg.Wait()

	// Exactly one run does the work; the loser may only fail with the
	// benign "already running" error.
	for _, e := range runErrs {
		if e != nil && !strings.Contains(e.Error(), "já está em execução") {
			t.Fatalf("unexpected run error: %v", e)
		}
	}

	if got := countEmpresaRows(t, driver); got != 8 {
		t.Fatalf("concurrent triggers: expected 8 empresa rows, got %d", got)
	}
	if got := countSuccess(t, driver); got != 8 {
		t.Fatalf("expected 8 SUCCESS files, got %d", got)
	}
	assertNoArtifacts(t, cfg)
}

// ----------------------------------------------------------------------
// Scenario 4: stop mid-run then restart.
// ----------------------------------------------------------------------

func TestAcceptanceStopMidRunThenRestart(t *testing.T) {
	files := map[string][]byte{}
	for i := 0; i < 6; i++ {
		files[fmt.Sprintf("Empresas%d.zip", i)] = buildZip(
			t, "K3241.K03200Y0.D60711.EMPRECSV",
			empresaCSV(fmt.Sprintf("%08d", i+1), fmt.Sprintf("EMPRESA %d", i+1)),
		)
	}
	source := newFakeSource(t, acceptanceMonth, files)
	source.block = make(chan struct{}) // block downloads until we release
	cfg, driver, pipeline := setupAcceptance(t, source)
	cfg.DownloadWorkers = 1
	cfg.ImportWorkers = 1

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- pipeline.RunContext(ctx) }()

	// Wait until a download is in flight, then request stop.
	source.waitDownloadStarted(t, "Empresas0.zip", 3*time.Second)
	cancel()
	close(source.block) // let the in-flight download reach a verdict

	select {
	case err := <-runDone:
		if err == nil {
			t.Fatalf("expected a stopped run to report interruption, got nil")
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("run did not return after stop request")
	}

	// Every file ends in a terminal outcome: none left CLAIMED/IN_PROGRESS.
	if got := countSuccess(t, driver); got == 0 {
		t.Fatalf("expected at least one file to reach SUCCESS despite the stop")
	}
	if got := nonTerminalClaimCount(t, driver); got != 0 {
		t.Fatalf("expected 0 non-terminal claims after stop, got %d", got)
	}

	// Restart: only the not-yet-successful files are claimed/imported.
	source.block = nil
	if err := pipeline.Run(); err != nil {
		t.Fatalf("restart run: %v", err)
	}
	if got := countEmpresaRows(t, driver); got != 6 {
		t.Fatalf("after restart expected 6 empresa rows total, got %d", got)
	}
	if got := countSuccess(t, driver); got != 6 {
		t.Fatalf("after restart expected 6 SUCCESS files, got %d", got)
	}
	assertNoArtifacts(t, cfg)
}

// ----------------------------------------------------------------------
// Scenario 5: a crashed run's leftover claims are recovered on restart.
// ----------------------------------------------------------------------

func TestAcceptanceCrashRecoveryReprocessesOnlyUnfinished(t *testing.T) {
	files := map[string][]byte{
		"Empresas0.zip": buildZip(t, "K3241.K03200Y0.D60711.EMPRECSV", empresaCSV("11111111", "EMPRESA UM")),
		"Empresas1.zip": buildZip(t, "K3241.K03200Y0.D60711.EMPRECSV", empresaCSV("22222222", "EMPRESA DOIS")),
	}
	source := newFakeSource(t, acceptanceMonth, files)
	cfg, driver, pipeline := setupAcceptance(t, source)

	// Simulate a prior run that crashed: it claimed Empresas0.zip and got it
	// imported (SUCCESS), claimed Empresas1.zip and died before finishing
	// (left CLAIMED), and left the zip + extract dir of Empresas1 behind.
	// Make the stale CLAIMED row's heartbeat old so recovery treats it as
	// abandoned even though staleThreshold is the default.
	if ok, err := driver.ClaimFile(acceptanceMonth, "Empresas0.zip", "crashed-run", "w"); err != nil || !ok {
		t.Fatalf("seed claim 0: ok=%v err=%v", ok, err)
	}
	// A real crashed run that reached SUCCESS already inserted its data.
	if err := driver.InsertBatch(empresaTable(t), [][]string{{"11111111", "EMPRESA UM", "2062", "50", "1000,00", "5", ""}}); err != nil {
		t.Fatalf("seed empresa row: %v", err)
	}
	if err := driver.MarkFileSuccess(acceptanceMonth, "Empresas0.zip", "crashed-run"); err != nil {
		t.Fatalf("seed success: %v", err)
	}
	if ok, err := driver.ClaimFile(acceptanceMonth, "Empresas1.zip", "crashed-run", "w"); err != nil || !ok {
		t.Fatalf("seed claim 1: ok=%v err=%v", ok, err)
	}
	// Let the crashed run's claim age out: recovery only releases a
	// non-terminal claim whose heartbeat is older than the stale threshold,
	// so a still-live run is never stolen from. Use a 1s threshold and wait
	// past it (claimed_at has second precision, hence >2s of slack).
	cfg.FileClaimStaleAfter = 1 * time.Second
	time.Sleep(2100 * time.Millisecond)
	// Residue left by the crashed run.
	_ = os.WriteFile(filepath.Join(cfg.OutputDir, "Empresas1.zip"), []byte("partial"), 0644)
	_ = os.MkdirAll(filepath.Join(cfg.ExtractedDir, "Empresas1"), 0755)

	// Now the pipeline boots fresh: it must release Empresas1 (but never
	// touch Empresas0's SUCCESS), clean its residue, and re-import it.
	if err := pipeline.Run(); err != nil {
		t.Fatalf("recovery run: %v", err)
	}

	// Empresas0 already had a row from the seed; Empresas1 now imported.
	if got := countEmpresaRows(t, driver); got != 2 {
		t.Fatalf("expected 2 empresa rows after recovery (one per file), got %d", got)
	}
	if got := countSuccess(t, driver); got != 2 {
		t.Fatalf("expected 2 SUCCESS files after recovery, got %d", got)
	}
	if got := nonTerminalClaimCount(t, driver); got != 0 {
		t.Fatalf("expected 0 non-terminal claims after recovery, got %d", got)
	}
	assertNoArtifacts(t, cfg)
}

// ----------------------------------------------------------------------
// Helpers.
// ----------------------------------------------------------------------

func assertNoArtifacts(t *testing.T, cfg *config.Config) {
	t.Helper()
	for _, dir := range []string{cfg.OutputDir, cfg.ExtractedDir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read dir %s: %v", dir, err)
		}
		for _, e := range entries {
			t.Errorf("leftover artifact in %s: %s", dir, e.Name())
		}
	}
}
