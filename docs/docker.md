# Docker에서 PARA 실행하기

Docker Engine이 필요하다. Compose 플러그인이 없으면 아래 Docker CLI 명령으로 같은 설정을 실행할 수 있다.

## 설정 준비

저장소 루트에서 실행한다. 기존 `config.yaml`이 있으면 다음 명령은 덮어쓰지 않는다.

```sh
if [ ! -e config.yaml ]; then
  sed -e 's|^  listen: .*|  listen: 0.0.0.0:8080|' \
      -e 's|^  db_path: .*|  db_path: /var/lib/para/para.db|' \
      config.example.yaml > config.yaml
fi
```

기존 설정이나 별도 파일을 쓰는 경우에도 `server.listen`은 `0.0.0.0:8080`, `server.db_path`는 `/var/lib/para/para.db`, `server.api_key_env`는 `PARA_API_KEY`로 설정한다. 컨테이너의 UID/GID `10001:10001`에 파일 읽기 권한이 필요하다. `PARA_CONFIG_FILE`을 지정하면 Compose와 아래 CLI 명령에서 다른 설정 파일을 사용할 수 있다. 절대 경로를 권장한다.

- `PARA_API_KEY`: 필수 API 키. 유효한 키가 없으면 서버가 시작하지 않는다.
- `PARA_ADMIN_KEY`: `/metrics`의 Basic 인증에만 사용하는 선택 키. API 키와 다른 값을 사용한다. 설정하지 않으면 `/metrics`만 비활성화된다.
- `GROQ_API_KEY`, `OPENROUTER_API_KEY`, `GEMINI_API_KEY`: 사용할 공급자의 키만 선택적으로 전달한다. 예시 설정은 모든 공급자가 비활성화된 상태이며, 공식 무료 조건과 유료 전환 차단을 확인한 공급자만 설정에서 활성화한다.

배포 셸에 필요한 키를 환경변수로 내보낸다. Bash에서는 다음처럼 입력을 숨길 수 있다.

```bash
read -rsp 'PARA API 키: ' PARA_API_KEY; printf '\n'
read -rsp 'PARA 관리 키 (생략 가능): ' PARA_ADMIN_KEY; printf '\n'
export PARA_API_KEY PARA_ADMIN_KEY
```

키를 YAML, 명령 인자, 이미지 또는 빌드 인자로 전달하지 않는다. Docker 접근 권한이 있는 사용자는 컨테이너 환경을 조회할 수 있으므로 Docker 접근 권한을 제한한다. 배포 결과를 공유할 때 컨테이너 환경이나 `docker compose config`의 전체 출력을 첨부하지 않는다.

## Compose로 실행

Compose는 기본적으로 Docker 호스트의 `127.0.0.1:8080`에만 게시한다. LAN에서 `http://192.168.0.33:8180/admin/`으로 접속하려면 저장소 루트의 `.env`에 아래 값을 추가한다. `.env`가 없다면 [`.env.example`](../.env.example)을 복사해 시작할 수 있다. `PARA_BIND_HOST`는 Docker 호스트에 실제로 할당된 LAN IP여야 한다.

```dotenv
PARA_BIND_HOST=192.168.0.33
PARA_PORT=8180
```

이 값은 PARA의 호스트 게시 주소만 바꾼다. 컨테이너 내부 리스너와 공식 Codex 콜백 주소는 그대로다. 해당 주소에 접근할 수 있는 사람은 별도 로그인 없이 관리 설정을 변경할 수 있으므로 신뢰하는 네트워크에만 게시한다.

```sh
docker compose config --quiet
docker compose up -d --build
docker compose ps
docker compose logs --tail=50 para
```

## Docker CLI로 실행 (Compose 없이)

아래 명령의 포트 설정은 셸 변수 `PARA_BIND_HOST`와 `PARA_PORT`를 사용한다. Docker CLI는 Compose의 `.env`를 자동으로 읽지 않으므로 LAN에서 사용하려면 두 변수를 배포 셸에서도 설정한다.

```sh
docker build -t para:local .
docker volume create para_data
docker run -d --name para --restart unless-stopped --stop-timeout 80 \
  --read-only --tmpfs /tmp:rw,noexec,nosuid,nodev,mode=1777 \
  --cap-drop ALL --security-opt no-new-privileges:true \
  -p "${PARA_BIND_HOST:-127.0.0.1}:${PARA_PORT:-8080}:8080" \
  --mount "type=bind,source=${PARA_CONFIG_FILE:-$PWD/config.yaml},target=/etc/para/config.yaml,readonly" \
  --mount type=volume,source=para_data,target=/var/lib/para \
  -e PARA_API_KEY -e PARA_ADMIN_KEY \
  -e GROQ_API_KEY -e OPENROUTER_API_KEY -e GEMINI_API_KEY \
  para:local
```

