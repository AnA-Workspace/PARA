# 릴리스 빌드와 검증

## 릴리스 담당자

GitHub Actions에서 `Signed release build`(`release.yml`)를 승인된 기존 버전 태그에 대해 수동 실행한다. 예: `gh workflow run release.yml --ref v0.4.0`. 워크플로 파일은 기본 브랜치와 선택한 태그에 있어야 한다. 브랜치에서는 빌드하지 않으며 태그를 푸시해도 자동 실행되지 않는다. 이미 배포한 태그는 다른 커밋으로 옮기지 않는다.

테스트 통과 후 Linux와 macOS의 `amd64`, `arm64` 바이너리를 빌드한다. 서명 작업은 GitHub Actions OIDC로 `SHA256SUMS`에 Cosign 서명을 만들고, 워크플로 경로와 태그가 일치하는지 검증한다. 성공한 실행에서 `para-<태그>` 아티팩트를 사용한다. `unsigned-<태그>`는 내부 전달용이다. 워크플로는 GitHub Release를 게시하지 않는다.

같은 태그의 깨끗한 소스에서 Go `1.26.12`와 GNU `sha256sum`을 사용하면 로컬에서 동일한 바이너리와 체크섬을 재현할 수 있다.

```sh
bash scripts/build-release.sh v0.4.0 release-local
(cd release-local && sha256sum --check --strict SHA256SUMS)
```

`release-local`은 아직 존재하지 않아야 한다. Sigstore 번들의 인증서와 서명 시각은 실행마다 달라진다.

## 새 환경에 설치

1. 신뢰하는 릴리스 태그의 성공한 Actions 실행에서 `para-<태그>`를 내려받아 빈 디렉터리에 푼다. 별도로 설치한 [Cosign 3](https://docs.sigstore.dev/cosign/system_config/installation/)이 필요하다. 아래 태그는 예시이므로, 받은 파일명이 아니라 설치하려던 릴리스 태그로 바꾼다.

   ```sh
   tag=v0.4.0
   cosign verify-blob --bundle SHA256SUMS.sigstore.json \
     --certificate-identity "https://github.com/AnA-Workspace/PARA/.github/workflows/release.yml@refs/tags/$tag" \
     --certificate-oidc-issuer https://token.actions.githubusercontent.com \
     SHA256SUMS &&
   shasum -a 256 -c SHA256SUMS
   ```

   GNU/Linux에서는 마지막 줄 대신 `sha256sum --check --strict SHA256SUMS`를 사용할 수 있다. 서명 또는 체크섬 검증이 실패하면 설치하지 않는다.

2. 운영체제와 CPU에 맞는 바이너리를 고른다. 아래는 Bash에서 실행하는 Linux x86-64 예시다. macOS는 `darwin`, Apple Silicon 및 Linux AArch64는 `arm64`를 사용한다. `PARA API key`에는 본인이 정한 호출용 키를 입력한다.

   ```sh
   install -m 0755 "para-$tag-linux-amd64" ./para
   cp config.example.yaml config.yaml
   read -rs -p 'PARA API key: ' PARA_API_KEY; printf '\n'
   export PARA_API_KEY
   ./para -config config.yaml
   ```

3. 다른 터미널에서 `curl --fail http://127.0.0.1:8080/healthz`가 `ok`를 반환하는지 확인한다. 예제 설정은 공급자를 비활성화하므로 이 확인에 공급자 키나 외부 호출은 필요하지 않다.
