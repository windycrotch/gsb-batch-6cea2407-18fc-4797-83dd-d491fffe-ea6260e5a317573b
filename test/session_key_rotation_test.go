package test

// Session key rotation coverage for the operational feature implemented in
// route/tool/session_key_manager.go and the /setting/session_key routes.
//
// The tests exercise the real public surface:
//   - tool.Session_middleware / Session_key_manager (the production wiring),
//   - route.Api_setting_session_key_rotate / View_setting_session_key*,
//   - real HTTP cookies through httptest servers, including concurrent logins
//     interleaved with rotations, and a fresh manager per "restart".

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"opennamu/route"
	"opennamu/route/tool"
)

var session_rot_id_re = regexp.MustCompile(`name="rotation_id" value="([0-9A-Za-z]+)"`)

// session_rot_setup boots an isolated sqlite DB with the owner group seeded
// (admin_ip owns everything), puts the session key resolution on the DB path
// (no ambient NAMU_SESSION_KEY), and starts a test server whose router wires
// the real rotation View/API handlers exactly like root routes_setting.go.
func session_rot_setup(t *testing.T) (*sql.DB, *httptest.Server, gin.HandlerFunc) {
	t.Helper()

	db := audit_setup(t, "sqlite")
	audit_seed_auth(db, t)
	t.Setenv("NAMU_SESSION_KEY", "")
	session_rot_release_lang_pool(t)

	previous_mode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(previous_mode) })

	middleware := tool.Session_middleware()
	server := httptest.NewServer(session_rot_router(middleware))
	t.Cleanup(server.Close)

	return db, server, middleware
}

// session_rot_router registers the test identity/login endpoints together with
// the production rotation endpoints using the real route package functions.
func session_rot_router(middleware gin.HandlerFunc) *gin.Engine {
	router := gin.New()
	router.Use(middleware)

	router.GET("/__test/whoami", func(c *gin.Context) {
		user_id, _ := tool.Get_session(c).Get("id").(string)
		if user_id == "" {
			user_id = "anonymous"
		}
		c.String(http.StatusOK, user_id)
	})

	router.GET("/__test/login/:user_id", func(c *gin.Context) {
		session := tool.Get_session(c)
		session.Set("id", c.Param("user_id"))
		if err := session.Save(); err != nil {
			c.String(http.StatusInternalServerError, "session save failed")
			return
		}
		c.Status(http.StatusNoContent)
	})

	router.GET("/setting/session_key", func(c *gin.Context) {
		c.Data(
			http.StatusOK,
			"text/html; charset=utf-8",
			[]byte(route.View_setting_session_key(route.Make_route_config(c))),
		)
	})
	router.POST("/setting/session_key", func(c *gin.Context) {
		_ = c.Request.ParseForm()
		form := map[string]string{}
		for name, values := range c.Request.PostForm {
			if len(values) > 0 {
				form[name] = values[0]
			}
		}
		c.Data(
			http.StatusOK,
			"text/html; charset=utf-8",
			[]byte(route.View_setting_session_key_post(route.Make_route_config(c), form)),
		)
	})
	router.POST("/api/v2/setting/session_key/rotate", func(c *gin.Context) {
		c.JSON(
			http.StatusOK,
			route.Api_setting_session_key_rotate(route.Make_route_config(c), c.PostForm("rotation_id")),
		)
	})

	return router
}

func session_rot_whoami(t *testing.T, base_url string, cookie *http.Cookie) string {
	t.Helper()
	status, body := Bbs_subscription_http_request(t, base_url, http.MethodGet, "/__test/whoami", cookie, nil)
	if status != http.StatusOK {
		t.Fatalf("whoami status=%d body=%s", status, body)
	}
	return string(body)
}

func session_rot_post_json(t *testing.T, base_url, path string, cookie *http.Cookie, form url.Values) map[string]any {
	t.Helper()
	status, body := Bbs_subscription_http_request(t, base_url, http.MethodPost, path, cookie, form)
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("POST %s status=%d body=%s: invalid JSON: %v", path, status, body, err)
	}
	if status != http.StatusOK {
		t.Fatalf("POST %s status=%d body=%s", path, status, body)
	}
	return parsed
}

