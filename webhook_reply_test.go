package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
)

func newWebhookReplyTestBot(handler HandlerFunc, errorsHandler *mockErrorsHandler) *Bot {
	return &Bot{
		defaultHandlerFunc: handler,
		debugHandler:       func(format string, args ...any) {},
		errorsHandler: func(err error) {
			errorsHandler.Handle(err)
		},
	}
}

func serveWebhookReply(t *testing.T, b *Bot, update *models.Update) *httptest.ResponseRecorder {
	t.Helper()

	updateBody, err := json.Marshal(update)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBuffer(updateBody))
	w := httptest.NewRecorder()

	b.WebhookReplyHandler()(w, req)

	return w
}

func readWebhookReplyForm(t *testing.T, w *httptest.ResponseRecorder) map[string][]string {
	t.Helper()

	mediaType, mediaParams, err := mime.ParseMediaType(w.Header().Get("Content-Type"))
	if err != nil {
		t.Fatalf("unexpected error parsing content type: %v", err)
	}
	if mediaType != "multipart/form-data" {
		t.Fatalf("expected multipart/form-data, got %s", mediaType)
	}

	// Parse a snapshot of the recorder body: multipart.Reader drains the
	// io.Reader it is given, and httptest.ResponseRecorder.Body is a
	// *bytes.Buffer whose Bytes() returns only the unread tail.
	form, err := multipart.NewReader(bytes.NewReader(w.Body.Bytes()), mediaParams["boundary"]).ReadForm(1 << 20)
	if err != nil {
		t.Fatalf("unexpected error reading form: %v", err)
	}

	return form.Value
}

// readWebhookReplySections reads the ordered per-call sections of a multipart
// response body. Each successful WebhookReply produces one section that starts
// with a "method" part; repeated field names across sections are therefore
// kept separate instead of being merged by ReadForm.
func readWebhookReplySectionsBytes(t *testing.T, contentType string, body []byte) []map[string][]string {
	t.Helper()

	mediaType, mediaParams, err := mime.ParseMediaType(contentType)
	if err != nil {
		t.Fatalf("unexpected error parsing content type: %v", err)
	}
	if mediaType != "multipart/form-data" {
		t.Fatalf("expected multipart/form-data, got %s", mediaType)
	}

	reader := multipart.NewReader(bytes.NewReader(body), mediaParams["boundary"])

	var sections []map[string][]string
	var current map[string][]string

	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("unexpected error reading next part: %v", err)
		}

		name := part.FormName()
		value, err := io.ReadAll(part)
		if err != nil {
			t.Fatalf("unexpected error reading part %q: %v", name, err)
		}

		if name == "method" || current == nil {
			current = map[string][]string{}
			sections = append(sections, current)
		}
		current[name] = append(current[name], string(value))
	}

	return sections
}

func readWebhookReplySections(t *testing.T, w *httptest.ResponseRecorder) []map[string][]string {
	t.Helper()
	return readWebhookReplySectionsBytes(t, w.Header().Get("Content-Type"), w.Body.Bytes())
}

func TestWebhookReplyHandler_Reply(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		err := b.WebhookReply(ctx, "answerInlineQuery", &AnswerInlineQueryParams{
			InlineQueryID: update.InlineQuery.ID,
			Results: []models.InlineQueryResult{
				&models.InlineQueryResultArticle{
					ID:                  "1",
					Title:               "Foo",
					InputMessageContent: &models.InputTextMessageContent{MessageText: "foo"},
				},
			},
		})
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}, errorsHandler)

	w := serveWebhookReply(t, b, &models.Update{
		ID:          1,
		InlineQuery: &models.InlineQuery{ID: "42", Query: "foo"},
	})

	if w.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	form := readWebhookReplyForm(t, w)

	if got := form["method"]; len(got) != 1 || got[0] != "answerInlineQuery" {
		t.Fatalf("expected method answerInlineQuery, got %v", got)
	}
	if got := form["inline_query_id"]; len(got) != 1 || got[0] != "42" {
		t.Fatalf("expected inline_query_id 42, got %v", got)
	}

	var results []map[string]any
	if err := json.Unmarshal([]byte(form["results"][0]), &results); err != nil {
		t.Fatalf("unexpected error decoding results: %v", err)
	}
	if len(results) != 1 || results[0]["type"] != "article" || results[0]["id"] != "1" {
		t.Fatalf("unexpected results: %v", results)
	}

	if len(errorsHandler.errors) != 0 {
		t.Fatalf("unexpected errors: %v", errorsHandler.errors)
	}
}

func TestWebhookReplyHandler_NoReply(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	var called bool
	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		called = true
	}, errorsHandler)

	w := serveWebhookReply(t, b, &models.Update{ID: 1})

	if !called {
		t.Fatal("expected handler to be called")
	}
	if w.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, w.Code)
	}
	if w.Body.Len() != 0 {
		t.Fatalf("expected empty body, got %q", w.Body.String())
	}
	if w.Header().Get("Content-Type") != "" {
		t.Fatalf("expected no content type, got %q", w.Header().Get("Content-Type"))
	}
}

