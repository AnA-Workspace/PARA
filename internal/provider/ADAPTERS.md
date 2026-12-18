# 공급자 어댑터 추가

OpenAI 호환 공급자라면 `internal/provider/<공급자>.go` 한 파일과 YAML 항목으로 추가할 수 있다. 다음은 컴파일 가능한 형태를 보여주는 가상의 예시다. `.invalid` 주소를 가진 예시는 운영에 등록하지 않는다.

```go
package provider

func init() {
    register("example", adapter{
        endpoint:      "https://api.example.invalid/v1/chat/completions",
        evidenceHosts: []string{"docs.example.invalid"},
    })
}
```

```yaml
providers:
  - id: example
    enabled: false
    api_key_env: EXAMPLE_API_KEY
    no_paid_overflow: false
    group: example
    limits: {rpm: 0, rpd: 0, tpm: 0}
    models: []
```

1. 공식 HTTPS API 엔드포인트와 문서 호스트를 코드 검토로 고정한다. YAML에서 URL을 받지 않는다. 공통 전송은 리디렉션을 따르지 않는다.
2. 공급자가 별도 모델 제약, 출력 한도 필드 또는 무료 강제 옵션을 요구하면 `modelBase`, `maxTokens`, `freeFields`를 지정한다. `registry.go`의 OpenRouter 예시는 `:free` 접미사와 0 가격 상한을 모두 강제한다.
3. 공식 문서와 실제 계정 정책으로 무료 모델·한도·데이터 이용·유료 초과 차단을 확인할 때까지 비활성 상태를 유지한다. 확인 후 `config.example.yaml` 양식대로 별도 YAML에 기록한다. 소스 등록 자체로 지급 비용이나 무료 근거가 검증되는 것은 아니다.
4. 모의 전송으로 고정 목적지, 무료 제약, 취소, JSON/SSE, 429, 기능 미지원 요청을 검증한다. 공식 단위가 확인된 한도 헤더만 해석한다(예: Groq의 RPD/TPM). 헤더는 설정 한도를 올리지 않는다. 설정 한도보다 남은 양이 작거나 값이 모순되면 공유 그룹을 SQLite 쿨다운으로 잠근다. 리셋을 확인할 수 없으면 최소 1분(TPM) 또는 24시간(RPD) 대기한다. 공급자 상한 자체가 낮아지면 설정 한도도 재검토한다.

## 오프라인 재검증

```sh
go run ./internal/catalog/cmd/revalidate -config config.yaml
```

보고서는 키나 근거 URL을 출력하지 않고 근거를 가져오지 않는다. `renew_within_seven_days`는 만료 전 갱신, `renew_expired_evidence`는 공식 문서 재확인 후 날짜 갱신, `correct_future_date`는 확인 날짜 정정, `review_official_docs`는 올바른 근거와 날짜 등록이 필요하다는 뜻이다. `disabled` 항목은 확인 전 상태로 건너뛴다.

## 선택 기능

`para_capabilities`는 `/v1/models`의 확장 필드다. `free/auto`에서는 기능별 지원 모델이 하나라도 있으면 해당 플래그가 표시된다. JSON 모드는 `response_format: {"type":"json_object"}`이며, `json_schema`와 도구·JSON 모드 동시 요청은 지원하지 않는다. 함수 도구 정의(`name`, `description`, 객체 `parameters`), `tool_choice`, 도구 호출과 결과 메시지를 전달할 수 있다. `strict`, `parallel_tool_calls` 및 내장 도구는 지원하지 않는다. 서버는 도구를 실행하지 않는다. 스트리밍은 기능별로 따로 확인하고 활성화하며, JSON 스트림은 업스트림에서 생성한 조각을 그대로 전달한다.
