package downloader

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

type Downloader struct {
	Workers    int
	AuthToken  string
	HTTPClient *http.Client
}

func NewDownloader(workers int, authToken string) *Downloader {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 2 * time.Minute
	tr.IdleConnTimeout = 3 * time.Minute
	tr.TLSHandshakeTimeout = 30 * time.Second
	tr.MaxIdleConnsPerHost = 10

	return &Downloader{
		Workers:   workers,
		AuthToken: authToken,
		HTTPClient: &http.Client{
			Timeout:   2 * time.Hour, // Aumentado para 2 horas para permitir o download completo de arquivos grandes (1.5GB+) em conexões mais lentas
			Transport: tr,
		},
	}
}

type DownloadTask struct {
	URL      string
	DestPath string
	Filename string
}

// DownloadResult is emitted on DownloadStreamToChannelContext's output channel
// for each task the downloader picked up: either the downloaded task (Err
// nil) or the download error. Emitting failures too (instead of only aborting
// the whole channel) lets the caller record a terminal FAILED outcome per
// file and clean up, rather than leaving claimed files dangling.
type DownloadResult struct {
	Task DownloadTask
	Err  error
}

func (d *Downloader) DownloadAll(tasks []DownloadTask) error {
	return d.DownloadStream(tasks, nil)
}

// DownloadStreamToChannelContext downloads tasks using d.Workers concurrent
// workers and emits one DownloadResult per task on outChan. It stops picking
// up new tasks as soon as ctx is cancelled, but a task a worker already
// started downloading is allowed to finish — the calling pipeline's stop
// semantics are "stop claiming new files, let in-flight ones reach a clear
// outcome", so the in-flight download is deliberately not tied to ctx. Those
// completed downloads are still emitted on outChan so the caller can import
// them and record SUCCESS. outChan is closed when all picked-up tasks have
// been settled.
func (d *Downloader) DownloadStreamToChannelContext(ctx context.Context, tasks []DownloadTask, outChan chan<- DownloadResult) error {
	defer close(outChan)

	if len(tasks) == 0 {
		log.Println("[Downloader] Nenhum arquivo para baixar.")
		return nil
	}

	log.Printf("[Downloader] Iniciando download de %d arquivo(s) com %d worker(s)...", len(tasks), d.Workers)

	taskChan := make(chan DownloadTask)
	var wg sync.WaitGroup

	for i := 1; i <= d.Workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for task := range taskChan {
				log.Printf("[Download Worker %d] Baixando %s...", workerID, task.Filename)
				// context.Background(): a download already started is in-flight
				// work and must be allowed to finish even after a stop request.
				if err := d.downloadFileContext(context.Background(), task); err != nil {
					log.Printf("[Download Worker %d] ERRO ao baixar %s: %v", workerID, task.Filename, err)
					outChan <- DownloadResult{Task: task, Err: fmt.Errorf("failed downloading %s: %w", task.Filename, err)}
					continue
				}
				log.Printf("[Download Worker %d] Concluído download: %s", workerID, task.Filename)
				outChan <- DownloadResult{Task: task}
			}
		}(i)
	}

	go func() {
		defer close(taskChan)
		for _, task := range tasks {
			select {
			case taskChan <- task:
			case <-ctx.Done():
				log.Println("[Downloader] Parada solicitada: deixando de reclamar novos downloads.")
				return
			}
		}
	}()

	wg.Wait()
	return nil
}

// DownloadStreamToChannel downloads tasks using d.Workers concurrent workers.
// As each task finishes downloading, it is passed to outChan.
// It closes outChan when all downloads have finished.
func (d *Downloader) DownloadStreamToChannel(tasks []DownloadTask, outChan chan<- DownloadTask) error {
	if len(tasks) == 0 {
		close(outChan)
		log.Println("[Downloader] Nenhum arquivo para baixar.")
		return nil
	}

	delegate := make(chan DownloadResult, len(tasks))
	done := make(chan struct{})
	go func() {
		for result := range delegate {
			if result.Err != nil {
				// Legacy signature has no per-task error channel; skip the
				// task (its absence from outChan signals it failed).
				continue
			}
			outChan <- result.Task
		}
		close(outChan)
		close(done)
	}()

	err := d.DownloadStreamToChannelContext(context.Background(), tasks, delegate)
	<-done
	return err
}