func TestWebhookReplyHandler_ReplyWithoutParams(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		if err := b.WebhookReply(ctx, "logOut", nil); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}, errorsHandler)

	w := serveWebhookReply(t, b, &models.Update{ID: 1})

	form := readWebhookReplyForm(t, w)

	if len(form) != 1 || form["method"][0] != "logOut" {
		t.Fatalf("expected only method logOut, got %v", form)
	}
}

// A1: sequential calls for answerCallbackQuery then editMessageText both
// succeed and land, in order, as two method sections in one multipart body.
func TestWebhookReplyHandler_MultipleReplies(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	var errFirst, errSecond error
	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		errFirst = b.WebhookReply(ctx, "answerCallbackQuery", &AnswerCallbackQueryParams{
			CallbackQueryID: "cb-1",
			Text:            "answered",
		})
		errSecond = b.WebhookReply(ctx, "editMessageText", &EditMessageTextParams{
			ChatID:    100,
			MessageID: 200,
			Text:      "edited",
		})
	}, errorsHandler)

	w := serveWebhookReply(t, b, &models.Update{ID: 1})

	if w.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, w.Code)
	}
	if errFirst != nil {
		t.Fatalf("unexpected error for first reply: %v", errFirst)
	}
	if errSecond != nil {
		t.Fatalf("unexpected error for second reply: %v", errSecond)
	}
	if len(errorsHandler.errors) != 0 {
		t.Fatalf("unexpected errors: %v", errorsHandler.errors)
	}

	// ReadForm sees the repeated method field as an ordered multi-value field.
	form := readWebhookReplyForm(t, w)
	if got := form["method"]; len(got) != 2 || got[0] != "answerCallbackQuery" || got[1] != "editMessageText" {
		t.Fatalf("expected ordered methods [answerCallbackQuery editMessageText], got %v", got)
	}

	sections := readWebhookReplySections(t, w)
	if len(sections) != 2 {
		t.Fatalf("expected 2 sections, got %d: %#v", len(sections), sections)
	}

	if got := sections[0]["method"]; len(got) != 1 || got[0] != "answerCallbackQuery" {
		t.Fatalf("expected first method answerCallbackQuery, got %v", got)
	}
	if got := sections[0]["callback_query_id"]; len(got) != 1 || got[0] != "cb-1" {
		t.Fatalf("expected callback_query_id cb-1, got %v", got)
	}
	if got := sections[0]["text"]; len(got) != 1 || got[0] != "answered" {
		t.Fatalf("expected first section text answered, got %v", got)
	}

	if got := sections[1]["method"]; len(got) != 1 || got[0] != "editMessageText" {
		t.Fatalf("expected second method editMessageText, got %v", got)
	}
	if got := sections[1]["chat_id"]; len(got) != 1 || got[0] != "100" {
		t.Fatalf("expected chat_id 100, got %v", got)
	}
	if got := sections[1]["message_id"]; len(got) != 1 || got[0] != "200" {
		t.Fatalf("expected message_id 200, got %v", got)
	}
	if got := sections[1]["text"]; len(got) != 1 || got[0] != "edited" {
		t.Fatalf("expected second section text edited, got %v", got)
	}
}

func TestWebhookReplyHandler_ReplyAfterReturn(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	var replyCtx context.Context
	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		replyCtx = ctx
	}, errorsHandler)

	w := serveWebhookReply(t, b, &models.Update{ID: 1})

	err := b.WebhookReply(replyCtx, "sendMessage", &SendMessageParams{ChatID: 1, Text: "late"})
	if !errors.Is(err, ErrorWebhookReplyUnavailable) {
		t.Fatalf("expected ErrorWebhookReplyUnavailable, got %v", err)
	}
	if w.Body.Len() != 0 {
		t.Fatalf("expected empty body, got %q", w.Body.String())
	}
}

