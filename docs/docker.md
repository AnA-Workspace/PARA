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
- `PARA_ADMIN_KEY`: 관리 화면과 메트릭의 Basic 인증에 사용하는 키. API 키와 다른 값을 사용한다. 설정하지 않으면 관리 화면과 메트릭이 비활성화된다. 호스트의 게시 주소가 루프백이어도 컨테이너 안에서는 `0.0.0.0`에 바인드하므로 `-local-admin`은 사용할 수 없다.
- `GROQ_API_KEY`, `OPENROUTER_API_KEY`, `GEMINI_API_KEY`: 사용할 공급자의 키만 선택적으로 전달한다. 예시 설정은 모든 공급자가 비활성화된 상태이며, 공식 무료 조건과 유료 전환 차단을 확인한 공급자만 설정에서 활성화한다.

배포 셸에 필요한 키를 환경변수로 내보낸다. Bash에서는 다음처럼 입력을 숨길 수 있다.

```bash
read -rsp 'PARA API 키: ' PARA_API_KEY; printf '\n'
read -rsp 'PARA 관리 키 (생략 가능): ' PARA_ADMIN_KEY; printf '\n'
export PARA_API_KEY PARA_ADMIN_KEY
```

키를 YAML, 명령 인자, 이미지 또는 빌드 인자로 전달하지 않는다. Docker 접근 권한이 있는 사용자는 컨테이너 환경을 조회할 수 있으므로 Docker 접근 권한을 제한한다. 배포 결과를 공유할 때 컨테이너 환경이나 `docker compose config`의 전체 출력을 첨부하지 않는다.

## Compose로 실행

```sh
docker compose config --quiet
docker compose up -d --build
docker compose ps
docker compose logs --tail=50 para
```

## Docker CLI로 실행 (Compose 없이)

```sh
docker build -t para:local .
docker volume create para_data
docker run -d --name para --restart unless-stopped --stop-timeout 80 \
  --read-only --tmpfs /tmp:rw,noexec,nosuid,nodev,mode=1777 \
  --cap-drop ALL --security-opt no-new-privileges:true \
  -p "127.0.0.1:${PARA_PORT:-8080}:8080" \
  --mount "type=bind,source=${PARA_CONFIG_FILE:-$PWD/config.yaml},target=/etc/para/config.yaml,readonly" \
  --mount type=volume,source=para_data,target=/var/lib/para \
  -e PARA_API_KEY -e PARA_ADMIN_KEY \
  -e GROQ_API_KEY -e OPENROUTER_API_KEY -e GEMINI_API_KEY \
  para:local
```

Buildx가 없는 환경에서 Docker가 기존 빌더를 지원하면 `DOCKER_BUILDKIT=0 docker build -t para:local .`로 빌드할 수 있다. 두 실행 방법은 같은 기본 포트와 볼륨을 쓰므로 한 가지 방법만 사용한다.

## 상태 확인 및 중지

```sh
curl -fsS "http://127.0.0.1:${PARA_PORT:-8080}/healthz"
```

이미지의 상태 검사는 컨테이너 안에서 `/healthz`에 요청한다. `PARA_PORT`는 호스트 포트만 변경한다. 상태 확인 요청에는 공급자 키가 필요하지 않다. 관리 키를 설정했다면 브라우저에서 `http://127.0.0.1:8080/admin/`을 열어 사용자 이름 `admin`과 별도 관리 키로 로그인한다. 포트를 변경했다면 변경한 포트를 사용한다. 관리 화면에서 `free/auto` 전략을 선택하고 API 호출 키를 발급·폐기할 수 있다. 발급값은 한 번만 표시된다.

중지하려면 Compose는 `docker compose down`, CLI는 `docker stop para`를 실행한다. CLI로 컨테이너를 교체할 때는 중지 후 `docker rm para`를 실행하고 다시 `docker run` 한다. `/var/lib/para` 볼륨에는 기존 할당량 DB(`para.db`)와 발급 키·라우팅 전략 DB(`para.db.operator.db`)가 남는다. 최초 연결 시 Docker가 이미지에서 디렉터리의 소유권을 복사한다. 기존 볼륨을 재사용할 때도 UID `10001`이 쓸 수 있어야 한다. 상태를 보존하려면 `docker compose down -v`로 볼륨을 제거하지 않는다.
