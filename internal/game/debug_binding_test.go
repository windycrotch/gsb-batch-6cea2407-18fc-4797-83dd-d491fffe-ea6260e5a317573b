package game

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"hs-server/internal/session"
)

// TestDebugHandlerSessionDeleteDetachesRoleBinding 验证本机调试接口的会话
// 删除/过期路径与 TCP 网关一致：become-player 绑定角色后 DELETE 调试会话，
// 业务层收到恰好一次解绑通知，角色绑定表清空（调试清理不再泄漏绑定）。
func TestDebugHandlerSessionDeleteDetachesRoleBinding(t *testing.T) {
	s := fixture(t)
	rec := &sgwBindingRecorder{}
	s.AddBindingListener(rec.listener())

	gwMgr := session.NewManager(2)
	h := DebugHandlerWithGateway(s, gwMgr, 2)

	call := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var reader *bytes.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			reader = bytes.NewReader(raw)
		} else {
			reader = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, reader)
		req.RemoteAddr = "127.0.0.1:51234"
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. 建立调试会话。
	rec0 := call(http.MethodPost, "/debug/session", nil)
	if rec0.Code != http.StatusOK {
		t.Fatalf("POST /debug/session=%d %s", rec0.Code, rec0.Body.String())
	}
	var created struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(rec0.Body.Bytes(), &created); err != nil || created.SessionID == "" {
		t.Fatalf("调试会话创建响应异常: %s", rec0.Body.String())
	}

	// 2. quick_login（args 为单元素 ClientInfo 数组，与 Handle 契约一致）。
	loginBody := map[string]any{
		"session_id": created.SessionID,
		"method":     "quick_login",
		"args": []any{ClientInfo{
			Hostnum: 10001, Account: "local", Password: "pw", HotfixIndex: 0, ConnType: 0,
		}},
	}
	if r := call(http.MethodPost, "/debug/rpc", loginBody); r.Code != http.StatusOK {
		t.Fatalf("debug quick_login=%d %s", r.Code, r.Body.String())
	}

	// 3. become-player 完成角色绑定。
	bpBody := map[string]any{"session_id": created.SessionID}
	if r := call(http.MethodPost, "/debug/become-player", bpBody); r.Code != http.StatusOK {
		t.Fatalf("debug become-player=%d %s", r.Code, r.Body.String())
	}
	if len(s.RoleBindings()) != 1 {
		t.Fatalf("become-player 后应有 1 个角色绑定: %+v", s.RoleBindings())
	}
	if rec.countKind(BindingEventBind) != 1 {
		t.Fatalf("应记录 1 次 bind: %+v", rec.snapshot())
	}

	// 4. 观察端点可读绑定与网关计数。
	if r := call(http.MethodGet, "/debug/gateway/bindings", nil); r.Code != http.StatusOK ||
		!bytes.Contains(r.Body.Bytes(), []byte(`"kind":"bind"`)) {
		t.Fatalf("绑定观察端点异常: code=%d body=%s", r.Code, r.Body.String())
	}
	if r := call(http.MethodGet, "/debug/gateway/sessions", nil); r.Code != http.StatusOK {
		t.Fatalf("会话计数端点异常: %d", r.Code)
	}

	// 5. 删除调试会话：必须唯一 Detach，产生恰好一次解绑并清空绑定。
	if r := call(http.MethodDelete, "/debug/session", bpBody); r.Code != http.StatusNoContent {
		t.Fatalf("DELETE /debug/session=%d %s", r.Code, r.Body.String())
	}
	if rec.countKind(BindingEventUnbind) != 1 {
		t.Fatalf("删除调试会话应恰好 1 次 unbind: %+v", rec.snapshot())
	}
	if len(s.RoleBindings()) != 0 {
		t.Fatalf("删除后角色绑定应清空: %+v", s.RoleBindings())
	}

	// 6. 重复删除返回 404，且不产生第二条解绑（Detach 幂等 + 会话已移除）。
	if r := call(http.MethodDelete, "/debug/session", bpBody); r.Code != http.StatusNotFound {
		t.Fatalf("重复删除应 404，实际 %d", r.Code)
	}
	if rec.countKind(BindingEventUnbind) != 1 {
		t.Fatalf("重复删除产生多余解绑: %+v", rec.snapshot())
	}
}