// A2: after the handler returned, calls made from another goroutine are
// rejected and the already constructed body keeps exactly its appended
// sections.
func TestWebhookReplyHandler_RejectAfterReturnKeepsBody(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	var replyCtx context.Context
	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		replyCtx = ctx
		if err := b.WebhookReply(ctx, "answerCallbackQuery", &AnswerCallbackQueryParams{CallbackQueryID: "cb"}); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		if err := b.WebhookReply(ctx, "sendMessage", &SendMessageParams{ChatID: 1, Text: "kept"}); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}, errorsHandler)

	w := serveWebhookReply(t, b, &models.Update{ID: 1})

	before := append([]byte(nil), w.Body.Bytes()...)
	if sections := readWebhookReplySections(t, w); len(sections) != 2 {
		t.Fatalf("expected 2 sections before late calls, got %d", len(sections))
	}

	// A direct late call with the captured context.
	errDirect := b.WebhookReply(replyCtx, "sendMessage", &SendMessageParams{ChatID: 1, Text: "late-direct"})
	if !errors.Is(errDirect, ErrorWebhookReplyUnavailable) {
		t.Fatalf("expected ErrorWebhookReplyUnavailable for direct late call, got %v", errDirect)
	}

	// A late call from a separate goroutine, as a handler might spawn.
	var wg sync.WaitGroup
	errCh := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		errCh <- b.WebhookReply(replyCtx, "sendMessage", &SendMessageParams{ChatID: 1, Text: "late-goroutine"})
	}()
	wg.Wait()
	if errGoroutine := <-errCh; !errors.Is(errGoroutine, ErrorWebhookReplyUnavailable) {
		t.Fatalf("expected ErrorWebhookReplyUnavailable for goroutine late call, got %v", errGoroutine)
	}

	if !bytes.Equal(w.Body.Bytes(), before) {
		t.Fatalf("response body was modified by rejected late calls\nbefore: %q\nafter:  %q", before, w.Body.Bytes())
	}

	sections := readWebhookReplySections(t, w)
	if len(sections) != 2 {
		t.Fatalf("expected still 2 sections after late calls, got %d", len(sections))
	}
	if got := sections[1]["text"]; len(got) != 1 || got[0] != "kept" {
		t.Fatalf("expected the original second section, got %v", sections[1])
	}
}

type countingReadError struct {
	reads int
	err   error
}

func (r *countingReadError) Read(_ []byte) (int, error) {
	r.reads++
	return 0, r.err
}

func TestWebhookReply_OutsideWebhookReplyHandler(t *testing.T) {
	b := &Bot{}

	err := b.WebhookReply(context.Background(), "sendMessage", &SendMessageParams{ChatID: 1, Text: "foo"})
	if !errors.Is(err, ErrorWebhookReplyUnavailable) {
		t.Fatalf("expected ErrorWebhookReplyUnavailable, got %v", err)
	}
}

func TestWebhookReply_UnsupportedParamsType(t *testing.T) {
	n := 1

	tests := []struct {
		name   string
		params any
	}{
		{name: "struct value", params: SendMessageParams{ChatID: 1, Text: "foo"}},
		{name: "pointer to non-struct", params: &n},
		{name: "int", params: 1},
		{name: "string", params: "foo"},
		{name: "map", params: map[string]any{"chat_id": 1}},
		{name: "slice", params: []string{"foo"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reply := &webhookReply{}
			ctx := context.WithValue(context.Background(), webhookReplyKey{}, reply)
			b := &Bot{}

			err := b.WebhookReply(ctx, "sendMessage", tt.params)
			if err == nil {
				t.Fatal("expected an error for unsupported params type")
			}
			if errors.Is(err, ErrorWebhookReplyUnavailable) {
				t.Fatalf("expected a params type error, got %v", err)
			}
			if reply.body != nil {
				t.Fatalf("expected no reply to be recorded, got %q", reply.body)
			}
		})
	}
}

func TestWebhookReplyHandler_ReplyWithTypedNilParams(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		var params *SendMessageParams
		if err := b.WebhookReply(ctx, "logOut", params); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}, errorsHandler)

	w := serveWebhookReply(t, b, &models.Update{ID: 1})

	form := readWebhookReplyForm(t, w)

	if len(form) != 1 || form["method"][0] != "logOut" {
		t.Fatalf("expected only method logOut, got %v", form)
	}
}

func TestWebhookReplyHandler_RetryAfterFailedReply(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	errRead := errors.New("read failed")

	var errFirst, errRetry error
	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		errFirst = b.WebhookReply(ctx, "sendDocument", &SendDocumentParams{
			ChatID:   1,
			Document: &models.InputFileUpload{Filename: "broken.txt", Data: &countingReadError{err: errRead}},
		})
		errRetry = b.WebhookReply(ctx, "sendMessage", &SendMessageParams{ChatID: 1, Text: "retry"})
	}, errorsHandler)

	w := serveWebhookReply(t, b, &models.Update{ID: 1})

	if !errors.Is(errFirst, errRead) {
		t.Fatalf("expected the read error, got %v", errFirst)
	}
	if errors.Is(errFirst, ErrorWebhookReplyUnavailable) {
		t.Fatalf("expected failed reply to leave the reply available, got %v", errFirst)
	}
	if errRetry != nil {
		t.Fatalf("unexpected error for retry: %v", errRetry)
	}

	form := readWebhookReplyForm(t, w)

	if got := form["method"]; len(got) != 1 || got[0] != "sendMessage" {
		t.Fatalf("expected method sendMessage, got %v", got)
	}
	if got := form["text"]; len(got) != 1 || got[0] != "retry" {
		t.Fatalf("expected text retry, got %v", got)
	}
}

