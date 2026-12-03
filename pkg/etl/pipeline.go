package etl

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/leandronunes07/cnpj-rfb/pkg/config"
	"github.com/leandronunes07/cnpj-rfb/pkg/crawler"
	"github.com/leandronunes07/cnpj-rfb/pkg/database"
	"github.com/leandronunes07/cnpj-rfb/pkg/downloader"
	"github.com/leandronunes07/cnpj-rfb/pkg/extractor"
	"github.com/leandronunes07/cnpj-rfb/pkg/lock"
	"github.com/leandronunes07/cnpj-rfb/pkg/schema"
	"github.com/leandronunes07/cnpj-rfb/pkg/search"
)

type Pipeline struct {
	cfg          *config.Config
	db           database.DBDriver
	crawler      *crawler.ReceitaCrawler
	downloader   *downloader.Downloader
	extractor    *extractor.Extractor
	runLock      lock.PipelineLock
	searchClient *search.Client // nil when Meilisearch isn't configured

	// activeMu guards activeStop, the cancel func of the run currently in
	// flight (nil when idle), and the idle signal used by WaitForIdle.
	activeMu    sync.Mutex
	activeStop  context.CancelFunc
	activeRunID string
	idleDone    chan struct{} // closed when no run is in flight
}

// NewPipeline wires up the pipeline.
//
// redisClient may be nil — in that case the "only one execution at a time"
// guard is an in-process lock, which is all a single-instance deployment
// needs. Pass a real client when the app runs as multiple instances/
// replicas against the same database, so the guard actually holds across
// processes instead of just within one.
//
// searchClient may be nil — in that case GET /api/v1/busca stays on the
// SQL-based search path (see pkg/database) unchanged. Pass a real client to
// have the pipeline keep a Meilisearch index in sync after every successful
// run, which the API then prefers when available.
func NewPipeline(cfg *config.Config, db database.DBDriver, redisClient *redis.Client, searchClient *search.Client) *Pipeline {
	rc := crawler.NewReceitaCrawler(cfg.BaseURL)

	var runLock lock.PipelineLock
	if redisClient != nil {
		runLock = lock.NewRedis(redisClient, "cnpjrbf:pipeline:lock")
	} else {
		runLock = lock.NewLocal()
	}

	return &Pipeline{
		cfg:          cfg,
		db:           db,
		crawler:      rc,
		downloader:   downloader.NewDownloader(cfg.DownloadWorkers, rc.Token),
		extractor:    extractor.NewExtractor(),
		runLock:      runLock,
		searchClient: searchClient,
		idleDone:     closedChan(),
	}
}

func closedChan() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

// staleClaimThreshold is how long a non-terminal claim may go without a
// heartbeat before another run may consider it abandoned. It is deliberately
// well above the heartbeat interval so a live-but-busy run is never mistaken
// for a dead one.
func (p *Pipeline) staleClaimThreshold() time.Duration {
	if p.cfg.FileClaimStaleAfter > 0 {
		return p.cfg.FileClaimStaleAfter
	}
	return defaultStaleClaimThreshold
}

// heartbeatClaims refreshes this run's non-terminal claims periodically
// until ctx is cancelled. Errors are logged and otherwise ignored — a missed
// heartbeat just makes the claim older; the run itself is still alive and
// keeps importing.
func (p *Pipeline) heartbeatClaims(ctx context.Context, runID string) {
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := p.db.HeartbeatFileClaims(runID); err != nil {
				log.Printf("[ETL Pipeline] Warning ao renovar heartbeat de claims (run %s): %v", runID, err)
			}
		}
	}
}

// RequestStop asks the run currently in flight (if any) to stop picking up
// new files. Already-claimed files keep running until they reach SUCCESS or
// FAILED; the run then releases its lock and returns. Calling this while no
// run is active is a no-op. Safe to call more than once / from a signal
// handler.
func (p *Pipeline) RequestStop() {
	p.activeMu.Lock()
	stop := p.activeStop
	p.activeMu.Unlock()
	if stop != nil {
		log.Println("[ETL Pipeline] Parada solicitada: não serão mais reclamados arquivos; aguardando os arquivos em processamento terminarem...")
		stop()
	}
}