Buildx가 없는 환경에서 Docker가 기존 빌더를 지원하면 `DOCKER_BUILDKIT=0 docker build --target runtime -t para:local .`로 기본 이미지를 빌드할 수 있다. 두 실행 방법은 같은 기본 포트와 볼륨을 쓰므로 한 가지 방법만 사용한다.

## 대시보드에서 Codex 로그인 사용

기본 이미지에는 Codex가 없다. 대시보드 로그인이 필요하면 `codex-login` 대상을 빌드한다. 이 대상은 공식 Codex CLI `0.179.0`의 Linux musl 바이너리(`amd64` 또는 `arm64`)를 SHA-256으로 확인해 설치한다.

```sh
docker build --target codex-login -t para:codex-login-0.179.0 .
```

기존 빌더에서는 위 명령에도 `DOCKER_BUILDKIT=0`을 붙인다. Docker CLI 실행 예제에서 이미지 태그를 `para:codex-login-0.179.0`으로 바꾼다. 이미 배포된 경우 기존 설정 파일과 환경변수, `/var/lib/para` 볼륨을 그대로 연결한다. 이미지는 `PARA_CODEX_EXECUTABLE=/usr/local/bin/codex`를 기본 설정한다. 기본 DB 경로를 사용하면 PARA가 `/var/lib/para/para.db.codex-state/para-codex-login`을 전용 `CODEX_HOME`으로 만들고 같은 볼륨에 상태를 보존한다. 별도의 `CODEX_HOME` 설정이나 개인 Codex 홈 마운트는 필요 없다.

LAN이나 Docker에서 관리 화면을 열었다면 **기기 코드 로그인 시작**을 누른다. 새 탭에서 인증 주소를 열어 일회성 코드를 입력하고, 승인이 끝나면 관리 화면의 **로그인 상태 새로고침**을 누른다. 워크스페이스에서 기기 코드 로그인을 허용해야 할 수 있다. 인증 주소와 코드는 시작 직후에만 표시된다. 그 화면을 닫았거나 로그인이 멈춰 `pending` 상태라면 `/admin/` 또는 `/admin/codex-login/status`에서 **로그인 취소**를 누르고 기기 코드 로그인을 다시 시작한다.

**로컬 브라우저 로그인**은 브라우저가 Codex 런타임의 공식 루프백 콜백에 접근할 수 있을 때만 사용한다. Docker에서는 콜백이 컨테이너 내부에서 대기한다. PARA의 LAN 주소나 `.env`에 설정한 포트를 콜백 주소로 사용할 수 없다.

대시보드 로그인 세션은 공식 앱 서버 전용이다. `/codex` 패스스루는 별도 기능이며, 사용할 수 있는 환경에서도 호출자 자신의 ChatGPT Bearer와 PARA 키가 필요하다. `/v1`의 인증과 공급자 키도 그대로 유지된다.

## 상태 확인 및 중지

```sh
curl -fsS http://127.0.0.1:8080/healthz
```

이미지의 상태 검사는 컨테이너 안에서 `/healthz`에 요청한다. 호스트에서 상태를 조회하거나 관리 화면(`/admin/`)을 열 때는 실제 게시 주소와 포트를 사용한다. LAN 예시의 상태 확인 URL은 `http://192.168.0.33:8180/healthz`다. 상태 확인 요청에는 공급자 키가 필요하지 않다. 관리 화면에서 `free/auto` 전략과 공급자 키를 설정하고 API 호출 키를 발급·폐기할 수 있다. 발급값은 한 번만 표시된다. 관리 화면에 접근할 수 있는 모든 사용자가 이 설정과 공유 Codex 로그인 상태를 변경할 수 있다.

중지하려면 Compose는 `docker compose down`, CLI는 `docker stop para`를 실행한다. CLI로 컨테이너를 교체할 때는 중지 후 `docker rm para`를 실행하고 다시 `docker run` 한다. `/var/lib/para` 볼륨에는 기존 할당량 DB(`para.db`)와 발급 키·라우팅 전략 DB(`para.db.operator.db`)가 남는다. 최초 연결 시 Docker가 이미지에서 디렉터리의 소유권을 복사한다. 기존 볼륨을 재사용할 때도 UID `10001`이 쓸 수 있어야 한다. 상태를 보존하려면 `docker compose down -v`로 볼륨을 제거하지 않는다.
