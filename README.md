# PARA

PARA는 Groq, OpenRouter, Gemini의 검증된 무료 텍스트 모델을 하나의 OpenAI 호환 API로 제공하는 Go 게이트웨이다.

## 실행

Go 1.25 이상에서 빌드한다. 예제 설정은 모든 공급자를 비활성화한 상태다.

```sh
cp config.example.yaml config.yaml
read -rs PARA_API_KEY
read -rs PARA_ADMIN_KEY # 메트릭 인증용 (선택 사항)
export PARA_API_KEY PARA_ADMIN_KEY
CGO_ENABLED=0 go build -o bin/para ./cmd/para
./bin/para -config config.yaml
```

기본 주소는 `http://127.0.0.1:8080/v1`이다. OpenAI SDK에서 이 주소를 `base_url`(Python) 또는 `baseURL`(JavaScript)로, 관리 화면에서 발급한 호출 키 또는 기존 라우터 키를 `api_key` 또는 `apiKey`로 설정한다. 모델 목록과 채팅 모두 `Authorization: Bearer` 인증을 요구한다. 기존 라우터 키(예제의 `PARA_API_KEY`)는 서버 시작에도 필요하다.

컨테이너 실행은 [Docker 배포 가이드](docs/docker.md)를 따른다. Compose는 기본적으로 호스트의 `127.0.0.1:8080`만 열고 SQLite 파일을 이름 있는 볼륨에 보존한다.

Codex CLI를 ChatGPT 로그인으로 연결하려면 [로컬 Codex 게이트웨이 설정](docs/codex.md)을 참고한다.

## 운영 상태와 관리 화면

- `GET /healthz`는 인증 없이 `ok`를 반환하는 프로세스 생존 확인이다. 공급자의 가용성이나 무료 조건은 확인하지 않는다. Docker의 상태 검사도 이 경로를 사용한다.
- 브라우저에서 `http://127.0.0.1:8080/admin/`을 연다. 관리 화면에는 로그인이 없으며 해당 주소에 접근하는 사람은 설정과 키를 변경할 수 있다. 공급자·모델 상태와 할당량을 확인하고, `free/auto` 전략과 Codex 활성화 여부를 변경하거나 API 호출 키를 발급·폐기할 수 있다. [HOJ 설정](docs/providers.md)도 편집할 수 있으며 서버를 재시작하면 적용된다. Groq/OpenRouter/Gemini/HOJ API 키도 저장·교체·삭제·환경 초기화할 수 있다. 키 변경은 재시작 후 적용된다. [저장 및 삭제 의미](internal/admin/README.md)를 확인한다.
- 발급된 호출 키는 발급 직후 한 번만 볼 수 있다. 관리 화면에는 이름, 공개 ID, 발급 시각만 표시된다. 호출 키와 전략 변경은 `server.db_path`에 `.operator.db`를 붙인 별도 SQLite 파일에 저장되며 재시작 후에도 유지된다. 전략 변경은 `free/auto`에만 적용되며 YAML 기본값보다 우선한다.
- `GET /metrics`는 별도의 `PARA_ADMIN_KEY` Basic 인증을 쓰는 Prometheus 텍스트 엔드포인트다. 모델·공급자 수와 인증된 채팅 요청·성공·실패·업스트림 시도 누계를 제공한다. 누계와 서킷 상태는 프로세스 재시작 시 초기화되며, SQLite 사용량과 쿨다운은 유지된다.
- `PARA_ADMIN_KEY`가 비어 있으면 메트릭만 비활성화된다. 관리 화면은 LAN HTTP에서도 로그인 없이 사용할 수 있다. API 호출에는 여전히 Bearer 키가 필요하다. `-local-admin`은 기존 로컬 메트릭 호환용이며 관리 화면에 필요하지 않다.

### 관리 포트 분리 (선택)

기존 YAML v1의 `server` 항목에 `admin_listen`을 추가하면 관리 포트가 분리된다.

```yaml
server:
  listen: 0.0.0.0:8080
  admin_listen: 127.0.0.1:8081
  db_path: para.db
  api_key_env: PARA_API_KEY
```

- 관리 포트에서만 `/admin/`, 관리 API, `/metrics`, `POST /admin/routes/preview`를 사용할 수 있다. 미리보기는 PARA 호출 키를 `Authorization: Bearer`로 요구하며, 관리 폼의 같은 출처 검사와 메트릭 인증은 유지된다.
- 추론 포트에는 `/v1`, `/healthz`와 기존 조건을 충족할 때만 `/codex/`가 남는다. Codex 전달은 계속 `server.listen`에 루프백 IP를 명시한 경우에만 가능하다. 관리 포트에는 추론과 Codex 전달이 없다.
- `admin_listen`은 루프백 IP와 포트만 허용한다(IPv6 예: `"[::1]:8081"`). 빈 값, 호스트명, 루프백이 아닌 주소, 두 포트 중 하나의 바인딩 실패는 시작 오류다. 항목을 생략하면 기존 단일 포트 동작을 유지한다.
- 관리 화면은 로그인 없이 로컬 운영자가 사용한다. 브라우저에서 `http://127.0.0.1:8081/admin/`을 열고, 관리 포트를 공개 프록시로 노출하지 않는다. 이 설정은 유료 라우팅을 활성화하지 않는다.