// WaitForIdle blocks until no pipeline run is in flight (or ctx is done).
// Used at shutdown so the process does not exit while a run is still
// settling its already-claimed files.
func (p *Pipeline) WaitForIdle(ctx context.Context) {
	p.activeMu.Lock()
	done := p.idleDone
	p.activeMu.Unlock()

	select {
	case <-done:
	case <-ctx.Done():
	}
}

// Run executes the ETL pipeline with no external cancellation. Equivalent to
// RunContext(context.Background()).
func (p *Pipeline) Run() error {
	return p.RunContext(context.Background())
}

// RunContext executes the ETL pipeline. It refuses to run concurrently with
// itself: only one of the boot goroutine, the cron scheduler, and manual API
// triggers — across every instance of the app sharing the same lock — can be
// importing data at any given time.
//
// Ownership model: every run gets a unique runID. Before a file is
// downloaded it is atomically claimed in the database for this runID; from
// that point until the file reaches SUCCESS or FAILED it provably belongs to
// this run. A file already claimed by another (possibly concurrent) run is
// skipped instead of imported twice. On cancellation (ctx or RequestStop)
// the run stops claiming new files, waits for all in-flight imports to reach
// a terminal outcome, marks any never-started claimed file FAILED (so it
// re-enters the pending set next run), then releases the lock. A file is
// only counted as processed when it actually reached SUCCESS.
func (p *Pipeline) RunContext(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	acquired, err := p.runLock.TryAcquire(ctx)
	if err != nil {
		return fmt.Errorf("erro ao adquirir lock de execução do pipeline: %w", err)
	}
	if !acquired {
		log.Println("[ETL Pipeline] Execução já em andamento (nesta instância ou em outra), ignorando novo disparo concorrente.")
		return fmt.Errorf("pipeline já está em execução")
	}
	defer p.runLock.Release(context.Background())

	runID := newRunID()

	// Register this run's cancel func so RequestStop can reach it.
	p.activeMu.Lock()
	p.activeStop = cancel
	p.activeRunID = runID
	p.idleDone = make(chan struct{})
	p.activeMu.Unlock()
	defer func() {
		p.activeMu.Lock()
		if p.activeRunID == runID {
			p.activeStop = nil
			p.activeRunID = ""
		}
		close(p.idleDone)
		p.idleDone = closedChan()
		p.activeMu.Unlock()
	}()

	log.Println("==================================================================")
	log.Printf("[ETL Pipeline] Iniciando rotina de verificação e carga de dados CNPJ (run %s)", runID)
	log.Println("==================================================================")

	// Recover files left in a non-terminal state by a run that has been
	// dead for longer than staleClaimThreshold — it crashed, was OOM-killed,
	// or exited hard before graceful shutdown could settle its files. A
	// claim is only considered abandoned when its heartbeat is stale, so
	// a genuinely live run (even a slow one) keeps ownership. Recovered
	// files are NOT counted as processed; their rows are released so this
	// run re-claims them, and their leftover download/extraction artifacts
	// are removed here.
	released, err := p.db.RecoverInterruptedRuns(runID, time.Now().Add(-p.staleClaimThreshold()))
	if err != nil {
		log.Printf("[ETL Pipeline] Warning ao recuperar execuções interrompidas: %v", err)
	}
	for _, claim := range released {
		log.Printf("[ETL Pipeline] Recuperando arquivo %s da execução interrompida %s para reprocessamento.", claim.Filename, claim.RunID)
		p.cleanupArtifacts(claim.Filename)
	}

	// Keep every claim this run makes heartbeat-fresh, so another process
	// that thinks this run died does not recover files out from under it.
	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	defer stopHeartbeat()
	go p.heartbeatClaims(heartbeatCtx, runID)

	targetMonth := p.cfg.DataMonth
	if targetMonth == "" {
		latest, err := p.crawler.GetLatestMonth()
		if err != nil {
			return fmt.Errorf("erro ao verificar último mês na Receita: %w", err)
		}
		targetMonth = latest
	}

	log.Printf("[ETL Pipeline] Competência alvo identificada: %s", targetMonth)

	dataURL, zipFiles, err := p.crawler.ListZipFiles(targetMonth)
	if err != nil {
		return fmt.Errorf("erro ao listar arquivos zip para a competência %s: %w", targetMonth, err)
	}

	log.Printf("[ETL Pipeline] Encontrados %d arquivos .zip no servidor da Receita para %s.", len(zipFiles), targetMonth)

	// Build the work list, claiming each still-pending file for this run.
	// Claiming BEFORE download (not just before import) means the file is
	// owned by exactly one run from the moment it is picked up — a second
	// run triggered concurrently can neither download-and-import it nor
	// insert its rows. A SUCCESS file is never claimed (so never reimported);
	// a file claimed by another live run is skipped and left to that run.
	var tasks []downloader.DownloadTask
	var claimedFiles []string
	for _, zipName := range zipFiles {
		claimed, err := p.db.ClaimFile(targetMonth, zipName, runID, "pipeline")
		if err != nil {
			log.Printf("[ETL Pipeline] Warning ao reclamar arquivo %s: %v", zipName, err)
			continue
		}
		if !claimed {
			// Either already imported (SUCCESS) or currently owned by
			// another run. Distinguish for the log, but either way this run
			// must not touch it.
			processed, perr := p.db.IsFileProcessed(targetMonth, zipName)
			if perr == nil && processed {
				log.Printf("[ETL Pipeline] Arquivo %s já foi inserido no banco (ignorado).", zipName)
			} else {
				log.Printf("[ETL Pipeline] Arquivo %s já está reclamado por outra execução em andamento (ignorado).", zipName)
			}
			continue
		}

		fileURL, err := p.crawler.BuildFileURL(dataURL, zipName)
		if err != nil {
			log.Printf("[ETL Pipeline] Warning ao resolver URL para %s: %v", zipName, err)
			_ = p.db.MarkFileFailed(targetMonth, zipName, runID)
			continue
		}

		claimedFiles = append(claimedFiles, zipName)
		tasks = append(tasks, downloader.DownloadTask{
			URL:      fileURL,
			DestPath: filepath.Join(p.cfg.OutputDir, zipName),
			Filename: zipName,
		})
	}

	if len(tasks) == 0 {
		log.Printf("[ETL Pipeline] Nenhum arquivo pendente para a competência %s. Nenhuma ação necessária.", targetMonth)
		// Only record the competência as done when every file in it is
		// actually SUCCESS. When tasks is empty merely because another live
		// run holds the remaining files, this run must NOT stamp the month
		// as completed — that would claim a success it did not achieve.
		if allSuccess, aErr := p.allFilesSucceeded(targetMonth, zipFiles); aErr == nil && allSuccess {
			_ = p.db.SaveProcessedMonth(targetMonth)
			if err := p.db.EnsureIndexes(); err != nil {
				log.Printf("[ETL Pipeline] Warning ao garantir índices: %v", err)
			}
			return nil
		}
		return fmt.Errorf("nenhum arquivo pendente reclamável pela execução %s (arquivos em processamento por outra execução)", runID)
	}

	log.Printf("[ETL Pipeline] Encontrados %d arquivos pendentes para download e carga.", len(tasks))

	// Download & Stream Load Phase (Producer-Consumer desacoplado).
	// X workers de download alimentam a fila; Y workers de importação processam em paralelo.
	startTime := time.Now()

	downloadResults := make(chan downloader.DownloadResult, len(tasks))
	var importWg sync.WaitGroup
	var errMu sync.Mutex
	var importErrs []error

	importWorkers := p.cfg.ImportWorkers
	if importWorkers <= 0 {
		importWorkers = 1
	}

	log.Printf("[ETL Pipeline] Iniciando pool de importação com %d worker(s) (Download: %d worker(s))...", importWorkers, p.cfg.DownloadWorkers)

	for i := 1; i <= importWorkers; i++ {
		importWg.Add(1)
		go func(workerID int) {
			defer importWg.Done()
			for result := range downloadResults {
				if result.Err != nil {
					log.Printf("[Import Worker %d] ERRO ao baixar %s: %v", workerID, result.Task.Filename, result.Err)
					if err := p.db.MarkFileFailed(targetMonth, result.Task.Filename, runID); err != nil {
						log.Printf("[Import Worker %d] Warning ao marcar falha de %s: %v", workerID, result.Task.Filename, err)
					}
					p.cleanupArtifacts(result.Task.Filename)
					errMu.Lock()
					importErrs = append(importErrs, result.Err)
					errMu.Unlock()
					continue
				}

				err := p.importClaimedFile(result.Task, targetMonth, runID, workerID)
				if err != nil {
					log.Printf("[Import Worker %d] Arquivo %s terminou como FALHA: %v", workerID, result.Task.Filename, err)
					if mErr := p.db.MarkFileFailed(targetMonth, result.Task.Filename, runID); mErr != nil {
						log.Printf("[Import Worker %d] Warning ao marcar falha de %s: %v", workerID, result.Task.Filename, mErr)
					}
					errMu.Lock()
					importErrs = append(importErrs, err)
					errMu.Unlock()
					continue
				}

				if mErr := p.db.MarkFileSuccess(targetMonth, result.Task.Filename, runID); mErr != nil {
					log.Printf("[Import Worker %d] Warning ao registrar sucesso de %s: %v", workerID, result.Task.Filename, mErr)
					errMu.Lock()
					importErrs = append(importErrs, fmt.Errorf("falha ao registrar sucesso de %s: %w", result.Task.Filename, mErr))
					errMu.Unlock()
				}
			}
		}(i)
	}

	downloadErr := p.downloader.DownloadStreamToChannelContext(ctx, tasks, downloadResults)
	importWg.Wait()

	// Final sweep: any file still claimed but without a terminal outcome
	// (e.g. the run was stopped before its download started) is marked
	// FAILED here, so it re-enters the pending set and is never miscounted
	// as processed. MarkFileFailed is a no-op for files already SUCCESS or
	// FAILED (both driver implementations guard on status <> 'SUCCESS').
	for _, filename := range claimedFiles {
		if err := p.db.MarkFileFailed(targetMonth, filename, runID); err != nil {
			log.Printf("[ETL Pipeline] Warning ao finalizar estado de %s: %v", filename, err)
		}
	}

	stopped := ctx.Err() != nil

	if downloadErr != nil && !stopped {
		return fmt.Errorf("falha no pipeline de download: %w", downloadErr)
	}

	errMu.Lock()
	firstImportErr := error(nil)
	if len(importErrs) > 0 {
		firstImportErr = importErrs[0]
	}
	errMu.Unlock()

	processedCount, _ := p.db.CountProcessedFiles(targetMonth)
	summary, _ := p.db.GetClaimSummary(targetMonth)

	if stopped {
		log.Printf("[ETL Pipeline] Execução interrompida por parada solicitada. Arquivos concluídos nesta execução: %d. Estados: %v.", processedCount, summary)
		// A stopped run is not a failure of the data: whatever was imported
		// and confirmed stays confirmed, everything else is pending again.
		return fmt.Errorf("execução interrompida antes de concluir todos os arquivos")
	}

	if firstImportErr != nil {
		log.Printf("[ETL Pipeline] Pulando índices/sincronização: %d arquivo(s) falharam nesta execução.", len(importErrs))
		return fmt.Errorf("falha no pipeline de importação: %w", firstImportErr)
	}

	// Build secondary indexes now that the bulk load is done, instead of
	// maintaining them on every single insert during the load above.
	if err := p.db.EnsureIndexes(); err != nil {
		log.Printf("[ETL Pipeline] Warning ao garantir índices: %v", err)
	}

	// Keep the Meilisearch index in sync now that there's new data. This is
	// a full reindex, not incremental — simple and correct, and cheap
	// enough given the Receita Federal data only changes monthly. Only
	// triggered here (after real work happened this run), not on the
	// "nothing pending" early return above, so an unchanged day doesn't
	// pay for re-reading and re-pushing tens of millions of rows for
	// nothing.
	p.SyncSearchIndex()

	// Record success in etl_metadata
	if err := p.db.SaveProcessedMonth(targetMonth); err != nil {
		log.Printf("[ETL Pipeline] ERRO ao salvar metadados da competência %s: %v", targetMonth, err)
	} else {
		log.Printf("[ETL Pipeline] Competência %s registrada com sucesso!", targetMonth)
	}

	elapsed := time.Since(startTime)
	log.Printf("==================================================================")
	log.Printf("[ETL Pipeline] Processamento concluído com sucesso em %v! Arquivos confirmados: %d.", elapsed, processedCount)
	log.Printf("==================================================================")

	return nil
}