func session_rot_db_key(t *testing.T, db *sql.DB) string {
	t.Helper()
	var key string
	if err := db.QueryRow(
		`select data from other where name = 'session_key' and coverage = '' limit 1`,
	).Scan(&key); err != nil {
		t.Fatalf("read persisted session_key: %v", err)
	}
	return key
}

// session_rot_release_lang_pool closes the process-wide language connection
// pool that template rendering (the load_lang filter) opens against this
// test's sqlite file. On Windows an open handle makes t.TempDir removal fail
// with a sharing violation, which the testing package reports as a test error.
// The next test rebuilds the pool for its own DB identity.
func session_rot_release_lang_pool(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		if pool := tool.Get_lang_db(); pool != nil {
			_ = pool.Close()
		}
	})
}

// Test_session_key_rotation_normal_flow covers the happy path, the admin entry
// page, permission enforcement, immediate invalidation of old cookies, replay
// rejection, idempotent duplicate triggers, and recognition of cookies issued
// after rotation.
func Test_session_key_rotation_normal_flow(t *testing.T) {
	db, server, middleware := session_rot_setup(t)
	manager := tool.Get_active_session_key_manager()
	old_secret := manager.Current_secret()
	if old_secret == "" {
		t.Fatal("initial session secret is empty")
	}

	admin_cookie := Bbs_subscription_http_session_cookie(t, "admin_ip", middleware)
	plain_cookie := Bbs_subscription_http_session_cookie(t, "session_rotation_plain", middleware)
	if _, err := db.Exec(
		`insert into user_set (name, id, data) values ('acl', 'session_rotation_plain', 'user')`,
	); err != nil {
		t.Fatalf("seed plain user: %v", err)
	}

	if got := session_rot_whoami(t, server.URL, admin_cookie); got != "admin_ip" {
		t.Fatalf("admin baseline identity = %q, want admin_ip", got)
	}
	if got := session_rot_whoami(t, server.URL, plain_cookie); got != "session_rotation_plain" {
		t.Fatalf("plain baseline identity = %q", got)
	}
	if got := session_rot_whoami(t, server.URL, nil); got != "anonymous" {
		t.Fatalf("anonymous identity = %q, want anonymous", got)
	}

	// The settings entry page renders the rotation form with a per-page id.
	status, body := Bbs_subscription_http_request(
		t, server.URL, http.MethodGet, "/setting/session_key", admin_cookie, nil,
	)
	if status != http.StatusOK {
		t.Fatalf("GET /setting/session_key status=%d", status)
	}
	page_html := string(body)
	title := tool.Get_language(db, "session_key_rotate", true)
	if !strings.Contains(page_html, title) {
		t.Fatalf("rotation page missing title %q", title)
	}
	match := session_rot_id_re.FindSubmatch(body)
	if match == nil {
		t.Fatalf("rotation page missing hidden rotation_id: %s", page_html)
	}
	page_rotation_id := string(match[1])

	// A non-privileged user cannot open the page or call the API.
	if _, body := Bbs_subscription_http_request(
		t, server.URL, http.MethodGet, "/setting/session_key", plain_cookie, nil,
	); !strings.Contains(string(body), tool.Get_language(db, "authority_error", true)) {
		t.Fatal("plain user saw the rotation page instead of the authority error")
	}
	denied := session_rot_post_json(
		t, server.URL, "/api/v2/setting/session_key/rotate", plain_cookie,
		url.Values{"rotation_id": {"denied-rotation"}},
	)
	if denied["response"] != "require auth" {
		t.Fatalf("plain user rotation response = %#v, want require auth", denied)
	}
	if manager.Generation() != 0 {
		t.Fatalf("denied rotation advanced generation to %d", manager.Generation())
	}

	// The admin submits the HTML form from the settings entry: one real rotation.
	status, body = Bbs_subscription_http_request(
		t, server.URL, http.MethodPost, "/setting/session_key", admin_cookie,
		url.Values{"rotation_id": {page_rotation_id}},
	)
	if status != http.StatusOK || !strings.Contains(string(body), tool.Get_language(db, "session_key_rotate_success", true)) {
		t.Fatalf("HTML rotation result status=%d body=%s", status, body)
	}
	if manager.Generation() != 1 {
		t.Fatalf("generation after HTML rotation = %d, want 1", manager.Generation())
	}
	new_secret := manager.Current_secret()
	if new_secret == old_secret {
		t.Fatal("rotation did not change the active secret")
	}
	if persisted := session_rot_db_key(t, db); persisted != new_secret {
		t.Fatalf("persisted key = active key? db=%q active=%q", persisted, new_secret)
	}

	// Every pre-rotation cookie, including the admin's, is now anonymous.
	for name, cookie := range map[string]*http.Cookie{
		"admin": admin_cookie,
		"plain": plain_cookie,
	} {
		if got := session_rot_whoami(t, server.URL, cookie); got != "anonymous" {
			t.Fatalf("old %s cookie still identifies as %q after rotation", name, got)
		}
	}
	// Replaying the old admin cookie against the settings page lands on the
	// logged-out/authority page instead of the rotation form.
	_, body = Bbs_subscription_http_request(
		t, server.URL, http.MethodGet, "/setting/session_key", admin_cookie, nil,
	)
	if strings.Contains(string(body), `name="rotation_id"`) {
		t.Fatal("old admin cookie still reached the rotation form after rotation")
	}
	if !strings.Contains(string(body), tool.Get_language(db, "authority_error", true)) {
		t.Fatal("old admin cookie did not receive the authority/login error page")
	}

	// Re-submitting the same rotation id through the API is idempotent: no new
	// generation, no new key, and the cached outcome (replayed) is returned.
	replayed := route.Api_setting_session_key_rotate(tool.Config{IP: "admin_ip"}, page_rotation_id)
	if replayed["response"] != "ok" || replayed["replayed"] != true || replayed["rotated"] != false {
		t.Fatalf("duplicate rotation id result = %#v, want cached replay", replayed)
	}
	if replayed["generation"].(int64) != 1 {
		t.Fatalf("replay changed generation: %#v", replayed["generation"])
	}
	if manager.Generation() != 1 || manager.Current_secret() != new_secret {
		t.Fatal("idempotent replay changed active key/generation")
	}

	// Manager-level duplicate triggers with a fresh id also dedupe.
	first := manager.Rotate_session_key("unit-idem-key")
	second := manager.Rotate_session_key("unit-idem-key")
	third := manager.Rotate_session_key("unit-idem-key")
	if !first.Rotated || first.Generation != 2 {
		t.Fatalf("first unit rotation = %#v, want rotated generation 2", first)
	}
	if !second.Replayed || second.Rotated || second.Generation != 2 {
		t.Fatalf("second unit rotation = %#v, want replay of generation 2", second)
	}
	if !third.Replayed || third.Generation != 2 {
		t.Fatalf("third unit rotation = %#v, want replay of generation 2", third)
	}
	if manager.Generation() != 2 {
		t.Fatalf("generation after duplicate triggers = %d, want 2", manager.Generation())
	}
	if persisted := session_rot_db_key(t, db); persisted != manager.Current_secret() {
		t.Fatalf("DB key %q != active key %q after idempotent rotations", persisted, manager.Current_secret())
	}

	// A new admin login after rotation gets a cookie the current key recognizes,
	// and can open the settings page again.
	admin_after := Bbs_subscription_http_session_cookie(t, "admin_ip", middleware)
	if got := session_rot_whoami(t, server.URL, admin_after); got != "admin_ip" {
		t.Fatalf("post-rotation admin cookie identity = %q, want admin_ip", got)
	}
	_, body = Bbs_subscription_http_request(
		t, server.URL, http.MethodGet, "/setting/session_key", admin_after, nil,
	)
	if !strings.Contains(string(body), title) || !strings.Contains(string(body), `name="rotation_id"`) {
		t.Fatal("new admin login could not open the rotation page")
	}

	// The JSON API route over HTTP performs another rotation; the cookie used
	// for that request is invalidated afterwards, while a fresh login works.
	api_resp := session_rot_post_json(
		t, server.URL, "/api/v2/setting/session_key/rotate", admin_after,
		url.Values{"rotation_id": {"http-api-rotation"}},
	)
	if api_resp["response"] != "ok" || api_resp["rotated"] != true {
		t.Fatalf("HTTP API rotation response = %#v", api_resp)
	}
	if gen, _ := api_resp["generation"].(float64); int64(gen) != 3 {
		t.Fatalf("HTTP API generation = %v, want 3", api_resp["generation"])
	}
	if got := session_rot_whoami(t, server.URL, admin_after); got != "anonymous" {
		t.Fatalf("cookie used for the last rotation still identifies as %q", got)
	}
	admin_final := Bbs_subscription_http_session_cookie(t, "admin_ip", middleware)
	if got := session_rot_whoami(t, server.URL, admin_final); got != "admin_ip" {
		t.Fatalf("final new login identity = %q, want admin_ip", got)
	}
}

