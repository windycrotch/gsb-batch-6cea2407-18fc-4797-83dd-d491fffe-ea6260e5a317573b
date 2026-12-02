package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"reflect"
	"runtime/debug"
	"sync"

	"github.com/go-telegram/bot/models"
)

type webhookReplyKey struct{}

// webhookReply accumulates the Bot API method calls that answer one webhook
// update in the HTTP response to the request that delivered it.
//
// Every successful WebhookReply appends one method section to body, in the
// order the calls are committed. A section is a self-contained sequence of
// multipart parts: the "method" field first, followed by the parameter parts.
// All sections share one multipart boundary; the closing boundary is appended
// once, when the response is finalized.
//
// The mutex serializes concurrent callers and the close transition, so each
// successful call occupies exactly one section and a call that loses the
// close race is rejected without touching the accumulated body.
type webhookReply struct {
	mx sync.Mutex
	// closed is set once the handler invocation has finished (normally or via
	// panic recovery) and the response is about to be finalized. Any
	// WebhookReply after that is rejected.
	closed bool
	// boundary is the multipart boundary shared by every section. It is taken
	// from the first successful call's writer.
	boundary string
	// contentType is the multipart Content-Type header carrying boundary.
	contentType string
	// body holds the committed section bytes. Each section starts with the
	// boundary delimiter and ends with its last part's value; the CRLF that
	// precedes the next delimiter (and the final closing delimiter) is added
	// while appending/finalizing.
	body []byte
}

// close marks the reply as no longer accepting appends. It is safe to call
// multiple times.
func (r *webhookReply) close() {
	r.mx.Lock()
	defer r.mx.Unlock()
	r.closed = true
}

// finish closes the reply and returns the complete response body (including
// the final multipart closing boundary) together with its Content-Type. The
// returned ok is false when no call succeeded, in which case the caller
// answers with an empty 200 OK and no Content-Type.
func (r *webhookReply) finish() (body []byte, contentType string, ok bool) {
	r.mx.Lock()
	defer r.mx.Unlock()

	r.closed = true

	if r.body == nil {
		return nil, "", false
	}

	var out bytes.Buffer
	out.Write(r.body)
	fmt.Fprintf(&out, "\r\n--%s--\r\n", r.boundary)

	return out.Bytes(), r.contentType, true
}

// WebhookReplyHandler returns an HTTP handler for webhook updates that lets
// handlers answer an update in the webhook response with WebhookReply.
//
// WebhookReplyHandler runs the handler for each update synchronously, in the
// goroutine serving the request, and responds once the handler returns: with
// the accumulated multipart reply if the handler made one or more
// WebhookReply calls, or with an empty 200 OK otherwise. Each successful call
// contributes one ordered method section to the same multipart body. A
// handler panic is recovered: the sections appended before the panic are
// still written with a 200 response, and later calls are rejected. A request
// that fails the webhook secret token check is answered with 401
// Unauthorized, and one with an unreadable or undecodable body with 400 Bad
// Request.
func (b *Bot) WebhookReplyHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if b.webhookSecretToken != "" && req.Header.Get("X-Telegram-Bot-Api-Secret-Token") != b.webhookSecretToken {
			b.error("invalid webhook secret token received from update")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		body, errReadBody := io.ReadAll(req.Body)
		if errReadBody != nil {
			b.error("error read request body, %w", errReadBody)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		update := &models.Update{}

		errDecode := json.Unmarshal(body, update)
		if errDecode != nil {
			b.error("error decode request body, %s, %w", body, errDecode)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		if b.isDebug {
			b.debugHandler("webhook request '%s'", body)
		}

		reply := &webhookReply{}
		ctx := context.WithValue(req.Context(), webhookReplyKey{}, reply)

		h := applyMiddlewares(b.findHandler(update), b.middlewares...)

		// Recover a panicking handler (or middleware) so the request is
		// finalized with whatever was appended instead of hanging the
		// connection or crashing the process. Closing the reply inside the
		// recovery makes sure a call racing the panic cannot append after
		// the handler is dead.
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					b.error("panic recovered in webhook reply handler: %v\n%s", recovered, debug.Stack())
					reply.close()
				}
			}()
			h(ctx, b, update)
		}()

		responseBody, contentType, hasReply := reply.finish()

		if !hasReply {
			w.WriteHeader(http.StatusOK)
			return
		}

		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(http.StatusOK)
		if _, errWrite := w.Write(responseBody); errWrite != nil {
			b.error("error write webhook reply, %w", errWrite)
		}
	}
}