// A1/A5 with uploads: a second file-bearing call is a successful second
// section and its reader is fully consumed.
func TestWebhookReplyHandler_SecondReplyAppendsSection(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	var errSecond error
	reader := bytes.NewReader([]byte("second-file"))
	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		if err := b.WebhookReply(ctx, "sendDocument", &SendDocumentParams{
			ChatID:   1,
			Document: &models.InputFileUpload{Filename: "first.txt", Data: bytes.NewReader([]byte("first-file"))},
		}); err != nil {
			t.Fatalf("unexpected error for first reply: %v", err)
		}
		errSecond = b.WebhookReply(ctx, "sendDocument", &SendDocumentParams{
			ChatID:   1,
			Document: &models.InputFileUpload{Filename: "second.txt", Data: reader},
		})
	}, errorsHandler)

	w := serveWebhookReply(t, b, &models.Update{ID: 1})

	if errSecond != nil {
		t.Fatalf("unexpected error for second reply: %v", errSecond)
	}
	if reader.Len() != 0 {
		t.Fatalf("expected the second reply to read its upload data, %d bytes left", reader.Len())
	}

	sections := readWebhookReplySections(t, w)
	if len(sections) != 2 {
		t.Fatalf("expected 2 sections, got %d", len(sections))
	}
	if got := sections[0]["document"]; len(got) != 1 || got[0] != "first-file" {
		t.Fatalf("unexpected first document part: %v", got)
	}
	if got := sections[1]["document"]; len(got) != 1 || got[0] != "second-file" {
		t.Fatalf("unexpected second document part: %v", got)
	}
}

func TestWebhookReplyHandler_ReplyAfterReturnDoesNotReadRejectedParams(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	var replyCtx context.Context
	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		replyCtx = ctx
	}, errorsHandler)

	w := serveWebhookReply(t, b, &models.Update{ID: 1})

	reader := &countingReadError{err: errors.New("late read failed")}
	err := b.WebhookReply(replyCtx, "sendDocument", &SendDocumentParams{
		ChatID:   1,
		Document: &models.InputFileUpload{Filename: "late.txt", Data: reader},
	})
	if !errors.Is(err, ErrorWebhookReplyUnavailable) {
		t.Fatalf("expected ErrorWebhookReplyUnavailable, got %v", err)
	}
	if reader.reads != 0 {
		t.Fatalf("expected rejected late reply to avoid reading upload data, got %d reads", reader.reads)
	}
	if w.Body.Len() != 0 {
		t.Fatalf("expected empty body, got %q", w.Body.String())
	}
}

// A3: once the request context is canceled, further calls are rejected and
// the canceled call contributes no section.
func TestWebhookReplyHandler_ReplyAfterContextCanceled(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	var errLate error
	var cancelRequest context.CancelFunc
	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		if err := b.WebhookReply(ctx, "sendMessage", &SendMessageParams{ChatID: 1, Text: "kept"}); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		cancelRequest()
		errLate = b.WebhookReply(ctx, "sendMessage", &SendMessageParams{ChatID: 1, Text: "late"})
	}, errorsHandler)

	updateBody, err := json.Marshal(&models.Update{ID: 1})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBuffer(updateBody))
	reqCtx, cancel := context.WithCancel(req.Context())
	cancelRequest = cancel

	w := httptest.NewRecorder()
	b.WebhookReplyHandler()(w, req.WithContext(reqCtx))

	if !errors.Is(errLate, ErrorWebhookReplyUnavailable) {
		t.Fatalf("expected ErrorWebhookReplyUnavailable, got %v", errLate)
	}

	sections := readWebhookReplySections(t, w)
	if len(sections) != 1 {
		t.Fatalf("expected only the pre-cancel reply, got %d sections", len(sections))
	}
	if got := sections[0]["text"]; len(got) != 1 || got[0] != "kept" {
		t.Fatalf("expected text kept, got %v", got)
	}
}

// A4: a handler panic is recovered; the response finishes with the sections
// appended before the panic and a 200 status.
func TestWebhookReplyHandler_PanicRecovered(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		if err := b.WebhookReply(ctx, "sendMessage", &SendMessageParams{ChatID: 1, Text: "before"}); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		panic("boom")
	}, errorsHandler)

	w := serveWebhookReply(t, b, &models.Update{ID: 1})

	if w.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	sections := readWebhookReplySections(t, w)
	if len(sections) != 1 {
		t.Fatalf("expected the reply appended before the panic, got %d sections", len(sections))
	}
	if got := sections[0]["text"]; len(got) != 1 || got[0] != "before" {
		t.Fatalf("expected text before, got %v", got)
	}
	if len(errorsHandler.errors) == 0 || !containsString(errorsHandler.errors[0].Error(), "boom") {
		t.Fatalf("expected the panic to be reported, got %v", errorsHandler.errors)
	}
}