// Test_session_key_rotation_persist_failure_rollback verifies that when the
// key cannot be persisted the old key keeps serving, the admin sees the
// failure (JSON and HTML), retries with the same id are deduped without
// additional writes, and a real SQL persistence error is propagated.
func Test_session_key_rotation_persist_failure_rollback(t *testing.T) {
	db := audit_setup(t, "sqlite")
	audit_seed_auth(db, t)
	t.Setenv("NAMU_SESSION_KEY", "")
	session_rot_release_lang_pool(t)

	previous_mode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(previous_mode) })

	save_calls := int32(0)
	failing_manager := tool.New_session_key_manager_with_io(
		"stable-old-session-secret-0123456789abcdef",
		tool.Load_session_key_secret,
		func(secret string) error {
			atomic.AddInt32(&save_calls, 1)
			return errors.New("simulated persistence failure")
		},
	)
	tool.Set_active_session_key_manager(failing_manager)
	middleware := failing_manager.Middleware()
	server := httptest.NewServer(session_rot_router(middleware))
	t.Cleanup(server.Close)

	old_secret := failing_manager.Current_secret()
	admin_cookie := Bbs_subscription_http_session_cookie(t, "admin_ip", middleware)
	if got := session_rot_whoami(t, server.URL, admin_cookie); got != "admin_ip" {
		t.Fatalf("baseline identity = %q, want admin_ip", got)
	}

	// First failed rotation through the JSON API.
	failed := session_rot_post_json(
		t, server.URL, "/api/v2/setting/session_key/rotate", admin_cookie,
		url.Values{"rotation_id": {"fail-rotation-id"}},
	)
	if failed["response"] != "error" || failed["data"] != "persist_failed" {
		t.Fatalf("failed rotation response = %#v, want error/persist_failed", failed)
	}
	if failing_manager.Generation() != 0 || failing_manager.Current_secret() != old_secret {
		t.Fatal("failed rotation swapped the active key/generation")
	}
	if atomic.LoadInt32(&save_calls) != 1 {
		t.Fatalf("persist calls = %d, want 1", save_calls)
	}

	// Retrying the same id returns the cached failure and does not write again.
	retry := session_rot_post_json(
		t, server.URL, "/api/v2/setting/session_key/rotate", admin_cookie,
		url.Values{"rotation_id": {"fail-rotation-id"}},
	)
	if retry["response"] != "error" || retry["replayed"] != true {
		t.Fatalf("retry of failed id = %#v, want cached failure replay", retry)
	}
	if atomic.LoadInt32(&save_calls) != 1 {
		t.Fatalf("cached failure retry triggered %d persist calls, want 1", save_calls)
	}

	// The HTML form surfaces the failure message to the administrator.
	status, body := Bbs_subscription_http_request(
		t, server.URL, http.MethodPost, "/setting/session_key", admin_cookie,
		url.Values{"rotation_id": {"fail-html-id"}},
	)
	if status != http.StatusOK {
		t.Fatalf("failure page status=%d", status)
	}
	if !strings.Contains(string(body), tool.Get_language(db, "session_key_rotate_failed", true)) {
		t.Fatalf("failure page did not show the failure language string: %s", body)
	}
	if atomic.LoadInt32(&save_calls) != 2 {
		t.Fatalf("new-id failed attempt persist calls = %d, want 2", save_calls)
	}

	// The old key keeps authenticating existing cookies and new logins.
	if got := session_rot_whoami(t, server.URL, admin_cookie); got != "admin_ip" {
		t.Fatalf("old admin cookie after failed rotation = %q, want admin_ip", got)
	}
	recovered_user := Bbs_subscription_http_session_cookie(t, "failure_still_logged_in", middleware)
	if got := session_rot_whoami(t, server.URL, recovered_user); got != "failure_still_logged_in" {
		t.Fatalf("new login under preserved key = %q", got)
	}

	// Real persistence path: dropping the other table makes Persist_session_key
	// fail and the manager must keep its previous key.
	if _, err := db.Exec(`drop table other`); err != nil {
		t.Fatalf("drop other table: %v", err)
	}
	if err := tool.Persist_session_key(db, "key-that-must-not-be-saved"); err == nil {
		t.Fatal("Persist_session_key succeeded against a missing other table, want error")
	}
	real_fail_manager := tool.New_session_key_manager_with_io(
		"real-old-secret-after-db-failure",
		nil,
		func(secret string) error { return tool.Persist_session_key(db, secret) },
	)
	result := real_fail_manager.Rotate_session_key("real-db-fail")
	if result.Response != "error" || result.Error_code != "persist_failed" || result.Rotated {
		t.Fatalf("real DB failure rotation result = %#v", result)
	}
	if real_fail_manager.Current_secret() != "real-old-secret-after-db-failure" ||
		real_fail_manager.Generation() != 0 {
		t.Fatal("manager changed key/generation after a real persistence failure")
	}
}

