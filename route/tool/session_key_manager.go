package tool

import (
	"crypto/sha256"
	"crypto/sha512"
	"database/sql"
	"log"
	"net/http"
	"os"
	"sync"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/memstore"
	"github.com/gin-gonic/gin"
	gorilla_sessions "github.com/gorilla/sessions"
)

// session_key_idem_max 는 동일 rotation_id 재전송 결과를 메모리에 보관하는 최대
// 건수다. 관리자 회전 요청은 드물고 id는 페이지 렌더마다 새로 발급되므로 작은
// FIFO 상한으로 충분하다.
const session_key_idem_max = 256

// Session_key_rotation_result 는 한 번의 회전 시도 결과다. API/View 모두 이 값을
// map으로 변환해 반환한다.
type Session_key_rotation_result struct {
	Response   string `json:"response"` // "ok" 또는 "error"
	Rotated    bool   `json:"rotated"`  // 새 세대 키가 활성화되었으면 true
	Replayed   bool   `json:"replayed"` // 동일 rotation_id의 캐시된 결과를 반환했으면 true
	Generation int64  `json:"generation"`
	Error_code string `json:"error_code,omitempty"`
}

// Dynamic_session_store 는 현재 활성 세션 store를 감싸는 교체 가능한 store다.
// 요청이 세션을 처음 해석할 때(Registry.Get) 현재 세대의 concrete store가 세션에
// 핀되므로, 같은 요청이 세대를 절반만 사용하는 일은 없다. 회전은 포인터 교체 한 번으로
// 모든 새 요청이 새 키를 쓰도록 전환된다.
type Dynamic_session_store struct {
	lock    sync.RWMutex
	current sessions.Store
}

func New_dynamic_session_store(initial sessions.Store) *Dynamic_session_store {
	return &Dynamic_session_store{current: initial}
}

func (d *Dynamic_session_store) Swap(next sessions.Store) {
	d.lock.Lock()
	d.current = next
	d.lock.Unlock()
}

func (d *Dynamic_session_store) active() sessions.Store {
	d.lock.RLock()
	defer d.lock.RUnlock()
	return d.current
}

func (d *Dynamic_session_store) Get(r *http.Request, name string) (*gorilla_sessions.Session, error) {
	return d.active().Get(r, name)
}

func (d *Dynamic_session_store) New(r *http.Request, name string) (*gorilla_sessions.Session, error) {
	return d.active().New(r, name)
}

func (d *Dynamic_session_store) Save(r *http.Request, w http.ResponseWriter, s *gorilla_sessions.Session) error {
	return d.active().Save(r, w, s)
}

func (d *Dynamic_session_store) Options(options sessions.Options) {
	d.active().Options(options)
}

// Build_session_store 는 주어진 평문 시크릿으로 기존과 동일한 파생 방식의
// memstore를 만든다. auth 키는 쿠키 서명에, encryption 키는 세션 ID 암호화에
// 사용된다.
func Build_session_store(secret string) sessions.Store {
	auth_key := sha512.Sum512([]byte(secret))
	encryption_key := sha256.Sum256([]byte("opennamu-session:" + secret))

	store := memstore.NewStore(auth_key[:], encryption_key[:])
	store.Options(Session_options(false))
	return store
}

// Session_key_manager 는 런타임에 교체되는 세션 서명 키와 그 세대 store를 소유한다.
// save_key/load_key 를 주입하면 영속화 계층을 교체할 수 있어 실패 경로를 결정적으로
// 테스트할 수 있다.
type Session_key_manager struct {
	rotate_lock sync.Mutex

	store      *Dynamic_session_store
	secret     string
	generation int64

	idem_map   map[string]Session_key_rotation_result
	idem_order []string

	load_key func() string
	save_key func(secret string) error
}

// New_session_key_manager 는 영속화 없이 메모리에서만 동작하는 manager를 만든다.
// 주로 단위 테스트와 회전 동작 검증에 사용한다.
func New_session_key_manager(secret string) *Session_key_manager {
	return New_session_key_manager_with_io(secret, nil, nil)
}

// New_session_key_manager_with_io 는 초기 키와 영속화/로드 함수를 받아 manager를
// 만든다. initial_secret 이 비어 있고 load가 있으면 load 결과를 사용하고, 그것도
// 없으면 랜덤 키를 생성한다. save가 nil이면 실제 DB 영속화를 사용한다.
func New_session_key_manager_with_io(initial_secret string, load func() string, save func(string) error) *Session_key_manager {
	if initial_secret == "" && load != nil {
		initial_secret = load()
	}
	if initial_secret == "" {
		initial_secret = Get_random_key(128)
	}

	manager := &Session_key_manager{
		store:    New_dynamic_session_store(Build_session_store(initial_secret)),
		secret:   initial_secret,
		load_key: load,
	}
	if save != nil {
		manager.save_key = save
	} else {
		manager.save_key = Default_persist_session_key
	}
	return manager
}

// New_db_session_key_manager 는 프로덕션/실제 DB 테스트 경로의 manager다.
// 시작 키는 영속된 session_key 를 우선하고, 없으면 NAMU_SESSION_KEY env,
// 그것도 없으면 랜덤 생성한다.
func New_db_session_key_manager() *Session_key_manager {
	return New_session_key_manager_with_io(Load_session_key_secret(), Load_session_key_secret, Default_persist_session_key)
}

// Middleware 는 이 manager의 동적 store를 사용하는 gin 세션 미들웨어를 반환한다.
func (m *Session_key_manager) Middleware() gin.HandlerFunc {
	return sessions.Sessions(session_cookie_name, m.store)
}

