# Codex CLI에서 ChatGPT 로그인으로 PARA 사용

PARA의 로컬 Codex 게이트웨이는 Codex CLI가 보낸 ChatGPT 로그인 자격 증명을 OpenAI의 `https://chatgpt.com/backend-api/codex`에 전달한다. 로그인과 토큰 관리는 Codex CLI가 담당한다. 요청에는 로그인한 ChatGPT 플랜의 사용 한도와 워크스페이스 정책이 적용된다. 이 경로는 PARA의 무료 모델 라우팅과 별도로 동작한다. [OpenAI의 ChatGPT 로그인 게이트웨이 안내](https://learn.chatgpt.com/docs/enterprise/connect-to-a-gateway#sign-in-with-chatgpt-through-a-gateway)

## PARA 실행

Codex CLI와 같은 컴퓨터에서 PARA를 직접 실행한다. 사용할 로컬 설정 파일의 기존 `server` 항목에 `listen: 127.0.0.1:8080`을 명시한다. IPv6에서는 `listen: '[::1]:8080'`을 사용할 수 있다. 로컬 리스너를 프록시, 터널 또는 포트 전달로 외부에 노출하지 않는다.

```sh
./bin/para -config config.yaml
```

Codex 라우팅은 `server.listen`에 루프백 IP와 포트를 명시한 경우에만 기본 활성화된다. 주소를 생략하거나 루프백 밖에서 리슨하면 서버는 실행되지만 `/codex` 경로는 열리지 않는다. `/admin/`의 Codex 섹션에서 실제 동작 상태, 비활성화 이유 및 현재 주소에 맞는 TOML 예제를 확인할 수 있다. 관리 화면에서 저장한 활성화 설정은 즉시 적용되고 재시작 후에도 유지된다. `-codex-gateway=false`는 저장 설정에 우선한다.

## Codex CLI 설정

관리 화면에서 발급한 PARA 호출 키 또는 기존 라우터 키를 Codex CLI를 실행하는 프로세스의 `CODEX_PARA_KEY`에 설정한다. `PARA_ADMIN_KEY`는 사용할 수 없다. 셸로 직접 실행한다면 다음 명령이 키를 화면에 표시하지 않고 읽는다.

```sh
read -rs CODEX_PARA_KEY
export CODEX_PARA_KEY
```

Codex CLI의 `config.toml`에 아래 설정을 병합한다. `model`에는 로그인할 워크스페이스에서 사용 가능하고 설치한 Codex 버전에 모델 정보가 포함된 모델 ID를 지정한다. 별도 모델 정보가 필요한 경우 공식 문서의 `model_catalog_json` 설정을 참고한다. `model`, `model_provider`, `web_search`는 TOML의 최상위 항목이다. [OpenAI의 모델 카탈로그 설정](https://learn.chatgpt.com/docs/enterprise/connect-to-a-gateway#configure-your-model-catalog)

```toml
model = "<지원되는 모델 ID>"
model_provider = "para-codex"
web_search = "disabled"

[model_providers.para-codex]
name = "PARA Codex"
base_url = "http://127.0.0.1:8080/codex"
wire_api = "responses"
requires_openai_auth = true
supports_websockets = false
env_http_headers = { "X-PARA-Key" = "CODEX_PARA_KEY" }
```

Codex CLI에서 ChatGPT 계정으로 로그인한다. 이 공급자 설정에서 `env_key`, `experimental_bearer_token`, `auth`를 비워 두고 Codex CLI가 `Authorization`에 ChatGPT Bearer를 넣도록 한다. PARA 키는 별도 `X-PARA-Key` 헤더에 담긴다. [OpenAI의 커스텀 인증 헤더 설정](https://learn.chatgpt.com/docs/enterprise/connect-to-a-gateway#use-a-custom-authentication-header) · [Codex 설정 레퍼런스](https://learn.chatgpt.com/docs/config-file/config-reference)

## 지원 범위

- `GET /codex/models`는 Codex 모델 카탈로그와 `client_version`을 전달한다. `POST /codex/responses`는 도구 호출과 결과를 포함한 HTTP 요청 본문을 전달하고 SSE 이벤트를 도착하는 대로 전송한다. 두 경로 모두 PARA 키와 ChatGPT Bearer가 필요하다.
- PARA는 POST 본문을 최대 8 MiB까지 받고 요청에 최대 5분을 허용한다. 업스트림 응답 헤더 대기 한도는 1분이다. 업스트림이 리디렉션을 반환하면 상태와 본문을 전달하며 `Location` 헤더는 제거한다.
- 이 초기 구현의 검증 범위는 모의 업스트림을 사용한 모델 목록과 HTTP Responses 및 SSE다. 실제 Codex CLI 버전과 워크스페이스 조합은 별도 확인이 필요하다. 지원 범위는 위 두 경로에 한정되며, 웹소켓과 음성 등 별도 경로를 사용하는 기능은 제외된다. [OpenAI의 게이트웨이 연결 범위](https://learn.chatgpt.com/docs/enterprise/connect-to-a-gateway#add-routing-headers-optional)