// allFilesSucceeded reports whether every listed file of a competência has a
// terminal SUCCESS outcome.
func (p *Pipeline) allFilesSucceeded(month string, files []string) (bool, error) {
	for _, f := range files {
		ok, err := p.db.IsFileProcessed(month, f)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

// newRunID returns a UUID-ish identifier unique per pipeline run, used as the
// durable owner of every file claim made during that run.
func newRunID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		// Effectively unreachable on real platforms; fall back to a
		// time-based id so a run still gets a distinct owner token.
		return fmt.Sprintf("run-%d", time.Now().UnixNano())
	}
	return "run-" + hex.EncodeToString(b)
}

const searchSyncPageSize = 5000

const (
	// heartbeatInterval is how often a running pipeline refreshes its
	// non-terminal file claims.
	heartbeatInterval = 30 * time.Second
	// defaultStaleClaimThreshold is how old a claim's heartbeat may be
	// before another run treats the owning run as dead and recovers the file.
	defaultStaleClaimThreshold = 5 * time.Minute
)

// SyncSearchIndex pushes every estabelecimento+empresa record into
// Meilisearch, paginated. It's a no-op (returns immediately) when no search
// client is configured. Safe to call on its own — main.go also calls this
// once at boot in the background, independent of Run(), so enabling
// Meilisearch on a deployment that already has fully-loaded data populates
// the index without waiting for the next month's new files to trigger it
// via Run() itself.
func (p *Pipeline) SyncSearchIndex() {
	if p.searchClient == nil {
		return
	}

	if err := p.searchClient.EnsureIndex(); err != nil {
		log.Printf("[Search] Warning ao configurar índice do Meilisearch: %v", err)
		return
	}

	log.Println("[Search] Sincronizando índice de busca (Meilisearch)...")
	start := time.Now()
	total := 0

	for offset := 0; ; offset += searchSyncPageSize {
		docs, hasMore, err := p.db.GetSearchDocuments(offset, searchSyncPageSize)
		if err != nil {
			log.Printf("[Search] ERRO ao ler página de documentos (offset %d) do banco: %v", offset, err)
			return
		}
		if len(docs) == 0 {
			break
		}

		searchDocs := make([]search.Document, len(docs))
		for i, d := range docs {
			searchDocs[i] = search.Document{
				CNPJ:         d.CNPJ,
				RazaoSocial:  d.RazaoSocial,
				NomeFantasia: d.NomeFantasia,
				UF:           d.UF,
				CNAE:         d.CNAE,
			}
		}

		if err := p.searchClient.IndexDocuments(searchDocs); err != nil {
			log.Printf("[Search] ERRO ao indexar página (offset %d) no Meilisearch: %v", offset, err)
			return
		}

		total += len(docs)
		if !hasMore {
			break
		}
	}

	log.Printf("[Search] Índice de busca sincronizado: %d registros em %v.", total, time.Since(start))
}

