# PARA 관리 화면

`/admin/`에서 관리자 Basic Auth로 로그인합니다. 공개 배포의 인증은 유지합니다.

- **라우팅 전략**: `free/auto` 요청에 적용하며 YAML 기본값과 현재값을 표시합니다. 무료 정책이나 공급자 인증 정보를 바꾸지 않습니다.
- **PARA 호출 키**: SDK가 이 서버의 `/v1` API를 호출할 때 사용합니다. 공급자 API 키 및 관리자 로그인 키와 별개입니다. 이름은 128 UTF-8 바이트 이내입니다(한글 약 42자).
- 발급값은 발급 응답에서만 복사할 수 있습니다. 이후 목록에는 이름, 공개 ID, 시각만 표시됩니다. 폐기하면 해당 키의 API 호출이 거절됩니다.
- SDK의 `base_url`/`baseURL`은 `http(s)://서버주소/v1`, `api_key`/`apiKey`는 발급한 PARA 호출 키로 설정합니다. 공급자 인증은 서버 설정에서 관리합니다.

## HTTP 폼 발급 오류 수정

격리된 메모리 DB 서버와 Chromium 156으로 비루프백 HTTP IP에서 재현했습니다. 기존 `Referrer-Policy: no-referrer`에서는 POST가 `Origin: null`로 전송되고 `Sec-Fetch-Site`가 없어 403이 발생했습니다. `same-origin` 정책에서는 같은 폼이 정확한 Origin을 보내 200으로 발급됩니다. 외부 사이트로는 referrer를 보내지 않습니다. CSRF 검사를 우회하거나 null Origin을 허용하지 않습니다. 프록시에서 Referrer-Policy를 다시 덮어쓰지 않도록 확인하세요.

자동 Go 회귀 검사는 Fetch Metadata 없는 정상 Origin의 발급, null/누락/외부 Origin 거절, 한글 바이트 제한, 키 사용/폐기/재시작을 검증합니다. 브라우저에서는 발급/일회 표시/폐기, 375·768·1024·1440px의 밝은/어두운 테마 및 가로 넘침을 확인했습니다. 실제 운영 서버나 공급자는 호출하지 않았습니다.

## UI 작업 근거

요청한 `nextlevelbuilder/ui-ux-pro-max-skill`의 실제 로컬 경로:
`/home/hello/ana/.claude/skills/ui-ux-pro-max/SKILL.md`.

`internal operations dashboard minimal --design-system` 검색에서 App Shell과 Minimalism & Swiss Style을 확인했고, `error summary validation --domain ux` 및 접근성/터치/성능 참조를 검토했습니다. 기존 Go HTML 템플릿과 로고를 유지하며 구역 탐색, 중립색 토큰, 시스템 한글 글꼴, 44px 이상 컨트롤, 키보드 초점, 작은 화면 폼과 내부 스크롤 표에 적용했습니다. 별도 프레임워크나 외부 폰트 요청을 추가하지 않았습니다.