// A4: a call made with the captured context after a panicked handler is
// rejected and cannot add a section.
func TestWebhookReplyHandler_ReplyAfterPanicRejected(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	var replyCtx context.Context
	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		replyCtx = ctx
		if err := b.WebhookReply(ctx, "sendMessage", &SendMessageParams{ChatID: 1, Text: "before"}); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		panic("boom")
	}, errorsHandler)

	w := serveWebhookReply(t, b, &models.Update{ID: 1})

	errLate := b.WebhookReply(replyCtx, "sendMessage", &SendMessageParams{ChatID: 1, Text: "after"})
	if !errors.Is(errLate, ErrorWebhookReplyUnavailable) {
		t.Fatalf("expected ErrorWebhookReplyUnavailable, got %v", errLate)
	}

	sections := readWebhookReplySections(t, w)
	if len(sections) != 1 {
		t.Fatalf("expected only the pre-panic reply, got %d sections", len(sections))
	}
	if got := sections[0]["text"]; len(got) != 1 || got[0] != "before" {
		t.Fatalf("expected text before, got %v", got)
	}
}

// The close transition used before writing the response body is the same
// gate as "response has started writing": once finish has run, calls are
// rejected and the accumulated bytes are untouched.
func TestWebhookReply_RejectAfterFinish(t *testing.T) {
	b := &Bot{}
	reply := &webhookReply{}
	ctx := context.WithValue(context.Background(), webhookReplyKey{}, reply)

	if err := b.WebhookReply(ctx, "logOut", nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	finalBody, contentType, ok := reply.finish()
	if !ok {
		t.Fatal("expected a finished reply with content")
	}
	mediaType, mediaParams, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "multipart/form-data" {
		t.Fatalf("unexpected content type %q: %v", contentType, err)
	}
	if _, err := multipart.NewReader(bytes.NewReader(finalBody), mediaParams["boundary"]).NextPart(); err != nil {
		t.Fatalf("final body is not a readable multipart message: %v", err)
	}

	before := append([]byte(nil), reply.body...)
	errLate := b.WebhookReply(ctx, "sendMessage", &SendMessageParams{ChatID: 1, Text: "late"})
	if !errors.Is(errLate, ErrorWebhookReplyUnavailable) {
		t.Fatalf("expected ErrorWebhookReplyUnavailable, got %v", errLate)
	}
	if !bytes.Equal(reply.body, before) {
		t.Fatal("late call mutated the accumulated body after finish")
	}

	// finish is idempotent and keeps returning the same complete body.
	again, _, ok := reply.finish()
	if !ok || !bytes.Equal(again, finalBody) {
		t.Fatal("second finish changed the finalized body")
	}
}

// A5: concurrent calls from many goroutines each occupy exactly one section,
// with no loss or duplication.
func TestWebhookReplyHandler_ConcurrentReplies(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	const n = 64

	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if err := b.WebhookReply(ctx, "sendMessage", &SendMessageParams{
					ChatID: 1,
					Text:   fmt.Sprintf("reply-%03d", i),
				}); err != nil {
					t.Errorf("unexpected error for reply %d: %v", i, err)
				}
			}(i)
		}
		wg.Wait()
	}, errorsHandler)

	w := serveWebhookReply(t, b, &models.Update{ID: 1})

	sections := readWebhookReplySections(t, w)
	if len(sections) != n {
		t.Fatalf("expected %d sections, got %d", n, len(sections))
	}

	seen := map[string]bool{}
	for _, section := range sections {
		text := section["text"]
		if len(text) != 1 {
			t.Fatalf("expected exactly one text field per section, got %v", section)
		}
		if seen[text[0]] {
			t.Fatalf("duplicate reply %q", text[0])
		}
		seen[text[0]] = true
		if got := section["method"]; len(got) != 1 || got[0] != "sendMessage" {
			t.Fatalf("expected each section to start with sendMessage, got %v", section["method"])
		}
	}
	if len(seen) != n {
		t.Fatalf("expected %d distinct replies, got %d", n, len(seen))
	}

	form := readWebhookReplyForm(t, w)
	if got := form["method"]; len(got) != n {
		t.Fatalf("expected %d method fields via ReadForm, got %d", n, len(got))
	}
}