// extractDirFor returns the per-file extraction directory. Each file gets
// its own subdirectory so concurrent imports never collide on filenames.
func (p *Pipeline) extractDirFor(filename string) string {
	return filepath.Join(p.cfg.ExtractedDir, strings.TrimSuffix(filename, filepath.Ext(filename)))
}

// cleanupArtifacts removes every temporary artifact a file can leave behind:
// the downloaded .zip, its in-progress .tmp, and its extraction directory.
// It is safe to call on files that were never downloaded. Used both on a
// normal failure (so no residue survives the run) and when recovering a
// file from an interrupted run.
func (p *Pipeline) cleanupArtifacts(filename string) {
	zipPath := filepath.Join(p.cfg.OutputDir, filename)
	_ = os.Remove(zipPath)
	_ = os.Remove(zipPath + ".tmp")
	_ = os.RemoveAll(p.extractDirFor(filename))
}

// importClaimedFile extracts and imports one file that this run already
// owns (claimed in RunContext before download). It returns nil only when the
// whole file was imported successfully — every extracted data file matched a
// schema and every table load committed. On any error the caller marks the
// file FAILED and cleans up; this function cleans up its own artifacts on
// failure too, so an import failure never leaves temp data behind.
func (p *Pipeline) importClaimedFile(task downloader.DownloadTask, targetMonth string, runID string, workerID int) error {
	if err := p.db.MarkFileInProgress(targetMonth, task.Filename, runID); err != nil {
		log.Printf("[Import Worker %d] Warning ao marcar %s como em progresso: %v", workerID, task.Filename, err)
	}

	// Ensure we never leave the zip/extraction dir behind on a failure,
	// regardless of AUTO_CLEANUP (which only governs successful cleanup).
	failed := true
	defer func() {
		if failed {
			p.cleanupArtifacts(task.Filename)
		}
	}()

	log.Printf("[Import Worker %d] Processando arquivo baixado: %s", workerID, task.Filename)

	extractDir := p.extractDirFor(task.Filename)
	extractedFiles, err := p.extractor.ExtractZip(task.DestPath, extractDir)
	if err != nil {
		log.Printf("[Import Worker %d] ERRO ao descompactar %s: %v", workerID, task.Filename, err)
		return err
	}

	matchedCount := 0
	for _, extFile := range extractedFiles {
		baseName := filepath.Base(extFile)
		tableSpec := matchTableSpec(baseName)
		if tableSpec == nil {
			log.Printf("[Import Worker %d] Nenhum schema correspondente para arquivo %s (ignorado).", workerID, baseName)
			continue
		}

		matchedCount++
		log.Printf("[Import Worker %d] Importando dados de %s para a tabela `%s`...", workerID, baseName, tableSpec.Name)
		if err := p.importFileToTable(extFile, *tableSpec, targetMonth); err != nil {
			log.Printf("[Import Worker %d] ERRO ao importar %s para `%s`: %v", workerID, baseName, tableSpec.Name, err)
			// Partial import is not success: the file as a whole fails and
			// is retried next run. The failing batch already rolled back;
			// rows from earlier batches of this file stay inserted (retry
			// is idempotent through the upsert path).
			return fmt.Errorf("falha ao importar %s do arquivo %s: %w", baseName, task.Filename, err)
		}
	}

	if matchedCount == 0 {
		// A file with no recognizable table cannot be imported; treating it
		// as success would silently count it as processed with zero data.
		return fmt.Errorf("nenhum schema correspondente para nenhum arquivo extraído de %s", task.Filename)
	}

	// Only now, with every table loaded, is the file definitively successful.
	failed = false

	if p.cfg.AutoCleanup {
		p.cleanupArtifacts(task.Filename)
		log.Printf("[Auto-Cleanup] Arquivos extraídos e ZIP removidos: %s", task.Filename)
	}

	log.Printf("[Import Worker %d] Arquivo %s importado no banco e confirmado.", workerID, task.Filename)
	return nil
}