// Test_session_key_rotation_concurrent_login_and_rotate interleaves many real
// HTTP logins/identity checks with concurrent rotation API calls (including a
// duplicate rotation id). The invariant is that every observed identity is
// either the requesting user or anonymous — never another user — and that the
// pre-rotation cookie is rejected once rotations settle while a fresh login
// under the final key works.
func Test_session_key_rotation_concurrent_login_and_rotate(t *testing.T) {
	db, server, _ := session_rot_setup(t)
	manager := tool.Get_active_session_key_manager()

	old_cookie, err := session_rot_login_cookie(server.URL, "concurrent_old_user")
	if err != nil {
		t.Fatalf("issue pre-rotation cookie: %v", err)
	}
	if got, err := session_rot_whoami_raw(server.URL, old_cookie); err != nil || got != "concurrent_old_user" {
		t.Fatalf("pre-rotation identity = %q err=%v", got, err)
	}

	const login_workers = 24
	const rotation_workers = 8

	var wg sync.WaitGroup
	var rotate_failures int64
	var login_results sync.Map

	for i := 0; i < rotation_workers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			rotation_id := fmt.Sprintf("concurrent-rotation-%d", index)
			result := route.Api_setting_session_key_rotate(tool.Config{IP: "admin_ip"}, rotation_id)
			if result["response"] != "ok" {
				atomic.AddInt64(&rotate_failures, 1)
				t.Logf("rotation %d failed: %#v", index, result)
			}
			if index == 0 {
				// Duplicate submission of the same id must not add a generation.
				replay := route.Api_setting_session_key_rotate(tool.Config{IP: "admin_ip"}, rotation_id)
				if replay["response"] != "ok" || replay["replayed"] != true {
					atomic.AddInt64(&rotate_failures, 1)
					t.Logf("duplicate rotation result: %#v", replay)
				}
			}
		}(i)
	}

	for i := 0; i < login_workers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			user_id := fmt.Sprintf("concurrent_user_%02d", index)
			cookie, login_err := session_rot_login_cookie(server.URL, user_id)
			identity := ""
			var who_err error
			if login_err == nil {
				identity, who_err = session_rot_whoami_raw(server.URL, cookie)
			}
			login_results.Store(index, session_rot_login_result{
				user_id:  user_id,
				identity: identity,
				err:      login_err,
				who_err:  who_err,
			})
		}(i)
	}

	wg.Wait()

	if atomic.LoadInt64(&rotate_failures) != 0 {
		t.Fatalf("concurrent rotations had %d failures", rotate_failures)
	}
	// Eight distinct ids → exactly eight successful generations; the duplicated
	// id-0 call is a replay and does not advance the counter.
	if generation := manager.Generation(); generation != rotation_workers {
		t.Fatalf("final generation = %d, want %d", generation, rotation_workers)
	}
	if persisted := session_rot_db_key(t, db); persisted != manager.Current_secret() {
		t.Fatalf("after concurrent rotations DB key != active key")
	}

	login_results.Range(func(key, value any) bool {
		result := value.(session_rot_login_result)
		if result.err != nil || result.who_err != nil {
			t.Errorf("concurrent login %s error: login=%v who=%v", result.user_id, result.err, result.who_err)
			return true
		}
		if result.identity != result.user_id && result.identity != "anonymous" {
			t.Errorf("identity confusion for %s: observed %q", result.user_id, result.identity)
		}
		return true
	})

	// The cookie issued before the rotation burst must not recover identity.
	if got, err := session_rot_whoami_raw(server.URL, old_cookie); err != nil || got != "anonymous" {
		t.Fatalf("pre-rotation cookie after burst = %q err=%v, want anonymous", got, err)
	}

	// A login after everything settles is recognized under the final key.
	final_cookie, err := session_rot_login_cookie(server.URL, "concurrent_final_user")
	if err != nil {
		t.Fatalf("final login: %v", err)
	}
	if got, err := session_rot_whoami_raw(server.URL, final_cookie); err != nil || got != "concurrent_final_user" {
		t.Fatalf("final login identity = %q err=%v", got, err)
	}
}

