# P0 호환성·성능 기준선

기준 소스: `7a73506`. 운영 코드·DB 스키마 변경 없이 로컬 모의 공급자와 합성 SQLite 데이터로 검증했다.

## 호환성 계약

| 계약 | 회귀 테스트 |
| --- | --- |
| 버전 없는 YAML과 `version: 1`의 동등성, 잘못된 버전·미등록 필드·유료 오버플로·무료 근거 누락 거부 | `internal/catalog`: `TestConfigVersion`, `TestRejected`, `TestRoutes`, `TestOfflineReviewAndCapabilityExpiry` |
| 고정 ID는 다른 모델로 폴백하지 않음. `free/auto`는 결제가 필요한 응답 뒤 검증된 무료 경로로만 이동. 미동의·키 누락·만료된 저장 후보로 전송하지 않음 | `internal/gateway`: `TestPinnedFailureAndAutoFreeEligibility` (추가), `TestChatPinnedPayloadAndUsage` (OpenRouter의 가격 상한 0 및 `:free` 전달 포함); `cmd/para`: `TestHOJDashboardRestart` (만료 경로의 목록·고정 ID·자동 라우팅 검증 추가) |
| 인증된 `/v1`, 관리 키 철회 후 전송 차단, JSON 본문·라우트 헤더·사용량, 도구 및 JSON 모드의 스트리밍 동시 요건 | `internal/gateway`: `TestAuthModelsAndValidation`, `TestManagedKeysAndLiveStrategy` (전송 횟수 검증 추가), `TestChatPinnedPayloadAndUsage`, `TestCapabilityContracts`, `TestCapabilityRequiresStreamAttestation` |
| 정상 SSE의 `[DONE]`, 첫 이벤트 전 실패 시 폴백, 커밋 이후 중단 시 오류 이벤트 및 재시도 금지, 클라이언트 취소 전파 및 예약 정산 | `internal/gateway`: `TestStreamingCommitAndAccounting`, `TestStreamCancellationAfterFirstEvent` (추가), `TestCancellationChargesDispatchedAttempt` |
| 429 이후 그룹 공유 쿨다운, 자격 증명 거부, 동일 공급자 서킷 차단 및 단일 반개방 탐침 | `internal/gateway`: `TestOrderedFallbackAndCooldown`, `TestAutoAllLimited`, `TestQuotaObservationBeforeSSEAndAcrossStores`, `TestCredentialDisableAndRequestErrors`, `TestCircuitAndOrdering`, `TestCircuitBlocksOtherModelsOfProvider` |
| quota v0 사용량·미결 예약·쿨다운·ID 시퀀스 보존, 실패 시 롤백; 초기 operator DB의 관리 키·전략과 이후 추가된 설정의 기본값; 두 DB의 상태 재시작 | `internal/quota`: `TestMigrateLegacyPreservesQuota`, `TestMigrateRollsBack`, `TestConcurrentSharedGroup`; `internal/operator`: `TestOpenLegacyOperatorDatabase` (추가), `TestStoreRestart`; `cmd/para`: `TestOperatorRoutesAndQuotaRestart`, `TestPublicDashboardCredentials` |
| Codex 전용 경로·명시적 루프백·이중 자격 증명·별도 대시보드 로그인 흐름 | `cmd/para`: `TestCodexRequiresExplicitLoopback`, `TestCodexRoutesAndClientKeys` (`/v1` 채팅 및 모델 목록의 분리 검증 추가); `internal/codex`: `TestResponsesStreamsToolPayload`; `internal/admin`: `TestCodexLoginHTTPFormsAndOrigin` |

