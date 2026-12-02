package route

import (
	"opennamu/route/tool"
)

// View_setting_session_key_post 는 순환 폼 제출을 처리하고 결과 페이지를
// 렌더링한다. 권한 검사와 실제 회전은 Api_setting_session_key_rotate 가
// 책임지므로 View는 반환 상태에 따라 화면/오류 표시만 한다.
func View_setting_session_key_post(config tool.Config, form map[string]string) string {
	db := tool.DB_connect()
	defer tool.DB_close(db)

	rotation_id := form["rotation_id"]
	api_data := Api_setting_session_key_rotate(config, rotation_id)
	response, _ := api_data["response"].(string)

	if response == "require auth" {
		return tool.Get_error_page(db, config, "auth")
	}
	if response != "ok" {
		// 저장 실패 등 모든 처리 실패는 기존 키가 그대로 서비스 중이므로,
		// 관리자에게 실패 사실을 명확히 보여주고 다시 시도할 수 있게 한다.
		data_html := "<ul>" +
			"<li>" + tool.Get_language(db, "session_key_rotate_failed", true) + "</li>" +
			"</ul>"

		return tool.Get_template(
			db,
			config,
			tool.Get_language(db, "session_key_rotate", true),
			data_html,
			[]any{},
			[][]any{
				{"setting", tool.Get_language(db, "return", true)},
				{"setting/session_key", tool.Get_language(db, "session_key_rotate_button", true)},
			},
			map[string]string{},
		)
	}

	data_html := "<ul>"
	if replayed, _ := api_data["replayed"].(bool); replayed {
		data_html += "<li>" + tool.Get_language(db, "session_key_rotate_idempotent", true) + "</li>"
	}
	data_html += "<li>" + tool.Get_language(db, "session_key_rotate_success", true) + "</li>"
	data_html += "</ul>"

	return tool.Get_template(
		db,
		config,
		tool.Get_language(db, "session_key_rotate", true),
		data_html,
		[]any{},
		[][]any{
			{"setting", tool.Get_language(db, "return", true)},
			{"setting/session_key", tool.Get_language(db, "session_key_rotate_button", true)},
		},
		map[string]string{},
	)
}