// A5: among concurrent calls, failed builds do not take a section while every
// successful call does, and the body stays a valid multipart message.
func TestWebhookReplyHandler_ConcurrentMixedSuccessAndFailure(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	const successN = 32
	const failureN = 32
	errRead := errors.New("concurrent read failed")

	var (
		wg          sync.WaitGroup
		errMx       sync.Mutex
		failErrors  int
		successErrs int
	)

	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		for i := 0; i < successN; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if err := b.WebhookReply(ctx, "sendMessage", &SendMessageParams{
					ChatID: 1,
					Text:   fmt.Sprintf("ok-%03d", i),
				}); err != nil {
					errMx.Lock()
					successErrs++
					errMx.Unlock()
					t.Errorf("unexpected success-path error: %v", err)
				}
			}(i)
		}
		for i := 0; i < failureN; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := b.WebhookReply(ctx, "sendDocument", &SendDocumentParams{
					ChatID:   1,
					Document: &models.InputFileUpload{Filename: "broken.txt", Data: &countingReadError{err: errRead}},
				})
				if err == nil {
					t.Error("expected the broken upload call to fail")
					return
				}
				if errors.Is(err, ErrorWebhookReplyUnavailable) {
					t.Errorf("build failure must not be reported as unavailable: %v", err)
				}
				if !errors.Is(err, errRead) {
					t.Errorf("expected the underlying read error, got %v", err)
				}
				errMx.Lock()
				failErrors++
				errMx.Unlock()
			}()
		}
		wg.Wait()
	}, errorsHandler)

	w := serveWebhookReply(t, b, &models.Update{ID: 1})

	if successErrs != 0 {
		t.Fatalf("expected no errors from successful calls, got %d", successErrs)
	}
	if failErrors != failureN {
		t.Fatalf("expected %d failed calls, got %d", failureN, failErrors)
	}

	sections := readWebhookReplySections(t, w)
	if len(sections) != successN {
		t.Fatalf("expected %d sections (successes only), got %d", successN, len(sections))
	}

	seen := map[string]bool{}
	for _, section := range sections {
		if got := section["method"]; len(got) != 1 || got[0] != "sendMessage" {
			t.Fatalf("failed calls must not leave document sections, got %v", section["method"])
		}
		text := section["text"]
		if len(text) != 1 || seen[text[0]] {
			t.Fatalf("unexpected or duplicate section text %v", text)
		}
		seen[text[0]] = true
	}
}

// Failed calls are transactional: a failed first call leaves no section and a
// later successful call is the only one in the body.
func TestWebhookReplyHandler_FailedCallTakesNoSlot(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	var errFailed, errAfter error
	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		errFailed = b.WebhookReply(ctx, "sendDocument", &SendDocumentParams{
			ChatID:   1,
			Document: &models.InputFileUpload{Filename: "broken.txt", Data: &countingReadError{err: errors.New("read failed")}},
		})
		errAfter = b.WebhookReply(ctx, "sendMessage", &SendMessageParams{ChatID: 1, Text: "after"})
	}, errorsHandler)

	w := serveWebhookReply(t, b, &models.Update{ID: 1})

	if errFailed == nil || errors.Is(errFailed, ErrorWebhookReplyUnavailable) {
		t.Fatalf("expected a build error, got %v", errFailed)
	}
	if errAfter != nil {
		t.Fatalf("unexpected error for the call after a failed one: %v", errAfter)
	}

	sections := readWebhookReplySections(t, w)
	if len(sections) != 1 {
		t.Fatalf("expected the failed call to take no slot, got %d sections", len(sections))
	}
	if got := sections[0]["method"]; len(got) != 1 || got[0] != "sendMessage" {
		t.Fatalf("expected method sendMessage, got %v", got)
	}
	if got := sections[0]["text"]; len(got) != 1 || got[0] != "after" {
		t.Fatalf("expected text after, got %v", got)
	}
}

// A7: two updates served by the same Bot get isolated bodies.
func TestWebhookReplyHandler_UpdatesDoNotInterfere(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		if err := b.WebhookReply(ctx, "sendMessage", &SendMessageParams{ChatID: update.ID, Text: fmt.Sprintf("update %d", update.ID)}); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}, errorsHandler)

	w1 := serveWebhookReply(t, b, &models.Update{ID: 1})
	w2 := serveWebhookReply(t, b, &models.Update{ID: 2})

	sections1 := readWebhookReplySections(t, w1)
	sections2 := readWebhookReplySections(t, w2)

	if len(sections1) != 1 || len(sections2) != 1 {
		t.Fatalf("expected one section per response, got %d and %d", len(sections1), len(sections2))
	}
	if got := sections1[0]["text"]; len(got) != 1 || got[0] != "update 1" {
		t.Fatalf("unexpected first response text: %v", got)
	}
	if got := sections2[0]["text"]; len(got) != 1 || got[0] != "update 2" {
		t.Fatalf("unexpected second response text: %v", got)
	}
}