func (p *Pipeline) importFileToTable(filePath string, table schema.TableSpec, competencia string) error {
	var batch [][]string
	totalRows := 0

	// Cada driver conhece seus próprios limites (placeholders para
	// Postgres/SQLite, ausência desse limite para LOAD DATA no MySQL, etc.)
	batchLimit := p.db.BatchLimit(len(table.Columns))

	// UpsertBatchTracked, not InsertBatch: for tables with a stable
	// natural key (empresa/estabelecimento/simples, see mysql.go) this detects rows
	// that changed since a previous competência and records what changed,
	// instead of silently discarding them like a plain re-import would.
	// Other tables/drivers fall back to the old InsertBatch behavior
	// transparently — see each driver's UpsertBatchTracked.
	err := p.extractor.StreamCSVRows(filePath, func(row []string) error {
		batch = append(batch, row)
		if len(batch) >= batchLimit {
			if err := p.db.UpsertBatchTracked(table, batch, competencia); err != nil {
				return err
			}
			totalRows += len(batch)
			batch = batch[:0]
		}
		return nil
	})

	if err != nil {
		return err
	}

	// Insert remaining rows in final batch
	if len(batch) > 0 {
		if err := p.db.UpsertBatchTracked(table, batch, competencia); err != nil {
			return err
		}
		totalRows += len(batch)
	}

	log.Printf("[ETL Pipeline] Tabela `%s` atualizada com +%d registros.", table.Name, totalRows)
	return nil
}

func matchTableSpec(filename string) *schema.TableSpec {
	upperName := strings.ToUpper(filename)
	for _, t := range schema.Tables {
		for _, prefix := range t.Prefixes {
			if strings.Contains(upperName, prefix) {
				return &t
			}
		}
	}
	return nil
}
