package game

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"hs-server/internal/session"
)

// DebugHandler 是本机 JSON 业务演练接口，不是 Android 客户端协议。
// 它使用独立的调试会话名额管理器（HTTP 演练会话与 TCP 网关名额互不占用），
// 不挂载 TCP 网关观察端点；生产入口请用 DebugHandlerWithGateway 传入真实管理器。
func DebugHandler(service *Service, maxSessions int) http.Handler {
	return DebugHandlerWithGateway(service, nil, maxSessions)
}

// DebugHandlerWithGateway 在业务演练接口之外，额外暴露 TCP 网关真实名额
// 计数/拒绝统计与角色绑定结果的只读观察端点：
//
//	GET /debug/gateway/sessions  会话计数、上限、累计申请/归还/拒绝/回收
//	GET /debug/gateway/list      当前会话记录（ID/IP/创建与最近活动）
//	GET /debug/gateway/bindings  角色当前绑定与最近绑定事件
//
// gateway 为 nil 时仅保留原有演练接口。
func DebugHandlerWithGateway(service *Service, gateway *session.Manager, maxSessions int) http.Handler {
	manager := session.NewManager(maxSessions)
	var mu sync.Mutex
	type entry struct {
		connection *Connection
		touched    time.Time
	}
	connections := map[string]entry{}
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, value any) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(value)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		write(w, map[string]string{"状态": "正常", "模式": "本机业务演练"})
	})
	if gateway != nil {
		mux.HandleFunc("GET /debug/gateway/sessions", func(w http.ResponseWriter, _ *http.Request) {
			write(w, gateway.Stats())
		})
		mux.HandleFunc("GET /debug/gateway/list", func(w http.ResponseWriter, _ *http.Request) {
			write(w, map[string]any{"sessions": gateway.Sessions()})
		})
		mux.HandleFunc("GET /debug/gateway/bindings", func(w http.ResponseWriter, _ *http.Request) {
			write(w, map[string]any{
				"stats":    service.BindingStats(),
				"bindings": service.RoleBindings(),
				"events":   service.BindingEvents(),
			})
		})
	}
	mux.HandleFunc("POST /debug/session", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		var stale []*Connection
		for id, item := range connections {
			if time.Since(item.touched) > 5*time.Minute {
				delete(connections, id)
				manager.Remove(id)
				stale = append(stale, item.connection)
			}
		}
		s, err := manager.New(r.RemoteAddr)
		if err != nil {
			mu.Unlock()
			for _, c := range stale {
				service.Detach(c)
			}
			http.Error(w, "调试会话已满", http.StatusServiceUnavailable)
			return
		}
		connections[s.ID] = entry{connection: NewConnection(), touched: time.Now()}
		mu.Unlock()
		// 过期调试连接同样走唯一 Detach，释放在线集合与角色绑定通知。
		for _, c := range stale {
			service.Detach(c)
		}
		write(w, map[string]string{"session_id": s.ID})
	})
	for _, endpoint := range []string{"POST /debug/rpc", "POST /debug/become-player", "DELETE /debug/session"} {
		mux.HandleFunc(endpoint, func(w http.ResponseWriter, r *http.Request) {
			var request struct {
				SessionID string            `json:"session_id"`
				Method    string            `json:"method"`
				Args      []json.RawMessage `json:"args"`
			}
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			decoder := json.NewDecoder(r.Body)
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&request); err != nil {
				http.Error(w, "请求 JSON 无效", http.StatusBadRequest)
				return
			}
			if err := decoder.Decode(new(any)); err != io.EOF {
				http.Error(w, "请求包含多余内容", http.StatusBadRequest)
				return
			}
			mu.Lock()
			item, ok := connections[request.SessionID]
			var retired *Connection
			if ok && time.Since(item.touched) > 5*time.Minute {
				delete(connections, request.SessionID)
				manager.Remove(request.SessionID)
				retired = item.connection
				ok = false
			}
			if ok {
				item.touched = time.Now()
				connections[request.SessionID] = item
			}
			if ok && r.Method == "DELETE" {
				delete(connections, request.SessionID)
				manager.Remove(request.SessionID)
				retired = item.connection
			}
			mu.Unlock()
			// 与 TCP 连接一致：删除/过期调试会话时唯一 Detach，
			// 保证角色解绑通知恰好一次且不留在线记录。
			if retired != nil {
				service.Detach(retired)
			}
			if !ok {
				http.Error(w, "调试会话不存在或已过期", http.StatusNotFound)
				return
			}
			if r.Method == "DELETE" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			var pushes []Push
			var err error
			if r.URL.Path == "/debug/become-player" {
				pushes, err = service.BecomePlayer(item.connection)
			} else {
				pushes, err = service.Handle(r.Context(), item.connection, request.Method, request.Args)
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			write(w, map[string]any{"phase": item.connection.Phase(), "pushes": pushes})
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			http.Error(w, "调试接口仅允许本机访问", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}