// Current_secret 은 현재 활성 평문 키를 반환한다(테스트/진단용).
func (m *Session_key_manager) Current_secret() string {
	m.rotate_lock.Lock()
	defer m.rotate_lock.Unlock()
	return m.secret
}

// Generation 은 최초 세대를 0으로 시작해 성공한 회전마다 1 증가한다.
func (m *Session_key_manager) Generation() int64 {
	m.rotate_lock.Lock()
	defer m.rotate_lock.Unlock()
	return m.generation
}

// Rotate_session_key 는 새 키를 생성하고, 영속화가 성공한 뒤에만 활성 store를
// 교체한다. 영속화 실패 시 기존 키/store는 그대로며 실패 결과를 반환한다.
// rotation_id 가 비어 있지 않으면 동일 id의 재요청을 멱등 처리한다.
func (m *Session_key_manager) Rotate_session_key(rotation_id string) Session_key_rotation_result {
	m.rotate_lock.Lock()
	defer m.rotate_lock.Unlock()

	if rotation_id != "" {
		if cached, ok := m.idem_map[rotation_id]; ok {
			// The replay itself performs no rotation; report the cached
			// outcome's generation but mark this call as a replay.
			cached.Replayed = true
			cached.Rotated = false
			return cached
		}
	}

	new_secret := Get_random_key(128)
	if err := m.save_key(new_secret); err != nil {
		log.Printf("[SESSION] session key rotation persistence failed; keeping the current key: %v", err)
		result := Session_key_rotation_result{
			Response:   "error",
			Generation: m.generation,
			Error_code: "persist_failed",
		}
		m.remember_idempotent(rotation_id, result)
		return result
	}

	m.store.Swap(Build_session_store(new_secret))
	m.secret = new_secret
	m.generation++

	log.Printf("[SESSION] session key rotated to generation %d; all previous session cookies are invalid", m.generation)
	result := Session_key_rotation_result{
		Response:   "ok",
		Rotated:    true,
		Generation: m.generation,
	}
	m.remember_idempotent(rotation_id, result)
	return result
}

func (m *Session_key_manager) remember_idempotent(rotation_id string, result Session_key_rotation_result) {
	if rotation_id == "" {
		return
	}
	if m.idem_map == nil {
		m.idem_map = make(map[string]Session_key_rotation_result)
	}
	m.idem_map[rotation_id] = result
	m.idem_order = append(m.idem_order, rotation_id)

	if len(m.idem_order) > session_key_idem_max {
		oldest := m.idem_order[0]
		m.idem_order = m.idem_order[1:]
		delete(m.idem_map, oldest)
	}
}

// Load_session_key_secret 은 시작 시 사용할 세션 키를 해석한다.
// 영속된 최근 회전 결과(DB)가 최우선이고, 그 다음이 운영 env 오버라이드,
// 마지막으로 빈 값(호출자가 랜덤 생성)을 반환한다.
func Load_session_key_secret() string {
	db := DB_connect()
	defer DB_close(db)

	stored := ""
	if QueryRow_DB(
		db,
		`select data from other where name = 'session_key' and coverage = '' limit 1`,
		[]any{&stored},
	) && stored != "" {
		return stored
	}

	if env_secret := os.Getenv("NAMU_SESSION_KEY"); env_secret != "" {
		return env_secret
	}

	return ""
}

// Persist_session_key 는 other.session_key 를 최신 키로 갱신한다.
// 표준 SQL(? 플레이스홀더)은 SQLite/MySQL/Turso 모두에서 동작한다.
// 기존 행이 없으면 삽입한다.
func Persist_session_key(db *sql.DB, secret string) error {
	result, err := db.Exec(
		DB_change(`update other set data = ? where name = 'session_key' and coverage = ''`),
		secret,
	)
	if err != nil {
		return err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected > 0 {
		return nil
	}

	_, err = db.Exec(
		DB_change(`insert into other (name, data, coverage) values ('session_key', ?, '')`),
		secret,
	)
	return err
}

// Default_persist_session_key 는 회전 manager의 기본 영속화 경로다.
func Default_persist_session_key(secret string) error {
	db := DB_connect()
	defer DB_close(db)
	return Persist_session_key(db, secret)
}

// 활성 manager 슬롯. 프로덕션에서는 main이 Session_middleware()를 한 번 호출하며
// 그 manager가 등록된다. 라우트 API는 이 슬롯의 manager를 회전한다.
var (
	active_session_manager_lock sync.RWMutex
	active_session_manager      *Session_key_manager
)

func Set_active_session_key_manager(manager *Session_key_manager) {
	active_session_manager_lock.Lock()
	defer active_session_manager_lock.Unlock()
	active_session_manager = manager
}

// Get_active_session_key_manager 는 등록된 manager를 반환하고, 없으면 DB 경로로
// 하나를 만들어 등록한다(라우트만 단독으로 호출되는 경우의 안전장치).
func Get_active_session_key_manager() *Session_key_manager {
	active_session_manager_lock.RLock()
	manager := active_session_manager
	active_session_manager_lock.RUnlock()
	if manager != nil {
		return manager
	}

	manager = New_db_session_key_manager()
	Set_active_session_key_manager(manager)
	return manager
}

func Rotate_active_session_key(rotation_id string) Session_key_rotation_result {
	return Get_active_session_key_manager().Rotate_session_key(rotation_id)
}