// A1/A7 through the real net/http server and wire protocol, including
// concurrent requests for different updates.
func TestWebhookReplyHandler_HTTPServerConcurrentUpdates(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		if err := b.WebhookReply(ctx, "answerCallbackQuery", &AnswerCallbackQueryParams{
			CallbackQueryID: fmt.Sprintf("cb-%d", update.ID),
		}); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		if err := b.WebhookReply(ctx, "sendMessage", &SendMessageParams{
			ChatID: update.ID,
			Text:   fmt.Sprintf("message-%d", update.ID),
		}); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}, errorsHandler)

	srv := httptest.NewServer(b.WebhookReplyHandler())
	defer srv.Close()

	client := &http.Client{Timeout: 10 * time.Second}

	const n = 12
	var wg sync.WaitGroup
	errCh := make(chan error, n)
	for i := 1; i <= n; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()

			reqBody, _ := json.Marshal(&models.Update{ID: int64(id)})
			resp, err := client.Post(srv.URL, "application/json", bytes.NewBuffer(reqBody))
			if err != nil {
				errCh <- fmt.Errorf("update %d: post: %w", id, err)
				return
			}
			defer resp.Body.Close()

			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				errCh <- fmt.Errorf("update %d: read: %w", id, err)
				return
			}
			if resp.StatusCode != http.StatusOK {
				errCh <- fmt.Errorf("update %d: status %d body %s", id, resp.StatusCode, raw)
				return
			}

			sections := readWebhookReplySectionsBytes(t, resp.Header.Get("Content-Type"), raw)
			if len(sections) != 2 {
				errCh <- fmt.Errorf("update %d: expected 2 sections, got %d (%s)", id, len(sections), raw)
				return
			}
			if got := sections[0]["method"]; len(got) != 1 || got[0] != "answerCallbackQuery" {
				errCh <- fmt.Errorf("update %d: bad first method %v", id, got)
				return
			}
			if got := sections[0]["callback_query_id"]; len(got) != 1 || got[0] != fmt.Sprintf("cb-%d", id) {
				errCh <- fmt.Errorf("update %d: bad callback id %v", id, got)
				return
			}
			if got := sections[1]["method"]; len(got) != 1 || got[0] != "sendMessage" {
				errCh <- fmt.Errorf("update %d: bad second method %v", id, got)
				return
			}
			if got := sections[1]["text"]; len(got) != 1 || got[0] != fmt.Sprintf("message-%d", id) {
				errCh <- fmt.Errorf("update %d: bad text %v", id, got)
				return
			}
			errCh <- nil
		}(i)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		if err != nil {
			t.Error(err)
		}
	}
}

// A4 over a real HTTP server: a panicking handler must not hang the
// connection or crash the process; the client gets 200 with the pre-panic
// section and the server keeps serving.
func TestWebhookReplyHandler_HTTPServerPanicRecovered(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		if err := b.WebhookReply(ctx, "sendMessage", &SendMessageParams{ChatID: 1, Text: "before-panic"}); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		panic("boom-over-http")
	}, errorsHandler)

	srv := httptest.NewServer(b.WebhookReplyHandler())
	defer srv.Close()

	client := &http.Client{Timeout: 5 * time.Second}

	postPanicUpdate := func(id int64) ([]byte, string, int) {
		t.Helper()
		reqBody, _ := json.Marshal(&models.Update{ID: id})
		resp, err := client.Post(srv.URL, "application/json", bytes.NewBuffer(reqBody))
		if err != nil {
			t.Fatalf("update %d: request failed (connection hung or server crashed): %v", id, err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("update %d: read body: %v", id, err)
		}
		return raw, resp.Header.Get("Content-Type"), resp.StatusCode
	}

	raw, contentType, code := postPanicUpdate(42)
	if code != http.StatusOK {
		t.Fatalf("expected 200 after panic recovery, got %d, body %s", code, raw)
	}
	sections := readWebhookReplySectionsBytes(t, contentType, raw)
	if len(sections) != 1 {
		t.Fatalf("expected exactly the pre-panic section, got %d: %s", len(sections), raw)
	}
	if got := sections[0]["text"]; len(got) != 1 || got[0] != "before-panic" {
		t.Fatalf("unexpected section text: %v", sections[0])
	}

	// The server is still alive and recovers again on the next request.
	raw2, ct2, code2 := postPanicUpdate(43)
	if code2 != http.StatusOK {
		t.Fatalf("expected the server to keep serving with 200, got %d", code2)
	}
	if sections := readWebhookReplySectionsBytes(t, ct2, raw2); len(sections) != 1 {
		t.Fatalf("expected one section on the follow-up request, got %d", len(sections))
	}
}

// writeGateRecorder wraps httptest.ResponseRecorder and invokes onWrite on the
// first body Write, simulating a call that arrives after the response has
// started being written.
type writeGateRecorder struct {
	*httptest.ResponseRecorder
	once    sync.Once
	onWrite func()
}

func (w *writeGateRecorder) Write(p []byte) (int, error) {
	w.once.Do(w.onWrite)
	return w.ResponseRecorder.Write(p)
}