type session_rot_login_result struct {
	user_id  string
	identity string
	err      error
	who_err  error
}

var session_rot_http_client = &http.Client{Timeout: 30 * time.Second}

func session_rot_login_cookie(base_url, user_id string) (*http.Cookie, error) {
	request, err := http.NewRequest(
		http.MethodGet,
		base_url+"/__test/login/"+url.PathEscape(user_id),
		nil,
	)
	if err != nil {
		return nil, err
	}
	response, err := session_rot_http_client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	_, _ = io.ReadAll(response.Body)
	if response.StatusCode != http.StatusNoContent {
		return nil, fmt.Errorf("login %s status=%d", user_id, response.StatusCode)
	}
	for _, cookie := range response.Cookies() {
		if cookie.Name == "opennamu_session" {
			return cookie, nil
		}
	}
	return nil, fmt.Errorf("login %s did not set opennamu_session cookie", user_id)
}

func session_rot_whoami_raw(base_url string, cookie *http.Cookie) (string, error) {
	request, err := http.NewRequest(http.MethodGet, base_url+"/__test/whoami", nil)
	if err != nil {
		return "", err
	}
	if cookie != nil {
		request.AddCookie(cookie)
	}
	response, err := session_rot_http_client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return "", err
	}
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("whoami status=%d body=%s", response.StatusCode, body)
	}
	return string(body), nil
}

