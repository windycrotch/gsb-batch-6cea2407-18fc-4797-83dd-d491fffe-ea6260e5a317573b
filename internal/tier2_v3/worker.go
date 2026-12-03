// Package tier2_v3 — worker.go
// Manages a singleton Rod browser process and a tab pool.
// go-rod replaces chromedp entirely. All classifier logic, 4s window,
// and early-exit are preserved from the original implementation.
package tier2_v3

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/careerscout/careerscout/internal/capture"
	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

const (
	// hitWaitTimeout is the maximum time we wait for a job API XHR to fire.
	// APEX upgrade: 4s window — real XHRs fire within 1–3s of navigation.
	hitWaitTimeout = 4 * time.Second

	// earlyExitConfidence triggers immediate tab release and result return.
	earlyExitConfidence = 0.85

	// tabAcquireTimeout bounds how long a caller waits for a free tab.
	tabAcquireTimeout = 60 * time.Second

	// tabCleanupTimeout bounds the work done to reset a tab before returning
	// it to the pool. It runs on a fresh context so cancellation of the scan
	// cannot skip the cleanup.
	tabCleanupTimeout = 5 * time.Second
)

// WorkerPool manages a singleton Rod browser and a bounded pool of reusable tabs.
type WorkerPool struct {
	classifier *Classifier
	browser    *rod.Browser
	tabPool    chan *rod.Page
	log        *zap.Logger
	capture    *capture.NetworkCapture
	db         *pgxpool.Pool
	runID      string
}

// CDPResult is the output from a single browser-based URL analysis.
type CDPResult struct {
	Domain     string
	RawURL     string
	CompanyID  string
	Success    bool
	APIURL     string
	HTTPMethod string
	Headers    map[string]string
	Body       string
	Confidence float64
	Error      string
	// Cancelled is true when the caller's context was cancelled before the
	// scan could finish (in particular while waiting for a tab). It is a
	// distinguishable failure status: callers can tell "cancelled" apart
	// from "scanned and found nothing".
	Cancelled bool
}

// NewWorkerPool starts a singleton headless Chrome via Rod and pre-warms the tab pool.
func NewWorkerPool(ctx context.Context, _ int, log *zap.Logger, db *pgxpool.Pool, runID string) *WorkerPool {
	defaultTabs := 6
	if runtime.GOOS == "linux" {
		defaultTabs = 20
	}
	tabCount := envIntPositive("BROWSER_TABS", defaultTabs)

	chromeBin := os.Getenv("CHROME_BIN")
	if chromeBin == "" && runtime.GOOS == "linux" {
		chromeBin = "/usr/bin/google-chrome"
	}

	if chromeBin != "" {
		log.Info("initializing rod browser", zap.String("os", runtime.GOOS), zap.String("chrome_bin", chromeBin))
	} else {
		log.Info("initializing rod browser", zap.String("os", runtime.GOOS), zap.String("chrome_bin", "rod-default"))
	}

	l := launcher.New().
		Headless(true).
		NoSandbox(true).
		Set("disable-gpu", "").
		Set("disable-dev-shm-usage", "").
		Set("disable-extensions", "").
		Set("disable-background-networking", "").
		Set("disable-default-apps", "").
		Set("disable-sync", "").
		Set("blink-settings", "imagesEnabled=false")

	if chromeBin != "" {
		l = l.Bin(chromeBin)
	}

	u := l.MustLaunch()

	browser := rod.New().ControlURL(u).MustConnect()

	// Pre-warm the tab pool.
	pool := make(chan *rod.Page, tabCount)
	for i := 0; i < tabCount; i++ {
		page := browser.MustPage("")
		pool <- page
	}

	log.Info("go-rod browser ready", zap.Int("tab_pool", tabCount))

	nc, err := capture.New()
	if err != nil {
		log.Fatal("failed to initialize network capture", zap.Error(err))
	}

	return &WorkerPool{
		classifier: NewClassifier(),
		browser:    browser,
		tabPool:    pool,
		log:        log,
		capture:    nc,
		db:         db,
		runID:      runID,
	}
}