// A2/response-lifecycle: a WebhookReply call made from inside the first
// response Write (after WriteHeader and after finalization closed the reply)
// is rejected with ErrorWebhookReplyUnavailable and cannot append. The handler
// must not hold the reply mutex across the write, otherwise this same-goroutine
// call would self-deadlock.
func TestWebhookReplyHandler_CallAfterWriteStartedRejected(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	var replyCtx context.Context
	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		replyCtx = ctx
		if err := b.WebhookReply(ctx, "sendMessage", &SendMessageParams{ChatID: 1, Text: "kept"}); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}, errorsHandler)

	updateBody, err := json.Marshal(&models.Update{ID: 1})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBuffer(updateBody))

	rec := httptest.NewRecorder()
	gate := &writeGateRecorder{ResponseRecorder: rec}

	var lateErr error
	gate.onWrite = func() {
		lateErr = b.WebhookReply(replyCtx, "sendMessage", &SendMessageParams{ChatID: 1, Text: "during-write"})
	}

	b.WebhookReplyHandler()(gate, req)

	if !errors.Is(lateErr, ErrorWebhookReplyUnavailable) {
		t.Fatalf("expected ErrorWebhookReplyUnavailable for a call during write, got %v", lateErr)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, rec.Code)
	}

	sections := readWebhookReplySections(t, rec)
	if len(sections) != 1 {
		t.Fatalf("expected only the pre-write section, got %d", len(sections))
	}
	if got := sections[0]["text"]; len(got) != 1 || got[0] != "kept" {
		t.Fatalf("unexpected section content: %v", sections[0])
	}
}

func TestWebhookReplyHandler_Middlewares(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	var calls []string
	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		calls = append(calls, "handler")
	}, errorsHandler)
	b.middlewares = []Middleware{
		func(next HandlerFunc) HandlerFunc {
			return func(ctx context.Context, b *Bot, update *models.Update) {
				calls = append(calls, "middleware")
				next(ctx, b, update)
			}
		},
	}

	serveWebhookReply(t, b, &models.Update{ID: 1})

	if len(calls) != 2 || calls[0] != "middleware" || calls[1] != "handler" {
		t.Fatalf("expected middleware then handler, got %v", calls)
	}
}

func TestWebhookReplyHandler_RegisteredHandler(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		t.Error("expected the registered handler, got the default handler")
	}, errorsHandler)

	var called bool
	b.RegisterHandlerInlineQuery(func(ctx context.Context, b *Bot, update *models.Update) {
		called = true
	})

	serveWebhookReply(t, b, &models.Update{
		ID:          1,
		InlineQuery: &models.InlineQuery{ID: "42"},
	})

	if !called {
		t.Fatal("expected the registered handler to be called")
	}
}

func TestWebhookReplyHandler_InvalidSecretToken(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		t.Error("expected handler not to be called")
	}, errorsHandler)
	b.webhookSecretToken = "secret"

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(`{"update_id":1}`))
	req.Header.Set("X-Telegram-Bot-Api-Secret-Token", "wrong")
	w := httptest.NewRecorder()

	b.WebhookReplyHandler()(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected status %d, got %d", http.StatusUnauthorized, w.Code)
	}
	if len(errorsHandler.errors) == 0 {
		t.Fatal("expected an error, but none occurred")
	}
}

func TestWebhookReplyHandler_ValidSecretToken(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	var called bool
	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		called = true
	}, errorsHandler)
	b.webhookSecretToken = "secret"

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(`{"update_id":1}`))
	req.Header.Set("X-Telegram-Bot-Api-Secret-Token", "secret")
	w := httptest.NewRecorder()

	b.WebhookReplyHandler()(w, req)

	if !called {
		t.Fatal("expected handler to be called")
	}
	if w.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, w.Code)
	}
}

func TestWebhookReplyHandler_ReadBodyError(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		t.Error("expected handler not to be called")
	}, errorsHandler)

	req := httptest.NewRequest(http.MethodPost, "/", errReader(errors.New("read error")))
	w := httptest.NewRecorder()

	b.WebhookReplyHandler()(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
	if len(errorsHandler.errors) == 0 || !containsString(errorsHandler.errors[0].Error(), "read error") {
		t.Fatalf("expected read body error, got %v", errorsHandler.errors)
	}
}

func TestWebhookReplyHandler_DecodeError(t *testing.T) {
	errorsHandler := &mockErrorsHandler{}

	b := newWebhookReplyTestBot(func(ctx context.Context, b *Bot, update *models.Update) {
		t.Error("expected handler not to be called")
	}, errorsHandler)

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString("{invalid json}"))
	w := httptest.NewRecorder()

	b.WebhookReplyHandler()(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
	if len(errorsHandler.errors) == 0 || !containsString(errorsHandler.errors[0].Error(), "error decode request body") {
		t.Fatalf("expected decode error, got %v", errorsHandler.errors)
	}
}
