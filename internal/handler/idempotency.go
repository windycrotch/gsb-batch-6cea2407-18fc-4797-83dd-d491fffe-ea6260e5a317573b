package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/attisvalentin/supacraft/internal/pipeline"
	"github.com/attisvalentin/supacraft/internal/tenant"
)

// IdempotencyHeader is the request header that carries the idempotency key.
const IdempotencyHeader = "Idempotency-Key"

// idempotencyPoll is how often a request that lost the claim re-checks the
// record while the winner is still running its pipeline.
const idempotencyPoll = 10 * time.Millisecond

// idempotencyFingerprint hashes the business data of the request — method,
// route, path params and the validated input — so a key reused with a
// different payload is detected instead of silently merged.
func idempotencyFingerprint(r *http.Request, fn *tenant.Function, pathParams map[string]string, pCtx *pipeline.PipelineContext) string {
	requestData, _ := pCtx.Get("request")
	queryData, _ := pCtx.Get("query")
	payload, _ := json.Marshal(map[string]any{
		"method":  fn.Route.Method,
		"route":   fn.Route.Path,
		"params":  pathParams,
		"request": requestData,
		"query":   queryData,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// beginIdempotency claims the key for this request, or answers it from the
// stored record. claimed=true means the caller must run the pipeline and then
// finishIdempotency; otherwise the response (a replay or a conflict) has
// already been written to w.
func beginIdempotency(ctx context.Context, w http.ResponseWriter, db *tenant.DB, functionID, key, hash string) (claimed bool, err error) {
	deadline := time.Now().Add(pipeline.DefaultTimeout)
	for {
		claimed, err := tenant.ClaimIdempotencyKey(ctx, db, functionID, key, hash)
		if err != nil {
			return false, err
		}
		if claimed {
			return true, nil
		}
		rec, err := tenant.LookupIdempotency(ctx, db, functionID, key)
		if errors.Is(err, sql.ErrNoRows) {
			// The claimant's pipeline failed internally and released the
			// claim; try to take it over.
			continue
		}
		if err != nil {
			return false, err
		}
		if rec.RequestHash != hash {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "idempotency key already used with a different request"})
			return false, nil
		}
		if rec.Status == tenant.IdempotencyCompleted {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(rec.StatusCode)
			_, err := io.WriteString(w, rec.Response)
			return false, err
		}
		if time.Now().After(deadline) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "a request with this idempotency key is still in progress"})
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(idempotencyPoll):
		}
	}
}

// finishIdempotency stores the claimant's response for future retries, then
// flushes it to the client. A 5xx response is not stored: the claim is
// released so a retry can run the pipeline again.
func finishIdempotency(db *tenant.DB, functionID, key string, capture *responseCapture, w http.ResponseWriter) {
	// Detached from the request context: the record must be completed even if
	// the client went away, otherwise the key stays pending forever.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if capture.status >= 500 {
		_ = tenant.ReleaseIdempotencyKey(ctx, db, functionID, key)
	} else {
		_ = tenant.CompleteIdempotencyKey(ctx, db, functionID, key, capture.status, capture.buf.String())
	}
	capture.flushTo(w)
}

// responseCapture buffers the status, headers and body a pipeline writes, so
// an idempotent route can store the response before sending it.
type responseCapture struct {
	header http.Header
	status int
	buf    bytes.Buffer
}

func newResponseCapture() *responseCapture {
	return &responseCapture{header: http.Header{}, status: http.StatusOK}
}

func (c *responseCapture) Header() http.Header { return c.header }

func (c *responseCapture) WriteHeader(code int) { c.status = code }

func (c *responseCapture) Write(b []byte) (int, error) { return c.buf.Write(b) }

func (c *responseCapture) flushTo(w http.ResponseWriter) {
	for k, vs := range c.header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(c.status)
	_, _ = w.Write(c.buf.Bytes())
}
