package api

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/leandronunes07/cnpj-rfb/pkg/config"
	"github.com/leandronunes07/cnpj-rfb/pkg/database"
)

// TestStatsProcessedFileCountMatchesTerminalOutcomes verifies the number the
// status endpoint reports as "arquivos_processados" comes strictly from
// SUCCESS rows: in-flight (CLAIMED) and failed (FAILED) files are excluded,
// so the counter can never disagree with the actual import outcome.
func TestStatsProcessedFileCountMatchesTerminalOutcomes(t *testing.T) {
	tmp, err := os.MkdirTemp("", "api_stats_*")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	defer os.RemoveAll(tmp)

	cfg := &config.Config{
		DBDriver: "sqlite",
		DBFile:   filepath.Join(tmp, "cnpj.sqlite"),
		APIToken: "test-token",
	}
	driver := database.NewSQLiteDriver(cfg)
	if err := driver.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer driver.Close()
	if err := driver.InitSchema(); err != nil {
		t.Fatalf("init schema: %v", err)
	}

	const month = "2026-08"
	// two SUCCESS, one FAILED, one still CLAIMED.
	for _, f := range []string{"a.zip", "b.zip"} {
		if ok, err := driver.ClaimFile(month, f, "run-1", "w"); err != nil || !ok {
			t.Fatalf("claim %s: ok=%v err=%v", f, ok, err)
		}
		if err := driver.MarkFileSuccess(month, f, "run-1"); err != nil {
			t.Fatalf("mark success %s: %v", f, err)
		}
	}
	if ok, _ := driver.ClaimFile(month, "c.zip", "run-1", "w"); !ok {
		t.Fatal("claim c.zip")
	}
	_ = driver.MarkFileFailed(month, "c.zip", "run-1")
	if ok, _ := driver.ClaimFile(month, "d.zip", "run-1", "w"); !ok {
		t.Fatal("claim d.zip")
	}

	h := NewAPIHandler(cfg, driver, nil, nil, nil)
	stats, err := h.cachedStats()
	if err != nil {
		t.Fatalf("cachedStats: %v", err)
	}
	if got := stats["arquivos_processados"]; got != int64(2) {
		t.Fatalf("arquivos_processados = %v (%T), want 2", got, got)
	}
	if got := stats["competencia_arquivos"]; got != month {
		t.Fatalf("competencia_arquivos = %v, want %q", got, month)
	}
	estados, ok := stats["arquivos_estados"].(map[string]int64)
	if !ok {
		t.Fatalf("arquivos_estados missing/typed wrong: %T", stats["arquivos_estados"])
	}
	if estados[database.FileStatusSuccess] != 2 ||
		estados[database.FileStatusFailed] != 1 ||
		estados[database.FileStatusClaimed] != 1 {
		t.Fatalf("unexpected estados: %+v", estados)
	}
}