// WebhookReply answers the update being handled by appending a Bot API method
// call to the multipart response of the webhook request, Telegram does not
// report whether the response succeeded.
//
// The method is the Bot API method name, such as "answerCallbackQuery", and
// the params are its parameters, such as *AnswerInlineQueryParams. Supported
// non-nil params must be pointers to structs, while nil and typed-nil pointers
// are skipped without emitting fields.
//
// WebhookReply works only in a handler run by WebhookReplyHandler. It may be
// called multiple times for one update; every call that builds successfully
// appends one method section in commit order, and a call that fails while
// building its section adds nothing and does not occupy a position. Calls
// made after the handler returned, after the request context was canceled, or
// after the response started being written are rejected with an error
// wrapping ErrorWebhookReplyUnavailable and leave the already constructed
// response body untouched. Concurrent calls from multiple goroutines are
// serialized: each successful call gets exactly one section.
//
// See https://core.telegram.org/bots/api#making-requests-when-getting-updates
func (b *Bot) WebhookReply(ctx context.Context, method string, params any) error {
	reply, ok := ctx.Value(webhookReplyKey{}).(*webhookReply)
	if !ok {
		return fmt.Errorf("%w, update not handled by WebhookReplyHandler", ErrorWebhookReplyUnavailable)
	}

	reply.mx.Lock()
	defer reply.mx.Unlock()

	if reply.closed {
		return fmt.Errorf("%w, webhook request has already been finalized", ErrorWebhookReplyUnavailable)
	}

	if errCtx := ctx.Err(); errCtx != nil {
		return fmt.Errorf("%w, webhook request context canceled: %v", ErrorWebhookReplyUnavailable, errCtx)
	}

	if params != nil {
		v := reflect.ValueOf(params)
		switch v.Kind() {
		case reflect.Pointer:
			if v.IsNil() {
				params = nil
			} else if v.Elem().Kind() != reflect.Struct {
				return fmt.Errorf("unsupported params type %T, expected nil or pointer to struct", params)
			}
		default:
			return fmt.Errorf("unsupported params type %T, expected nil or pointer to struct", params)
		}
	}

	// Build the whole section in a private buffer before touching the shared
	// body. A failure partway through (for example while reading an upload)
	// then leaves the accumulated response unchanged and the failed call takes
	// no section.
	var sectionBuf bytes.Buffer
	form := multipart.NewWriter(&sectionBuf)
	if reply.boundary != "" {
		if errBoundary := form.SetBoundary(reply.boundary); errBoundary != nil {
			return fmt.Errorf("error build webhook reply for method %s, %w", method, errBoundary)
		}
	}

	if errMethod := form.WriteField("method", method); errMethod != nil {
		return fmt.Errorf("error build webhook reply for method %s, %w", method, errMethod)
	}

	if params != nil {
		if _, errFormData := buildRequestForm(form, params); errFormData != nil {
			return fmt.Errorf("error build webhook reply for method %s, %w", method, errFormData)
		}
	}

	// Do not call form.Close(): that would write the final closing boundary.
	// The section is followed by more sections or by the body's closing
	// boundary added at finalization. sectionBuf.Bytes() is stable because
	// the writer is no longer used.
	section := sectionBuf.Bytes()

	if b.isDebug {
		replyDebugData, _ := json.Marshal(params)
		b.debugHandler("webhook reply method: %s, payload: %s", method, replyDebugData)
	}

	reply.appendSectionLocked(section, form)

	return nil
}

// appendSectionLocked commits a built section while the caller holds r.mx.
func (r *webhookReply) appendSectionLocked(section []byte, writer *multipart.Writer) {
	if r.body == nil {
		r.boundary = writer.Boundary()
		r.contentType = writer.FormDataContentType()
		r.body = append(r.body, section...)
		return
	}

	r.body = append(r.body, '\r', '\n')
	r.body = append(r.body, section...)
}