// Test_session_key_rotation_restart_continuity verifies that a fresh process
// (a new Session_middleware/manager, exactly what main.go constructs on boot)
// loads the most recently rotated key from the database, rejects cookies from
// before the restart/rotation, and recognizes cookies issued after restart.
// It also covers a second rotation followed by another simulated restart.
func Test_session_key_rotation_restart_continuity(t *testing.T) {
	db := audit_setup(t, "sqlite")
	audit_seed_auth(db, t)
	t.Setenv("NAMU_SESSION_KEY", "")
	session_rot_release_lang_pool(t)

	previous_mode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(previous_mode) })

	// "Process 1": boot resolves the key (no stored row yet → random initial).
	middleware_one := tool.Session_middleware()
	manager_one := tool.Get_active_session_key_manager()
	initial_secret := manager_one.Current_secret()

	server_one := httptest.NewServer(session_rot_router(middleware_one))
	t.Cleanup(server_one.Close)

	old_cookie := Bbs_subscription_http_session_cookie(t, "restart_user", middleware_one)
	if got := session_rot_whoami(t, server_one.URL, old_cookie); got != "restart_user" {
		t.Fatalf("process-1 baseline identity = %q", got)
	}
	admin_cookie := Bbs_subscription_http_session_cookie(t, "admin_ip", middleware_one)

	// Rotate via the real HTTP API; the new key is persisted.
	api_resp := session_rot_post_json(
		t, server_one.URL, "/api/v2/setting/session_key/rotate", admin_cookie,
		url.Values{"rotation_id": {"restart-rotation-1"}},
	)
	if api_resp["response"] != "ok" || api_resp["rotated"] != true {
		t.Fatalf("restart scenario rotation = %#v", api_resp)
	}
	rotated_secret := manager_one.Current_secret()
	if rotated_secret == initial_secret {
		t.Fatal("rotation did not change the key")
	}
	if persisted := session_rot_db_key(t, db); persisted != rotated_secret {
		t.Fatalf("persisted key after rotation mismatch: db=%q active=%q", persisted, rotated_secret)
	}

	// "Process 2": a brand-new boot constructs a new manager from the DB.
	middleware_two := tool.Session_middleware()
	manager_two := tool.Get_active_session_key_manager()
	if manager_two.Current_secret() != rotated_secret {
		t.Fatalf(
			"restart reverted to a different key: restart=%q rotated=%q",
			manager_two.Current_secret(), rotated_secret,
		)
	}
	if manager_two.Generation() != 0 {
		t.Fatalf("fresh process generation = %d, want 0", manager_two.Generation())
	}

	server_two := httptest.NewServer(session_rot_router(middleware_two))
	t.Cleanup(server_two.Close)

	// The cookie issued by process 1 under the pre-restart key is replayed
	// against the restarted process and must not restore identity.
	if got := session_rot_whoami(t, server_two.URL, old_cookie); got != "anonymous" {
		t.Fatalf("old cookie survived restart+rotation: identity=%q", got)
	}

	// A login performed against the restarted process uses the persisted key
	// and is correctly recognized.
	restarted_cookie := Bbs_subscription_http_session_cookie(t, "restart_user", middleware_two)
	if got := session_rot_whoami(t, server_two.URL, restarted_cookie); got != "restart_user" {
		t.Fatalf("post-restart login identity = %q, want restart_user", got)
	}

	// Rotate again from the restarted process; persistence advances the row.
	second := route.Api_setting_session_key_rotate(tool.Config{IP: "admin_ip"}, "restart-rotation-2")
	if second["response"] != "ok" || second["generation"].(int64) != 1 {
		t.Fatalf("second rotation on restarted process = %#v", second)
	}
	second_secret := manager_two.Current_secret()
	if second_secret == rotated_secret {
		t.Fatal("second rotation did not change the key")
	}
	if persisted := session_rot_db_key(t, db); persisted != second_secret {
		t.Fatalf("DB key after second rotation = %q, active = %q", persisted, second_secret)
	}

	// "Process 3": another restart must keep the latest rotated key, and the
	// cookie issued under the previous restart generation is rejected while a
	// fresh login works.
	middleware_three := tool.Session_middleware()
	manager_three := tool.Get_active_session_key_manager()
	if manager_three.Current_secret() != second_secret {
		t.Fatalf("second restart did not keep the latest key: got %q want %q", manager_three.Current_secret(), second_secret)
	}
	server_three := httptest.NewServer(session_rot_router(middleware_three))
	t.Cleanup(server_three.Close)

	if got := session_rot_whoami(t, server_three.URL, restarted_cookie); got != "anonymous" {
		t.Fatalf("cookie from before the second rotation survived another restart: %q", got)
	}
	latest_cookie := Bbs_subscription_http_session_cookie(t, "restart_user", middleware_three)
	if got := session_rot_whoami(t, server_three.URL, latest_cookie); got != "restart_user" {
		t.Fatalf("login on third process identity = %q, want restart_user", got)
	}
}