func (wp *WorkerPool) recordNearMiss(domain, url, contentType, body string, size int, urlScore, bodyScore, confidence float64) {
	if wp.db == nil {
		return
	}
	_, err := wp.db.Exec(context.Background(), `
		INSERT INTO near_misses (run_id, domain, url, response_content_type, response_body, response_size, url_score, body_score, final_confidence)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT DO NOTHING`,
		wp.runID, domain, url, contentType, body, size, urlScore, bodyScore, confidence,
	)
	if err != nil {
		wp.log.Warn("failed to record near-miss", zap.String("url", url), zap.Error(err))
	}
}

// Close stops all tabs and the browser process.
func (wp *WorkerPool) Close() {
	if wp.capture != nil {
		_ = wp.capture.Close()
	}
	close(wp.tabPool)
	for page := range wp.tabPool {
		_ = page.Close()
	}
	_ = wp.browser.Close()
}

// Process navigates rawURL in a borrowed tab, intercepts XHR/Fetch calls via
// rod HijackRequests, and returns the best job API hit within hitWaitTimeout.
//
// Every invocation gets its own ScanSession, so concurrent scans for different
// domains never share a candidate buffer, an early-exit signal, or an
// interception switch. Only requests issued after this scan's navigation
// started are scored. Before the tab goes back to the pool, this scan's hijack
// router and the tab's page state are reset so a repeat scan of the same domain
// starts from the same baseline.
func (wp *WorkerPool) Process(ctx context.Context, rawURL, domain, companyID string) CDPResult {
	base := CDPResult{Domain: domain, RawURL: rawURL, CompanyID: companyID}

	wp.log.Debug("waiting for browser tab", zap.String("domain", domain))
	waitStart := time.Now()

	// Borrow a tab from the pool — blocks if all tabs are busy (backpressure).
	// Cancellation takes precedence: a cancelled caller gets a recognizable
	// cancelled result without owning (or consuming) a tab.
	acquireCtx, acquireCancel := context.WithTimeout(ctx, tabAcquireTimeout)
	page, outcome := BorrowTab(acquireCtx, wp.tabPool)
	acquireCancel()

	switch outcome {
	case TabBorrowCancelled:
		base.Cancelled = true
		base.Error = cancelledMessage(ctx)
		wp.log.Debug("cancelled while waiting for browser tab", zap.String("domain", domain))
		return base
	case TabBorrowTimedOut:
		base.Error = "timeout waiting for browser tab (>60s)"
		return base
	}

	// From here on the caller owns one tab and must return it exactly once.
	// Registered first so the cleanup defer below runs before the tab is
	// handed back to the pool.
	defer func() { wp.tabPool <- page }()

	wp.log.Debug("acquired browser tab",
		zap.String("domain", domain),
		zap.Duration("wait_time", time.Since(waitStart).Round(time.Millisecond)))

	// Scope all page ops to a dedicated 20-second processing context.
	processCtx, processCancel := context.WithTimeout(ctx, 20*time.Second)
	defer processCancel()
	workPage := page.Context(processCtx)

	// Reset to blank before reuse.
	_ = workPage.Navigate("about:blank")

	// Suppress webdriver detection via JS eval before navigation.
	_, _ = workPage.Eval(suppressJS)

	// Per-scan state: candidate buffer, interception switch, early-exit signal.
	session := NewScanSession(earlyExitConfidence)

	// The rod hijack router intercepts every network request. It is created
	// per scan and stopped during cleanup, so no handler from this scan can
	// survive into the next borrower of this tab.
	router := workPage.HijackRequests()

	// Single catch-all hijack handler. Resource type and URL blocking are
	// done inside the handler to work with rod's 2-arg Add API.
	err := router.Add("*", "", func(h *rod.Hijack) {
		wp.handleHijack(processCtx, session, h, domain)
	})
	if err != nil {
		base.Error = fmt.Sprintf("hijack setup failed: %v", err)
		wp.resetTab(page, router, session, processCancel, rawURL)
		return base
	}

	// Cleanup runs before the deferred tab return (defers are LIFO): stop this
	// scan's router, drop any in-flight page activity, clear page state, and
	// reset the document to about:blank.
	defer func() { wp.resetTab(page, router, session, processCancel, rawURL) }()

	go router.Run()

	// Open the interception switch immediately before navigating, so requests
	// from the previous document (or from another scan that used this tab
	// earlier) are not attributed to this scan.
	session.BeginNavigation()

	// Navigation — non-blocking.
	navErrCh := make(chan error, 1)
	go func() {
		navErrCh <- workPage.Navigate(rawURL)
	}()

	result, early := wp.awaitScan(ctx, processCtx, session, navErrCh, hitWaitTimeout, base)
	if early {
		_ = workPage.StopLoading()
	}
	return result
}

