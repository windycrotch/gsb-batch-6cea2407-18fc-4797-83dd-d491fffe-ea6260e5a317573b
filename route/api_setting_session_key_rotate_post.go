package route

import (
	"opennamu/route/tool"
)

// Api_setting_session_key_rotate 는 관리자가 세션 서명 키를 즉시 회전한다.
//
// 권한은 설정 인덱스와 같은 setting_manage 로 검사하며(API가 스스로 강제),
// 회전 자체는 tool의 활성 Session_key_manager 가 담당한다. manager는 새 키를
// DB에 먼저 저장하고 성공한 뒤에만 활성 store를 교체하므로, 저장 실패 시 기존
// 키로 계속 서비스되고 이 함수는 error/persist_failed 를 반환한다.
//
// rotation_id 는 관리자 설정 페이지가 렌더될 때 발급한 요청 식별자다. 같은
// rotation_id 로 재전송하면(더블 클릭, 네트워크 재시도) 추가 회전 없이 원래
// 결과를 그대로 반환한다. 빈 값이면 매번 새로운 회전으로 처리한다.
//
// 반환 map 키는 기존 설정 API 규약(response + 상태 값)을 따른다.
func Api_setting_session_key_rotate(config tool.Config, rotation_id string) map[string]any {
	db := tool.DB_connect()
	defer tool.DB_close(db)

	return_data := make(map[string]any)
	if !tool.Check_permission(db, "setting_manage", config.IP) {
		return_data["response"] = "require auth"
		return return_data
	}

	result := tool.Rotate_active_session_key(rotation_id)

	return_data["response"] = result.Response
	return_data["rotated"] = result.Rotated
	return_data["replayed"] = result.Replayed
	return_data["generation"] = result.Generation
	if result.Error_code != "" {
		return_data["data"] = result.Error_code
	}

	return return_data
}
