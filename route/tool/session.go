package tool

import (
	"net/http"
	"strings"

	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
)

const session_cookie_name = "opennamu_session"

// Session_middleware 는 요청마다 현재 세션 키 세대를 사용하는 세션 미들웨어를
// 반환한다. 키는 시작 시 DB(other.session_key) → NAMU_SESSION_KEY env → 랜덤
// 순으로 해석하고, 관리자 회전(Rotate_active_session_key)이 성공하면 같은
// manager의 동적 store가 새 키 세대로 교체된다.
//
// 기존 호출자(프로덕션 main, 각종 HTTP 테스트)가 매번 이 함수를 호출해 독립적인
// manager를 받을 수 있도록, 호출 시 새 manager를 만들고 프로세스 활성 슬롯에
// 등록한다. 프로덕션에서는 main이 한 번만 호출하므로 라우트 API가 그 manager를
// 회전한다.
func Session_middleware() gin.HandlerFunc {
	manager := New_db_session_key_manager()
	Set_active_session_key_manager(manager)
	return manager.Middleware()
}

func Get_session(c *gin.Context) sessions.Session {
	session := sessions.Default(c)
	session.Options(Session_options(Is_https(c)))

	return session
}

func Session_options(secure bool) sessions.Options {
	return sessions.Options{
		Path:     "/",
		MaxAge:   0,
		Secure:   secure,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
}

// Is_https checks if the client is connecting over HTTPS. TLS at the
// application level always means HTTPS. A forwarded X-Forwarded-Proto: https
// header is only trusted when the immediate TCP peer is a configured trusted
// proxy (the same policy used for IP resolution), so an untrusted client
// cannot force the Secure flag on session cookies.
func Is_https(c *gin.Context) bool {
	if c.Request.TLS != nil {
		return true
	}
	peer, ok := parse_remote_addr(c.Request.RemoteAddr)
	if !ok || !is_trusted_peer(peer) {
		return false
	}
	return strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https")
}