func (d *Downloader) DownloadStream(tasks []DownloadTask, onComplete func(task DownloadTask) error) error {
	if len(tasks) == 0 {
		log.Println("[Downloader] Nenhum arquivo para baixar.")
		return nil
	}

	log.Printf("[Downloader] Iniciando download em stream de %d arquivo(s) com %d worker(s)...", len(tasks), d.Workers)

	taskChan := make(chan DownloadTask, len(tasks))
	errChan := make(chan error, len(tasks))
	var wg sync.WaitGroup

	// Launch worker pool
	for i := 1; i <= d.Workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for task := range taskChan {
				log.Printf("[Worker %d] Baixando %s...", workerID, task.Filename)
				if err := d.downloadFile(task); err != nil {
					log.Printf("[Worker %d] ERRO ao baixar %s: %v", workerID, task.Filename, err)
					errChan <- fmt.Errorf("failed downloading %s: %w", task.Filename, err)
					return
				}
				log.Printf("[Worker %d] Concluído download: %s", workerID, task.Filename)
				if onComplete != nil {
					if err := onComplete(task); err != nil {
						log.Printf("[Worker %d] ERRO ao processar %s: %v", workerID, task.Filename, err)
						errChan <- fmt.Errorf("failed processing %s: %w", task.Filename, err)
						return
					}
				}
			}
		}(i)
	}

	for _, task := range tasks {
		taskChan <- task
	}
	close(taskChan)

	wg.Wait()
	close(errChan)

	// Check if any worker returned error
	for err := range errChan {
		if err != nil {
			return err
		}
	}

	return nil
}

func (d *Downloader) downloadFile(task DownloadTask) error {
	return d.downloadFileContext(context.Background(), task)
}

func (d *Downloader) downloadFileContext(ctx context.Context, task DownloadTask) error {
	// Check if already downloaded and matches remote size
	if !d.needsDownload(task.URL, task.DestPath) {
		log.Printf("[Downloader] Arquivo já existe e está atualizado (skip): %s", task.Filename)
		return nil
	}

	maxRetries := 3
	var lastErr error

	for attempt := 1; attempt <= maxRetries; attempt++ {
		if attempt > 1 {
			log.Printf("[Downloader] Tentativa %d/%d para baixar %s...", attempt, maxRetries, task.Filename)
			select {
			case <-time.After(time.Duration(attempt*3) * time.Second):
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		err := d.doDownloadContext(ctx, task)
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return lastErr
		}
		log.Printf("[Downloader] Falha na tentativa %d ao baixar %s: %v", attempt, task.Filename, err)
	}

	return lastErr
}

func (d *Downloader) doDownload(task DownloadTask) error {
	return d.doDownloadContext(context.Background(), task)
}

func (d *Downloader) doDownloadContext(ctx context.Context, task DownloadTask) error {
	req, err := http.NewRequestWithContext(ctx, "GET", task.URL, nil)
	if err != nil {
		return fmt.Errorf("failed to create GET request: %w", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	if d.AuthToken != "" {
		req.SetBasicAuth(d.AuthToken, "")
	}

	resp, err := d.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("HTTP GET request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP status %d", resp.StatusCode)
	}

	tmpPath := task.DestPath + ".tmp"
	out, err := os.Create(tmpPath)
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}

	buf := make([]byte, 1024*1024) // 1MB buffer
	_, err = io.CopyBuffer(out, resp.Body, buf)
	out.Close()

	if err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("failed writing file body: %w", err)
	}

	// Rename temp to final destination
	if err := os.Rename(tmpPath, task.DestPath); err != nil {
		return fmt.Errorf("failed renaming temp file: %w", err)
	}

	return nil
}

func (d *Downloader) needsDownload(targetURL string, destPath string) bool {
	info, err := os.Stat(destPath)
	if os.IsNotExist(err) {
		return true
	}
	if err != nil {
		return true
	}

	// Check HEAD remote Content-Length
	req, err := http.NewRequest("HEAD", targetURL, nil)
	if err != nil {
		return true
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	if d.AuthToken != "" {
		req.SetBasicAuth(d.AuthToken, "")
	}
	resp, err := d.HTTPClient.Do(req)
	if err != nil || resp.StatusCode >= 400 {
		return true
	}
	defer resp.Body.Close()

	contentLengthStr := resp.Header.Get("Content-Length")
	if contentLengthStr == "" {
		return true
	}

	remoteSize, err := strconv.ParseInt(contentLengthStr, 10, 64)
	if err != nil {
		return true
	}

	if info.Size() != remoteSize {
		_ = os.Remove(destPath)
		return true
	}

	return false
}

func EnsureDir(path string) error {
	dir := filepath.Dir(path)
	return os.MkdirAll(dir, 0755)
}
