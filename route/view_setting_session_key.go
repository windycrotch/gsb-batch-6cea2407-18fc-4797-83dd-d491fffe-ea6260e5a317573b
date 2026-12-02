package route

import (
	"opennamu/route/tool"
)

// View_setting_session_key 는 관리자 세션 키 순환 설정 페이지를 렌더링한다.
// 기존 /setting 설정 인덱스의 항목으로 진입하며, backlink_reset 페이지와 같은
// 단순 서버 렌더링 폼 패턴을 따른다.
func View_setting_session_key(config tool.Config) string {
	db := tool.DB_connect()
	defer tool.DB_close(db)

	if !tool.Check_permission(db, "setting_manage", config.IP) {
		return tool.Get_error_page(db, config, "auth")
	}

	// rotation_id 는 이번 페이지 로드에 대한 요청 식별자다. 같은 폼의 재전송이
	// 멱등 처리되도록 hidden 필드로 담아 POST 한다. 값은 [0-9a-zA-Z]만 사용하는
	// 랜덤 키라 HTML attribute 로 그대로 넣어도 안전하다.
	rotation_id := tool.Get_random_key(32)

	data_html := `<form method="post" action="/setting/session_key">` +
		`<span>` + tool.Get_language(db, "session_key_rotate_description", true) + `</span><hr class="main_hr">` +
		`<input type="hidden" name="rotation_id" value="` + rotation_id + `">` +
		`<button id="opennamu_save_button" type="submit">` +
		tool.Get_language(db, "session_key_rotate_button", true) +
		`</button>` +
		`</form>`

	return tool.Get_template(
		db,
		config,
		tool.Get_language(db, "session_key_rotate", true),
		data_html,
		[]any{},
		[][]any{
			{"setting", tool.Get_language(db, "return", true)},
		},
		map[string]string{},
	)
}