## 무료 모델 등록

1. 공급자의 공식 문서에서 모델의 텍스트 채팅 지원, 무료 한도, 리셋 시각, 데이터 처리 조건을 확인한다. 공급자 계정에서 유료 전환이 차단된 것을 직접 확인한 뒤에만 `enabled`와 `no_paid_overflow`를 켠다. PARA는 계정의 결제 상태를 조회할 수 없다.
2. 모델의 `free_verified`, 근거 URL `evidence`, UTC 확인일 `verified_at`, `data_use`를 기록한다. 확인일 포함 30일 동안 라우팅에 사용할 수 있다. `unknown`과 `may_train` 모델에는 명시적인 `allow_data_use`가 필요하다. OpenRouter는 `:free` 모델만 요청하고 입력·출력 가격 상한을 0으로 지정한다. [Groq](https://console.groq.com/docs/api-reference) · [OpenRouter](https://openrouter.ai/blog/tutorials/how-to-get-the-lowest-cost-llm-inference-on-openrouter/) · [Gemini](https://aistudio.google.com/docs/openai)
3. 같은 할당량을 소비하는 공급자·모델에 동일한 `group`과 충분한 여유를 둔 양수 `rpm`, `rpd`, `tpm`을 설정한다. 공급자 키는 설정이 참조하는 환경변수에 주입한다.

`go run ./internal/catalog/cmd/revalidate -config config.yaml`은 YAML에 기록된 근거 만료일과 카탈로그 상태를 JSON으로 출력한다. SQLite에 저장한 HOJ 설정의 적용 상태는 관리 화면에서 확인한다. `renew_within_seven_days`는 근거를 다시 확인할 시점이다. 명령은 라우터 키를 요구하지 않고, 근거 URL이나 공급자에 접속하지 않는다. 실제 무료 조건은 운영자가 공식 문서에서 확인한다. 새 공급자는 [어댑터 추가 가이드](internal/provider/ADAPTERS.md)를 참고한다.

## API와 한도

- `GET /v1/models`는 등록된 호출 가능 모델과 `para_capabilities`를 나열한다. `POST /v1/chat/completions`의 `free/auto`는 `routing.strategy`에 따라 기본 선언 순서(`ordered`), 관측 성공률 후 지연(`adaptive`), 관측 지연(`fastest`), 또는 모델별 가중치 추첨(`weighted`)을 적용한다. `groq/<모델 ID>` 같은 고정 ID는 해당 모델에만 요청한다. 소진된 후보만 있으면 429, 사용 가능한 경로가 없으면 503이다. 업스트림 401/403을 받은 키는 프로세스를 재시작할 때까지 비활성화한다. 연속된 일시 장애는 공급자 서킷을 열며, 대기 시간 후 한 요청에 한해 복구를 확인한다.
- [설정 예시](config.example.yaml)처럼 선택 항목 `logical_models`와 `routes`를 추가할 수 있다. 기존 YAML v1 설정은 그대로 사용할 수 있다.
  - `logical_models[].id`는 영숫자로 시작하고 영숫자, `_`, `.`, `-`만 사용하는 공개 ID다. `deployments`는 `provider/model` 전체 ID의 비어 있지 않은 목록이다. 목록에 추가하는 것은 원본 모델·버전과 제공 변형을 검토하고 같은 논리 모델로 승인한다는 의미다. 배포는 한 논리 모델에만 속할 수 있으며, 논리 ID 요청은 그 목록의 선언 순서대로만 폴백한다.
  - `routes[].id`는 `para/custom/<이름>`이다. 이름에는 논리 ID와 같은 규칙을 적용한다. `candidates`에 `model:<논리 ID>` 또는 `deployment:<고정 ID>`를 나열하고 `allowed_cost_types: [free]`를 명시한다. `strategy`는 `ordered`(기본값) 또는 `weighted`다. 확장 순서와 동점은 선언 순서를 따르고, 가중치는 각 배포의 기존 `weight`를 사용한다. 빈 목록, 없는 배포(비활성 공급자 포함), 중복(확장 후 포함), 다른 그룹/`free/auto` 참조는 설정 오류다.
  - 별칭은 기존 호출 키로 요청할 수 있으며, 실제 호출에는 기존 무료 검증·데이터 동의·공급자 키 조건이 모두 적용된다. `free/auto`의 후보 집합 및 전략은 별칭 설정에 영향받지 않는다. `paid`, `subscription`, `local`은 아직 허용하지 않는다. 성공 시 `X-Para-Route`는 실제 배포 ID를 반환한다.
  - 배포별 `context_tokens`는 선택적인 **전체 컨텍스트** 상한이다(정수, 누락 또는 `0`은 미설정). 게이트웨이는 UTF-8 바이트 기준 입력·도구 등과 채팅 템플릿 여유분, 요청한 최대 출력(생략 시 512)을 합산해 보수적으로 추정한다. 요청 기능과 크기를 모두 충족하는 배포만 선택하고, 입력이나 요청 출력 상한을 줄이지 않는다. 요청에 맞는 배포가 없으면 `unsupported_capability`를 반환할 수 있다.
- 텍스트 메시지의 역할은 `system`, `user`, `assistant`다. 문자열과 `text` 콘텐츠 배열을 지원하며, 배열의 텍스트는 순서대로 이어 붙인다. `stream`, `stream_options.include_usage`, `n=1`, `temperature`, `top_p`, 그리고 `max_tokens` 또는 `max_completion_tokens` 중 하나를 지원한다. 기본 출력 상한은 512토큰이며 설정 범위는 1~4096이다. 본문 한도는 1 MiB다.
- 함수 도구 호출과 JSON 모드(`response_format.type: json_object`)는 모델의 `capabilities`에 공식 근거와 함께 등록한 기능만 허용한다. 스트리밍은 기능별로 별도 검증이 필요하다. 자동 경로와 별칭의 기능 표시는 배포별 기능의 합집합이며, 한 요청에 필요한 기능은 단일 배포에서 모두 충족해야 한다. 도구와 JSON 모드의 동시 사용, 이미지, 음성, JSON 스키마 모드는 지원하지 않는다.
- 실제 선택된 공개 모델 ID는 일반 응답과 SSE의 `X-Para-Route` 헤더에서 확인할 수 있다. SSE는 `data: [DONE]`으로 완료된다. 전송 도중 끊기면 `event: error`로 끝나고 경로는 바뀌지 않는다.
- 라우팅은 최대 60초, 공급자 호출은 최대 25초다. 총 세 번까지 호출하며 일시 오류에는 같은 모델을 최대 한 번 재시도한다. `Retry-After`를 공유 그룹에 적용한다. 헤더가 없는 429에는 30초를 적용한다.
- RPM과 TPM은 예약 시각 기준 최근 60초, RPD는 UTC 자정부터 계산한다. SQLite가 예약, 사용량, 쿨다운을 재시작 후 복원한다. 요청마다 입력 크기와 최대 출력 토큰으로 예약한 뒤 공급자의 총 사용량으로 정산한다. 사용량이 없으면 예약분을 유지한다. 로컬 한도는 공급자 토크나이저나 외부 클라이언트 사용량과 차이가 날 수 있다. 해석 가능한 공급자 한도 헤더는 필요한 경우 공유 그룹을 보수적으로 일시 중지하는 데만 사용하며, 설정 한도를 늘리지 않는다.
- 로그에는 설정에서 검증한 경로, 시도 결과, 지연, 토큰 수를 기록한다. 키, 프롬프트, 응답, 공급자 오류 본문은 저장하지 않는다.

## 검증

```sh
go test -count=1 ./...
go vet ./...
go build ./...
```

공식 SDK 테스트는 루프백의 모의 공급자를 사용한다. Python 또는 JavaScript 환경 하나만 지정해도 실행된다.

```sh
sdk_dir=$(mktemp -d)
python3 -m venv "$sdk_dir/python"
"$sdk_dir/python/bin/python" -m pip install openai==3.73.0
npm install --prefix "$sdk_dir/node" --no-audit --no-fund openai@6.49.0
PARA_SDK_PYTHON="$sdk_dir/python/bin/python" PARA_SDK_NODE_DIR="$sdk_dir/node" \
  go test -count=1 -v ./internal/gateway -run '^TestOfficialSDK$'
```

수동 확인은 먼저 예제 설정 그대로 `/v1/models`의 빈 목록을 확인한다. 실제 공급자 호출을 승인받고 무료 조건을 확인한 경우에만 공급자를 활성화한 뒤 같은 목록과 일반·SSE 응답을 확인한다.

```sh
curl -i -H "Authorization: Bearer $PARA_API_KEY" http://127.0.0.1:8080/v1/models
curl -iN -H "Authorization: Bearer $PARA_API_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"free/auto","messages":[{"role":"user","content":"안녕"}],"max_tokens":32,"stream":true}' \
  http://127.0.0.1:8080/v1/chat/completions
```

일반 응답은 같은 요청에서 `"stream":false`로 확인한다.
