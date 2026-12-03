package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// These tests exercise POST /fn/orders (the shop project's idempotent order
// function) through the real HTTP router: first order, idempotent replay,
// payload conflicts, out-of-stock rollback and concurrent submissions.

type httpResult struct {
	code int
	out  map[string]any
	raw  string
}

// doAsync fires one request through the same router api.do uses, so tests can
// overlap several submissions.
func (a *testAPI) doAsync(method, path, body string, headers ...string) <-chan httpResult {
	ch := make(chan httpResult, 1)
	go func() {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "192.0.2.1:1234"
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		a.handler.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		ch <- httpResult{rec.Code, out, rec.Body.String()}
	}()
	return ch
}

func stockOf(t *testing.T, dbPath, productID string) int {
	t.Helper()
	db, err := openSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT stock FROM products WHERE id = ?`, productID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func orderID(t *testing.T, out map[string]any) string {
	t.Helper()
	order, ok := out["order"].(map[string]any)
	if !ok {
		t.Fatalf("no order in response: %v", out)
	}
	id, _ := order["id"].(string)
	if id == "" {
		t.Fatalf("order has no id: %v", order)
	}
	return id
}

func TestOrder_FirstOrderSucceeds(t *testing.T) {
	api := newShopAPI(t)

	code, out, raw := api.do("POST", "/fn/orders", `{"product_id":"`+widget+`","qty":2}`, "Idempotency-Key", "k-first")
	if code != http.StatusCreated || out["left"] != float64(1) {
		t.Fatalf("first order: %d %s", code, raw)
	}
	orderID(t, out)
	if n := countRows(t, api.dbPath, "orders"); n != 1 {
		t.Fatalf("want 1 order, got %d", n)
	}
	if s := stockOf(t, api.dbPath, widget); s != 1 {
		t.Fatalf("want stock 1, got %d", s)
	}
}

func TestOrder_IdempotentReplayReturnsSameOrder(t *testing.T) {
	api := newShopAPI(t)
	body := `{"product_id":"` + widget + `","qty":2}`

	code, out, raw := api.do("POST", "/fn/orders", body, "Idempotency-Key", "k-dup")
	if code != http.StatusCreated {
		t.Fatalf("first order: %d %s", code, raw)
	}
	firstID := orderID(t, out)

	// The same submission retried with the same key returns the first
	// response; no second order, no second stock deduction.
	for i := 0; i < 2; i++ {
		code, out2, raw2 := api.do("POST", "/fn/orders", body, "Idempotency-Key", "k-dup")
		if code != http.StatusCreated || raw2 != raw {
			t.Fatalf("retry %d: want identical 201 response, got %d %s (first: %s)", i, code, raw2, raw)
		}
		if id := orderID(t, out2); id != firstID {
			t.Fatalf("retry %d: want order %s, got %s", i, firstID, id)
		}
	}
	if n := countRows(t, api.dbPath, "orders"); n != 1 {
		t.Fatalf("replayed submission created orders: %d", n)
	}
	if s := stockOf(t, api.dbPath, widget); s != 1 {
		t.Fatalf("stock deducted more than once: %d", s)
	}
}

func TestOrder_WithoutKeyIsNormalOrder(t *testing.T) {
	api := newShopAPI(t)
	body := `{"product_id":"` + widget + `","qty":1}`

	code, out, raw := api.do("POST", "/fn/orders", body)
	if code != http.StatusCreated {
		t.Fatalf("first keyless order: %d %s", code, raw)
	}
	code, out2, raw2 := api.do("POST", "/fn/orders", body)
	if code != http.StatusCreated {
		t.Fatalf("second keyless order: %d %s", code, raw2)
	}
	if orderID(t, out) == orderID(t, out2) {
		t.Fatalf("two normal orders share an id: %s", raw2)
	}
	if n := countRows(t, api.dbPath, "orders"); n != 2 {
		t.Fatalf("want 2 orders, got %d", n)
	}
	if s := stockOf(t, api.dbPath, widget); s != 1 {
		t.Fatalf("want stock 1, got %d", s)
	}
}

func TestOrder_SameKeyDifferentContentRejected(t *testing.T) {
	api := newShopAPI(t)

	code, _, raw := api.do("POST", "/fn/orders", `{"product_id":"`+widget+`","qty":1}`, "Idempotency-Key", "k-mix")
	if code != http.StatusCreated {
		t.Fatalf("first order: %d %s", code, raw)
	}

	// Same key, different quantity or different product: rejected, and the
	// stored order is untouched.
	for _, body := range []string{
		`{"product_id":"` + widget + `","qty":2}`,
		`{"product_id":"` + gadget + `","qty":1}`,
	} {
		code, out, raw := api.do("POST", "/fn/orders", body, "Idempotency-Key", "k-mix")
		if code != http.StatusConflict || out["error"] == nil {
			t.Errorf("%s: want 409 conflict, got %d %s", body, code, raw)
		}
	}
	if n := countRows(t, api.dbPath, "orders"); n != 1 {
		t.Fatalf("conflicting submissions created orders: %d", n)
	}
	if s := stockOf(t, api.dbPath, widget); s != 2 {
		t.Fatalf("widget stock changed by rejected requests: %d", s)
	}
	if s := stockOf(t, api.dbPath, gadget); s != 10 {
		t.Fatalf("gadget stock changed by rejected requests: %d", s)
	}
}

func TestOrder_OutOfStockRollsBack(t *testing.T) {
	api := newShopAPI(t)
	body := `{"product_id":"` + widget + `","qty":5}`

	code, out, raw := api.do("POST", "/fn/orders", body, "Idempotency-Key", "k-oos")
	if code != http.StatusConflict || out["error"] != "out of stock" || out["available"] != float64(3) {
		t.Fatalf("out of stock: %d %s", code, raw)
	}
	if n := countRows(t, api.dbPath, "orders"); n != 0 {
		t.Fatalf("rolled-back order persisted: %d orders", n)
	}
	if s := stockOf(t, api.dbPath, widget); s != 3 {
		t.Fatalf("stock changed by rolled-back order: %d", s)
	}

	// The failed response is the key's result: a retry replays it.
	code, out, raw = api.do("POST", "/fn/orders", body, "Idempotency-Key", "k-oos")
	if code != http.StatusConflict || out["error"] != "out of stock" {
		t.Fatalf("replayed out of stock: %d %s", code, raw)
	}

	// Ordering normally afterwards still works and sees the untouched stock.
	code, out, raw = api.do("POST", "/fn/orders", `{"product_id":"`+widget+`","qty":1}`, "Idempotency-Key", "k-after")
	if code != http.StatusCreated || out["left"] != float64(2) {
		t.Fatalf("order after rollback: %d %s", code, raw)
	}
	if s := stockOf(t, api.dbPath, widget); s != 2 {
		t.Fatalf("want stock 2, got %d", s)
	}
}

func TestOrder_ConcurrentSameProductOnlyOneWins(t *testing.T) {
	api := newShopAPI(t)
	execSQL(t, api.dbPath, `UPDATE products SET stock = 1 WHERE id = ?`, widget)

	body := `{"product_id":"` + widget + `","qty":1}`
	first := api.doAsync("POST", "/fn/orders", body, "Idempotency-Key", "k-race-1")
	second := api.doAsync("POST", "/fn/orders", body, "Idempotency-Key", "k-race-2")
	results := []httpResult{<-first, <-second}

	var created, conflicted int
	for _, res := range results {
		switch {
		case res.code == http.StatusCreated:
			created++
		case res.code == http.StatusConflict && res.out["error"] == "out of stock" && res.out["available"] == float64(0):
			conflicted++
		default:
			t.Errorf("unexpected result: %d %s", res.code, res.raw)
		}
	}
	if created != 1 || conflicted != 1 {
		t.Fatalf("want exactly one 201 and one 409, got %d/%d: %v", created, conflicted, results)
	}
	if n := countRows(t, api.dbPath, "orders"); n != 1 {
		t.Fatalf("want 1 order, got %d", n)
	}
	if s := stockOf(t, api.dbPath, widget); s != 0 {
		t.Fatalf("want stock 0, got %d", s)
	}
}

func TestOrder_ConcurrentSameKeyDeductsOnce(t *testing.T) {
	api := newShopAPI(t)
	body := `{"product_id":"` + gadget + `","qty":2}`

	const n = 4
	chs := make([]<-chan httpResult, n)
	for i := range chs {
		chs[i] = api.doAsync("POST", "/fn/orders", body, "Idempotency-Key", "k-storm")
	}
	var firstID, firstRaw string
	for i, ch := range chs {
		res := <-ch
		if res.code != http.StatusCreated {
			t.Fatalf("request %d: %d %s", i, res.code, res.raw)
		}
		if i == 0 {
			firstID, firstRaw = orderID(t, res.out), res.raw
			continue
		}
		if id := orderID(t, res.out); id != firstID {
			t.Fatalf("request %d: want order %s, got %s", i, firstID, id)
		}
		if res.raw != firstRaw {
			t.Fatalf("request %d: response differs from the first: %s vs %s", i, res.raw, firstRaw)
		}
	}
	if got := countRows(t, api.dbPath, "orders"); got != 1 {
		t.Fatalf("concurrent duplicate created orders: %d", got)
	}
	if s := stockOf(t, api.dbPath, gadget); s != 8 {
		t.Fatalf("stock deducted more than once: %d", s)
	}
}