// awaitScan waits for either an early-exit signal, the scan window, navigation
// failure, or cancellation, and returns the best candidate buffered by this
// session.
//
// callerCtx is the context passed in by the caller; workCtx is the same
// context plus the scan's internal processing deadline. Only cancellation of
// callerCtx marks the result as Cancelled — the internal deadline is a normal
// scan failure so the domain still escalates to the next tier.
//
// It is split out from Process so the outcome logic can be exercised without a
// real browser or network.
func (wp *WorkerPool) awaitScan(
	callerCtx, workCtx context.Context,
	session *ScanSession,
	navErrCh <-chan error,
	window time.Duration,
	base CDPResult,
) (CDPResult, bool) {
	timer := time.NewTimer(window)
	defer timer.Stop()

	var navErr error
	navDone := false

	for {
		select {
		case <-session.EarlyExit():
			// Freeze this scan's buffer, then pick the best candidate from it.
			session.Stop()
			if hit := session.Best(); hit != nil {
				wp.log.Info("discovered (early-exit)",
					zap.String("domain", base.Domain),
					zap.String("url", hit.URL),
					zap.Float64("conf", hit.Confidence),
				)
				return successFromHit(base, hit), true
			}
			// Add() always buffers before closing the early-exit channel, so
			// this branch is only reachable if the invariant is broken.
			base.Error = "early-exit triggered but no candidate in buffer"
			return base, true

		case <-timer.C:
			session.Stop()
			if hit := session.Best(); hit != nil {
				wp.log.Info("discovered (drained)",
					zap.String("domain", base.Domain),
					zap.String("url", hit.URL),
					zap.Float64("conf", hit.Confidence),
				)
				return successFromHit(base, hit), false
			}
			switch {
			case navErr != nil:
				base.Error = fmt.Sprintf("nav error: %v", navErr)
			case navDone:
				base.Error = "page loaded, no job API found"
			default:
				base.Error = "no job API detected"
			}
			return base, false

		case err := <-navErrCh:
			navErrCh = nil // stop selecting on this channel
			navDone = true
			navErr = err
			// Keep waiting for the scan window / early exit.

		case <-workCtx.Done():
			session.Stop()
			if callerCtx.Err() != nil {
				// The caller gave up: report a recognizable cancelled
				// result, not a scan failure.
				base.Cancelled = true
				base.Error = cancelledMessage(callerCtx)
				return base, false
			}
			// The scan's own processing deadline expired: a normal failure
			// so callers escalate to the next tier.
			if hit := session.Best(); hit != nil {
				return successFromHit(base, hit), false
			}
			base.Error = "process timeout"
			return base, false
		}
	}
}

func successFromHit(base CDPResult, hit *NetworkHit) CDPResult {
	base.Success = true
	base.APIURL = hit.URL
	base.HTTPMethod = hit.Method
	base.Headers = hit.Headers
	base.Body = hit.PostData
	base.Confidence = hit.Confidence
	return base
}

func cancelledMessage(ctx context.Context) string {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "cancelled: " + err.Error()
		}
	}
	return "cancelled"
}

