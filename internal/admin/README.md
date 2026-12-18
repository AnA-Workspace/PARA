# 관리 엔드포인트 연결

`admin.New(admin.Options{Key: key, Source: source, Health: probe, LogoSVG: logo})`를
호출하고 반환된 핸들러를 `/admin`, `/admin/` 하위 경로, `/healthz`, `/metrics`에 등록합니다.
기존 게이트웨이는 나머지 경로를 처리합니다.

- `Key`: 별도 `PARA_ADMIN_KEY` 값입니다. 시작 시 호출자가 게이트웨이 API 키와
  같지 않은지 확인합니다. 빈 값이면 `LocalOnly`가 켜져 있지 않는 한 관리 경로와 `/metrics`는 `404`를 반환합니다.
  Basic Auth 사용자 이름은 `admin`입니다. 로컬 접속 또는 HTTPS를 사용합니다.
- `LocalOnly`: 호출자가 명시적 루프백 IP에만 바인드하는 경우에만 사용합니다. 프록시로 노출하지 않습니다.
- `Operator`, `DefaultStrategy`: `operator.Store`와 YAML 기본 전략을 연결하면 대시보드에서 전략 변경과 호출 키 발급·폐기를 할 수 있습니다.
- `Source`: `admin.SnapshotSource` 또는 `admin.SnapshotFunc`로 구현합니다.
  동시 호출이 가능해야 하며, 카탈로그의 공개 ID와 준비 여부, 공급자 서킷 상태,
  현재 프로세스의 누적 요청 카운터만 전달합니다. 한 모델의 현재 서킷 상태는
  공급자 열을 통해 확인합니다. 공급자 키, 요청 데이터, 원본 오류는 DTO에 넣지 않습니다.
  요청 카운터가 연결되지 않은 경우 `Counters`를 `nil`로 둡니다.
- 할당량은 고유한 공유 그룹마다 `store.Snapshot(ctx, group, limits)`를 호출해
  `admin.Quota{Group: group, Snapshot: view}`로 전달합니다. `limits`에는 라우팅에서
  사용하는 동일한 한도를 전달합니다. 스냅샷은 예약이나 정리 작업을 수행하지 않습니다.
  조회 실패를 반환하면 관리 페이지와 메트릭은 일반 `503` 응답을 반환합니다.
- `Health`: 선택 사항인 로컬 상태 검사입니다. 외부 공급자를 호출하지 않습니다.
  검사하지 않거나 통과하면 `/healthz`는 `200 ok`를, 실패하면 `503 unavailable`을
  반환합니다. 상태 검사는 관리 키나 스냅샷에 의존하지 않습니다.
- `LogoSVG`: 선택 사항입니다. 실행 파일에 기존 `assets/para-logo.svg`를 임베드하거나
  신뢰할 수 있는 정적 파일에서 읽어 바이트를 전달합니다. 값이 없으면 PARA 텍스트를
  표시합니다.

상태 조회는 `GET`만 처리합니다. `/admin/strategy`, `/admin/keys/issue`, `/admin/keys/revoke`는 같은 출처의 폼 `POST`만 처리합니다. `/metrics`는 Prometheus 텍스트 형식으로
공급자·모델 수와 요청 카운터를 제공하며, ID는 메트릭 라벨에 사용하지 않습니다.