Go 1.26.12, `CGO_ENABLED=0`: 전체 `go test -count=1 ./...`, `go vet ./...`, `go build ./...` 통과. [README의 공식 SDK 테스트](../README.md#검증)에서 Python 3.13.18 / `openai` 3.73.0, Node.js 20.20.2 / `openai` 6.49.0으로 모델 목록, JSON 채팅, SSE 사용량 및 중단 오류를 각각 확인했다. 테스트 입력과 네트워크 목적지는 합성 데이터 및 루프백으로 제한했다.

## 로컬 부하 기준선

```sh
export CGO_ENABLED=0
dir=$(mktemp -d)
go test -c -o "$dir/gateway.test" ./internal/gateway
for phase in gateway direct; do
  GOMAXPROCS=2 PARA_P0_PHASE="$phase" \
    taskset -c 0,1 "$dir/gateway.test" -test.v -test.run '^TestP0Baseline$' -test.timeout 7m || exit
done
```

- 각 경로는 별도 프로세스에서 5초 워밍업 후 5분간 측정한다. 짧은 재현에는 `PARA_P0_DURATION=10s`를 쓸 수 있다. 두 경로 모두 32개 워커가 JSON과 SSE를 한 건씩 번갈아 보내며, 다음 요청 전 응답을 끝까지 소비한다. 실패한 요청이나 잘못된 응답은 테스트 실패로 처리한다.
- Gateway는 `free/auto`로 순서가 정해진 Groq 합성 후보 50개를 탐색하고 첫 후보 `groq/alpha`로 전송한다. 부하 중 429를 피하도록 합성 한도를 높였지만 요청별 예약·정산은 실제 SQLite 파일을 사용하며 전략은 별도 operator DB에서 읽는다. 직접 호출도 동일 모의 HTTP 핸들러에 같은 모델과 토큰 상한을 쓴다. 이 부하는 재시도나 다중 공급자 경합을 재현하지 않는다.
- 지연은 HTTP 요청을 시작해 JSON 본문 전체 또는 첫 번째 완전한 SSE 이벤트를 읽을 때까지 잰다. p95는 0.25ms 구간의 상단값이며, 추가 지연은 `gateway p95 − direct p95`다. RSS는 Linux `getrusage`의 프로세스 최고치, CPU는 측정 구간의 사용자+시스템 CPU 시간이다. 부하 생성기, 모의 공급자, 테스트 중인 게이트웨이가 같은 프로세스에 있다. 부하 생성기의 호스트별 유휴 연결 풀은 32개, 게이트웨이의 업스트림 풀은 Go 기본값이다. 테스트용 HTTP 전송은 루프백을 사용하며 TLS·실제 네트워크 지연·운영 로그 출력은 포함하지 않는다.
- 측정일: 2026-12-20 UTC. Linux x86_64 (커널 7.0.0-48-generic), QEMU Virtual CPU version 2.5+, VM의 8개 CPU 중 2개에 affinity 고정, `GOMAXPROCS=2`, 임시 SQLite는 overlay 파일시스템. cgroup 메모리 제한 없음(VM 표시 RAM 약 11.2 GiB). SQLite 잠금 대기 시간은 별도로 계측하지 않았다.

| 응답 지표 | 직접 호출 p95 (표본) | Gateway p95 (표본) | 추가 p95 |
| --- | ---: | ---: | ---: |
| JSON 완료 | 2.25 ms (4,560,433) | 707.75 ms (16,555) | +705.50 ms |
| 첫 SSE 이벤트 | 2.25 ms (4,560,418) | 442.50 ms (16,535) | +440.25 ms |

| 경로 | 측정 시간 | 평균 프로세스 CPU (코어 1개 기준) | 프로세스 최고 RSS |
| --- | ---: | ---: | ---: |
| 직접 호출 | 5분 | 193.3% | 19.4 MiB |
| Gateway | 5분 0.286초 | 67.5% | 26.9 MiB |

이 조건에서 추가 p95는 제안 목표 20 ms를 JSON에서 685.50 ms, SSE에서 420.25 ms 초과했다. Gateway를 포함한 프로세스의 최고 RSS는 128 MiB보다 낮았다. 1.0 인수 검증에는 1 GiB 메모리 제한 적용, 독립 게이트웨이 프로세스의 RSS와 SQLite 잠금 대기 계측, 이전 바이너리·복제 볼륨 복구 리허설이 남아 있다. 이 환경에는 C 컴파일러가 없어 race 검사는 실행하지 않았다.
