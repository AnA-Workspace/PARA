# HOJ (AI Route) 연결

공식 출처: https://aiapi.hoj.kr/developers (2026-12-18 읽기 전용 확인).

공급자 ID는 `hoj`, 고정 채팅 주소는 `https://aiapi.hoj.kr/api/v1/chat/completions`다. 공식 Base URL은 `https://aiapi.hoj.kr/api/v1`이며 `Authorization: Bearer <토큰>` 인증을 사용한다. 웹에서 만든 API 키와 OAuth 액세스 토큰을 받는다. PARA에서는 `HOJ_API_KEY` 환경변수에 웹 API 키를 넣는 방법을 권장한다. 키 원문을 YAML이나 로그에 넣지 않는다. PARA 클라이언트 호출 키와 HOJ 공급자 키는 서로 다르다.

기존 공통 전송기로 JSON 응답과 SSE(`data: …`, `data: [DONE]`)를 처리한다. 문서상 마지막 사용량 청크는 `stream_options.include_usage: true`로 요청할 수 있다. 오류는 공통 공급자 오류 처리와 라우터 정책을 따르며 업스트림 진단/키는 클라이언트에 노출하지 않는다. 리디렉션이나 전송 계층의 자동 재시도는 없다.

## 활성화 전 확인

`config.example.yaml`의 HOJ 항목은 기본 비활성이다. 문서에는 현재 사용 가능한 무료 채팅 모델 ID와 고정 RPM/RPD/TPM 수치가 없다. 예시의 `auto`, 무검열 모델, FIM 모델은 모두 `free: false`다. 무료 모델은 크레딧 한도에서 차감되지 않는다고 설명하지만, 이것만으로 계정의 유료 초과 차단이나 데이터 이용 정책을 확인할 수는 없다.

1. 운영자가 HOJ 키로 `GET https://aiapi.hoj.kr/api/v1/models`를 별도로 확인한다. `free: true`이고 `chat: false`가 아닌 모델의 정확한 ID만 사용한다. 계정 권한과 모델 목록은 바뀔 수 있다. PARA는 모델을 자동 발견하거나 유료 모델을 가져오지 않는다.
2. 공식 무료 조건과 계정의 유료 초과 차단을 확인한 후에만 `no_paid_overflow: true`로 설정한다. 공개 문서만으로 확인할 수 없으면 비활성 상태를 유지한다. HOJ 자체의 `auto`는 등록할 수 없다.
3. 양수 `limits.rpm/rpd/tpm`을 확인된 계정 한도 이내의 보수적인 로컬 상한으로 설정한다. HOJ의 주간/5시간 크레딧 한도를 PARA의 RPM/RPD/TPM으로 변환하지 않는다. 미확인 한도 헤더도 해석하지 않는다.
4. 기존 모델 양식에 ID, `free_verified: true`, 공식 HTTPS `evidence`, 실제 확인일 `verified_at`을 기록한다. 근거는 30일 뒤 만료된다. 데이터 이용을 확인해 `data_use`를 설정하고 필요한 경우 `allow_data_use`에 명시적으로 동의한다. 기능은 모델별 확인 후 기존 capabilities 설정으로 켠다.
5. `enabled: true`로 설정하고 재시작한다. `/v1/models`에서 공개 ID `hoj/<모델 ID>`를 확인한다. 고정 호출과 `free/auto` 모두 기존 카탈로그/쿼터 검증을 거친다. 누락 키는 경로를 숨긴다.

`/admin/`의 HOJ 섹션에서 활성화, 유료 초과 차단 확인, RPM/RPD/TPM, 모델과 근거를 저장할 수 있다. 근거 URL에는 쿼리나 프래그먼트 없이 공식 HTTPS 주소를 입력한다. 저장한 값은 `server.db_path`에 `.operator.db`를 붙인 SQLite 파일에 보존되며 **다음 서버 시작부터** YAML의 해당 HOJ 항목보다 우선한다. 저장 이력이 없으면 YAML을 그대로 사용한다. `api_key_env`와 `group`은 YAML에서 관리하며, HOJ 항목을 생략하면 각각 `HOJ_API_KEY`, `hoj`가 사용된다. 화면에는 현재 프로세스의 키 설정 여부만 표시된다. 키를 환경에 추가하거나 교체했다면 서버를 재시작한다. 저장한 근거가 만료돼도 서버는 시작되며, 해당 모델은 근거를 갱신하고 다시 시작할 때까지 라우팅되지 않는다.

공식 문서는 OAuth 액세스 토큰 유효기간을 24시간으로 설명한다. 이 어댑터는 OAuth 로그인/갱신/폐기를 구현하지 않으며, 액세스 토큰을 환경변수로 넣어도 만료 시 직접 교체해야 한다. FIM `/completions`, 이미지 입력, 프로필/사용량 조회도 이 변경의 범위에 포함하지 않는다. 실계정 호출 없이 모의 전송으로 검증했다.