// resetTab detaches this scan's interception from the tab and clears the page
// state it left behind. It must be called before the tab is returned to the
// pool. It uses its own bounded context because the scan context may already
// be cancelled by the time cleanup runs.
//
// Order matters: close the interception switch, stop the router (no new
// handler can start), cancel any in-flight response load, then wait for
// registered handlers to drain. Only after that is it safe to touch the page,
// so no handler from this scan can race with the next borrower of the tab.
func (wp *WorkerPool) resetTab(page *rod.Page, router *rod.HijackRouter, session *ScanSession, processCancel context.CancelFunc, rawURL string) {
	// Close the interception switch first so late handler callbacks can no
	// longer record candidates for this scan.
	session.Stop()

	if router != nil {
		// Stop disables the Fetch domain and cancels the router's event loop,
		// detaching this scan's handler from the tab.
		_ = router.Stop()
	}

	if processCancel != nil {
		// Abort any transparent LoadResponse still blocked on the network.
		processCancel()
	}

	// Wait (bounded) for handlers that are already scoring to finish. On
	// timeout we still reset the page; the handlers are tied to the cancelled
	// context and their writes are already gated by session.Stop().
	session.WaitHandlersDrained(tabCleanupTimeout)

	cleanupCtx, cancel := context.WithTimeout(context.Background(), tabCleanupTimeout)
	defer cancel()

	p := page.Context(cleanupCtx)

	_ = p.StopLoading()

	// Clear storage/cookies scoped to this scan's origin only. This keeps a
	// repeat scan of the same domain starting from the same state, without
	// touching the state of other origins being scanned concurrently.
	wp.clearOriginState(p, rawURL)
	if info, err := p.Info(); err == nil && info != nil && info.URL != "" {
		wp.clearOriginState(p, info.URL)
	}

	_ = p.Navigate("about:blank")
}

func (wp *WorkerPool) clearOriginState(page *rod.Page, rawURL string) {
	origin := originOf(rawURL)
	if origin == "" {
		return
	}
	err := proto.StorageClearDataForOrigin{
		Origin:       origin,
		StorageTypes: "all",
	}.Call(page)
	if err != nil {
		wp.log.Debug("failed to clear origin state",
			zap.String("origin", origin),
			zap.Error(err))
	}
}

func originOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// handleHijack scores a hijacked XHR or Fetch request and records qualifying
// candidates in this scan's session. It also captures all intercepted traffic
// for analysis.
func (wp *WorkerPool) handleHijack(ctx context.Context, session *ScanSession, h *rod.Hijack, domain string) {
	reqType := string(h.Request.Type())
	reqURL := h.Request.URL().String()

	// Once this scan has finished (early exit or cleanup), do not score any
	// further requests that were already in flight.
	if session.Stopped() || ctx.Err() != nil {
		h.ContinueRequest(&proto.FetchContinueRequest{})
		return
	}

	// Requests of non-scored resource types must be answered promptly, before
	// the handler is accounted as in flight, so cleanup never waits on a
	// blocked image/font fetch.
	if reqType != "XHR" && reqType != "Fetch" {
		for _, t := range blockedResourceTypes {
			if reqType == t {
				_ = h.Response.Fail(proto.NetworkErrorReasonAborted)
				return
			}
		}
		// Block analytics/tracking URLs.
		if ShouldBlockURL(reqURL) {
			_ = h.Response.Fail(proto.NetworkErrorReasonAborted)
			return
		}
		h.ContinueRequest(&proto.FetchContinueRequest{})
		return
	}

	// Register this XHR/Fetch handler for the scan. Cleanup waits for
	// registered handlers to drain before reusing the tab, so no slow
	// response load can outlive the scan.
	if !session.EnterHandler() {
		h.ContinueRequest(&proto.FetchContinueRequest{})
		return
	}
	defer session.LeaveHandler()

	// Block analytics/tracking XHR/Fetch URLs.
	if ShouldBlockURL(reqURL) {
		h.Response.Fail(proto.NetworkErrorReasonAborted)
		return
	}

	// Ignore requests that predate this scan's navigation.
	if !session.Accepting() {
		h.ContinueRequest(&proto.FetchContinueRequest{})
		return
	}

	rawHeaders := h.Request.Headers()
	headers := make(map[string]string, len(rawHeaders))
	for k, v := range rawHeaders {
		headers[k] = fmt.Sprint(v)
	}

	reqBody := h.Request.Body()

	// Tie the transparent fetch to this scan's context so cancellation aborts
	// it instead of leaving a handler goroutine blocked on the network.
	h.Request.SetContext(ctx)

	// Transparently load the response to access the body for Stage 2 scoring
	// We need response headers/size for Path A too.
	err := h.LoadResponse(http.DefaultClient, true)
	if err != nil {
		return // Network error fetching resource, abort processing this intercepted request
	}

	// Re-check after the (possibly slow) load: a cancelled or finished scan
	// must not record this request.
	if ctx.Err() != nil || session.Stopped() {
		return
	}

	respBodyStr := h.Response.Body()
	respBodyBytes := []byte(respBodyStr)
	respSize := len(respBodyBytes)

	// Extract Content-Type for Path A
	var respContentType string
	respHeadersPayload := h.Response.Payload().ResponseHeaders
	for _, hdr := range respHeadersPayload {
		if strings.ToLower(hdr.Name) == "content-type" {
			respContentType = hdr.Value
			break
		}
	}

	// Block HTML responses — job APIs always return JSON, never HTML.
	if ShouldBlockContentType(respContentType) {
		return
	}

	// Early exit: if the URL is on the response blocklist, skip scoring entirely.
	// This prevents cookielaw.org, statuspage.io, etc. from ever reaching the database.
	if isBlockedResponseURL(reqURL) {
		return
	}

	// Calculate independent path scores
	urlConf := ScoreURLPath(reqURL, h.Request.Method(), respContentType, respSize)
	bodyConf, _ := wp.classifier.ScoreResponseBody(reqURL, respBodyBytes)

	// Calculate final combination using classifier logic (blended URL+body)
	// including the known-ATS domain floor.
	conf := wp.classifier.CalculateFinalConfidence(urlConf, bodyConf, reqURL)

	// A candidate only exists when the blended confidence clears the
	// threshold. Everything below is capture-only bookkeeping.
	minConf := minConfidence()
	finalHit := conf >= minConf

	// Always record to the capture file for post-scan analytics
	entry := capture.CaptureEntry{
		Timestamp:       time.Now(),
		Domain:          domain,
		URL:             reqURL,
		Method:          h.Request.Method(),
		RequestHeaders:  headers,
		ResponseStatus:  h.Response.Payload().ResponseCode,
		ClassifierScore: urlConf,
		BodyScore:       bodyConf,
		WasHit:          finalHit,
	}

	// Response headers
	respHeaders := h.Response.Payload().ResponseHeaders
	if respHeaders != nil {
		rh := make(map[string]string)
		for _, h := range respHeaders {
			rh[h.Name] = h.Value
		}
		entry.ResponseHeaders = rh
	}

	// Preview body
	if len(respBodyBytes) > 2048 {
		entry.ResponseBodyPreview = string(respBodyBytes[:2048])
	} else {
		entry.ResponseBodyPreview = respBodyStr
	}

	entry.WasHit = finalHit

	if !finalHit && (urlConf >= 0.35 || bodyConf >= 0.35) {
		// Store near-miss for later review
		go wp.recordNearMiss(domain, reqURL, respContentType, respBodyStr, respSize, urlConf, bodyConf, conf)
	}

	if wp.capture != nil {
		_ = wp.capture.Record(entry)
	}

	// If it doesn't meet the MIN_CONFIDENCE threshold, stop processing
	if !finalHit {
		return
	}

	hit := &NetworkHit{
		URL:        reqURL,
		Method:     h.Request.Method(),
		Headers:    headers,
		PostData:   reqBody,
		Confidence: conf,
	}

	wp.log.Info("interceptor: candidate",
		zap.String("domain", domain),
		zap.String("url", reqURL),
		zap.Float64("url_conf", urlConf),
		zap.Float64("body_conf", bodyConf),
		zap.Float64("conf", conf),
	)

	triggered := session.Add(hit)
	if triggered {
		wp.log.Info("interceptor: early exit",
			zap.String("domain", domain),
			zap.String("url", reqURL),
			zap.Float64("conf", conf),
		)
	}
}

// minConfidence reads MIN_CONFIDENCE from the environment (default 0.60).
func minConfidence() float64 {
	minConfStr := os.Getenv("MIN_CONFIDENCE")
	if minConfStr != "" {
		if val, err := strconv.ParseFloat(minConfStr, 64); err == nil {
			return val
		}
	}
	return 0.60
}

// suppressJS hides navigator.webdriver before any page script runs.
const suppressJS = `
Object.defineProperty(navigator, 'webdriver', { get: () => undefined, configurable: true });
window.chrome = { runtime: {} };
`

// envIntPositive reads a positive int env var, returns def if missing/invalid/non-positive.
func envIntPositive(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}
