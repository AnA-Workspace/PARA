# SQLite 할당량 경합 측정

기준은 P1의 `fd7c486`이다. [P0](p0-baseline.md)는 JSON 완료 +705.50 ms, 첫 SSE 이벤트 +440.25 ms였으나, 그 이후의 P1 게이트웨이 단독 단기 측정은 직접 호출 대비 추가 지연으로 사용할 수 없다.

## 원인과 변경

기준 코드의 15초 게이트웨이 CPU 프로파일(5초 워밍업 포함)에서 `quota.Store.Reserve`가 전체 CPU 표본의 57%, 예약 트랜잭션의 `QueryContext`가 38%, `Reservation.Settle`이 14%였다. `fsync` 경로도 약 9%였으며, CPU 프로파일은 디스크 I/O나 커넥션 대기 시간 자체를 측정하지 않는다.

기존 예약 쿼리는 그룹 전체를 읽으면서 분·일 요청 수와 분 토큰을 함께 집계했다. 변경 후에는 기존 `(bucket, at_ns)` 인덱스로 분 토큰·요청을 필요한 범위에서 읽고, 일 한도는 같은 인덱스에서 한도 번째 행이 존재하는지만 확인한다. SQLite `EXPLAIN QUERY PLAN`에서 기존은 `bucket=?` 검색, 변경 후에는 `bucket=? AND at_ns>?` 범위 검색과 일 검사에 커버링 인덱스가 사용됐다. 일 한도가 꺼져 있으면 해당 서브쿼리를 실행하지 않는다. 합성 일 한도가 실제 사용량보다 크면 일 인덱스 범위 자체는 여전히 순회한다. `BEGIN IMMEDIATE` 이후의 시간 기준, 발송 전 예약 커밋, 해제·정산 조건, 만료 삭제, 쿨다운, 스키마 및 저널·동기화 설정에는 변경이 없다.

## P0 하네스 5분 전후 비교

동일한 `TestP0Baseline`의 직접 호출과 게이트웨이 모드를 사용했다. 경로마다 50개 후보, 32개 워커, 5초 워밍업 후 5분 측정, 2 CPU(`GOMAXPROCS=2`) 및 1 GiB 메모리 제한(`memory.max=1073741824`)을 적용했다. 기준과 변경은 같은 VM의 서로 다른 코어에서 구동했으며, ext4와 디스크를 공유했다. 추가 p95는 각 버전에서 게이트웨이 p95에서 해당 직접 호출 p95를 뺀 값이다. JSON 완료에는 정산 대기가 포함되고, 첫 SSE 이벤트는 같은 요청의 정산 전에 관측된다. 이 부하는 하나의 그룹에서 429나 재시도 없이 발생하는 경합을 재현한다. 다른 저장소가 쓰기 잠금을 잡는 경우는 별도 벤치마크로 검증했다.

| 응답 지표 | 기준 직접 p95 (샘플) | 기준 게이트웨이 p95 (샘플) | 변경 직접 p95 (샘플) | 변경 게이트웨이 p95 (샘플) | 추가 p95 (기준 → 변경) | 변경 후 20 ms 초과분 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| JSON 완료 | 2.75 ms (3,712,526) | 990.75 ms (12,281) | 2.50 ms (4,156,788) | 829.50 ms (13,758) | +988.00 → +827.00 ms | 807.00 ms |
| 첫 SSE 이벤트 | 2.75 ms (3,712,515) | 601.75 ms (12,268) | 2.50 ms (4,156,769) | 516.75 ms (13,740) | +599.00 → +514.25 ms | 494.25 ms |

네 실행 모두 워밍업·측정 요청 검증 오류가 0건이었다. **두 지표 모두 1.0 지연 목표를 충족하지 못했다.** 하네스의 게이트웨이 실행(부하 발생기·모의 서버 포함) 최고 RSS는 25.9 → 24.6 MiB였으며, CPU는 코어 하나 기준 52.6% → 46.2%였다. 직접 호출 실행의 최고 RSS는 19.2 → 19.5 MiB, CPU는 191.2% → 192.1%였다.

같은 코어 `4,5`에서 모드를 순차 실행한 30초 교차검증에서도 직접 대비 추가 p95가 JSON **590.75 → 547.50 ms**, 첫 SSE 이벤트 **388.50 → 343.00 ms**로 감소했다. 직접 p95는 두 지표 모두 2.75 → 3.00 ms였다. 네 실행 모두 요청 검증 오류가 0건이었다. 30초 수치는 당일 사용량이 덜 쌓이므로 5분 결과와 별도로 본다.

메모리 제한을 적용하기 전 호스트에서도 같은 `before.test`를 `taskset -c 0,1`로 두 모드에서 각각 5분 실행했다. JSON 완료는 직접 3.25 ms / 게이트웨이 853.25 ms(+850.00 ms), 첫 SSE 이벤트는 직접 3.25 ms / 게이트웨이 515.25 ms(+512.00 ms)였고 오류는 0건이었다. 이 결과는 1 GiB 비교에 섞지 않았다.

## 할당량 벤치마크

단일 파일과 단일 `Store`에서 32개 워커가 예약과 정산을 반복한다. 기존 행은 모두 같은 그룹의 1시간 전 합성 사용량이다. 고정 시각으로 분·일 창을 동일하게 적용한다. 커넥션 대기는 `DB.Stats`의 차분이고, 예약·정산은 풀 대기를 포함한 호출 전체 시간이다. 아래는 300쌍씩 3회 실행한 평균의 중앙값(ms/예약·정산 쌍)이다. 풀 대기는 동시 호출들의 합이므로 전체 벽시계 시간을 반복 횟수로 나눈 `ns/op`와 별도로 읽어야 한다.

| 시작 시 당일 행 | 벽시계 ms/op | 예약 | 정산 | 풀 대기 합계 |
| ---: | ---: | ---: | ---: | ---: |
| 0 | 8.05 → 7.29 | 109.71 → 105.64 | 114.38 → 103.26 | 216.05 → 195.71 |
| 10,000 | 12.22 → 10.50 | 182.54 → 149.64 | 160.09 → 137.66 | 328.20 → 276.80 |
| 100,000 | 39.94 → 24.38 | 614.58 → 360.90 | 493.15 → 331.96 | 1072.05 → 669.91 |

각 쌍에서 평균 약 2회 풀 대기가 발생했다. 10만 행에서 풀 대기 시간은 예약+정산 호출 시간의 약 96%였으며 변경 후에도 지배적이다. 정산 SQL은 동일하다. 정산 호출의 개선은 예약이 커넥션을 더 빨리 반환한 효과를 포함한다. 초기 1,000쌍 탐색에서는 0·1만 행의 결과 방향이 서로 다른 CPU에서 바뀌었다. 작은 데이터의 효과는 디스크 경합 등 실행 간 변동과 분리하기 어렵다. 10만 행에서는 두 실험 모두 개선됐다.

별도 벤치마크는 풀에서 미리 꺼낸 커넥션에서 `BEGIN IMMEDIATE`만 재고(30회씩 3번) 동일 파일의 두 번째 `Store`가 잠금을 먼저 잡도록 했다. 다른 기록자가 없을 때 평균의 중앙값은 **9.4 → 14.0 µs**, 다른 기록자가 25 ms 동안 잠갔을 때는 **33.51 → 33.53 ms**였다. 이 강제 경합 수치는 단일 `Store`인 게이트웨이 시험에서 실제로 33 ms씩 잠겼다는 의미가 아니다. 초기 탐색의 1,000회 잠금 반복은 180초 셸 한도로 중단되어 아래 재실행의 30회 수치를 사용했다.

## 게이트웨이 단독 프로세스 RSS

`cmd/para` 바이너리를 별도 프로세스로 띄워 `/proc/<pid>/status`의 `VmHWM`을 읽었다. 네트워크를 끈 1 GiB 컨테이너에서 모의 공급자 TLS 주소를 루프백으로 매핑하고, Python 부하 발생기가 50개 후보·32개 워커로 5초 워밍업과 30초 부하를 보냈다. 기준 **22.74 MiB**(JSON 1,596 / SSE 1,579), 변경 **22.52 MiB**(JSON 1,777 / SSE 1,757)였다. HTTP·본문 검증 오류는 0건이었다. 이 RSS 보충 측정은 별도 모의 공급자와 TLS를 사용하므로 P0 지연 표에 합치지 않는다.

별도 프로세스 재현에는 두 소스에서 `CGO_ENABLED=0 go build -o /path/to/para ./cmd/para`로 바이너리를 빌드한다. 외부 네트워크가 없는 컨테이너의 hosts에 `--add-host api.groq.com:127.0.0.1`을 적용하고, `api.groq.com`을 SAN으로 둔 로컬 테스트 인증서로 443 포트의 `/openai/v1/chat/completions`를 모의한다. 테스트 인증서를 `SSL_CERT_FILE`에 지정한 서버를 `para -config config.yaml -codex-gateway=false`로 시작한다. P0와 같은 합성 Groq 설정과 JSON/SSE 요청을 사용하고 별도 클라이언트로 32개의 연결을 구동한 뒤, 종료 전에 `grep '^VmHWM:' /proc/$pid/status`를 실행한다.

## 재현 명령

Go 1.26.12, Linux amd64(커널 7.0.0-48-generic, QEMU Virtual CPU version 2.5+). 로컬 Docker 이미지 `alpine:3.23`을 사용했다. 테스트 컨테이너는 `--network none`이며 실제 공급자 호출이 없다. 각 경로마다 새 프로세스·DB를 쓰고, SQLite는 컨테이너의 바인드 마운트(호스트 ext4)에 둔다. `dir`은 Docker 데몬과 공유하는 쓰기 가능한 파일시스템에 생성한다.

```sh
set -eu
export CGO_ENABLED=0
GO=${GO:-go}
dir=$(mktemp -d "$PWD/../sqlite-measure.XXXXXX")
mkdir -p "$dir/base-src" "$dir/tmp"
git archive fd7c486 | tar -x -C "$dir/base-src"
cp internal/quota/contention_test.go "$dir/base-src/internal/quota/"
(
  cd "$dir/base-src"
  "$GO" test -c -o "$dir/before.test" ./internal/gateway
  "$GO" test -c -o "$dir/quota-before.test" ./internal/quota
)
"$GO" test -c -o "$dir/query.test" ./internal/gateway
"$GO" test -c -o "$dir/quota-query.test" ./internal/quota

run_box() {
  cpus=$1
  shift
  docker run --rm --pull=never --network none --cpuset-cpus "$cpus" \
    --cpus 2 --memory 1g --memory-swap 1g --user "$(id -u):$(id -g)" \
    --mount "type=bind,src=$dir,dst=/measure" \
    -e GOMAXPROCS=2 -e TMPDIR=/measure/tmp alpine:3.23 "$@"
}

# 두 컨테이너를 같은 VM의 다른 코어에 할당해 동시에 시작했다.
run_load() {
  run_box "$1" sh -ec '
    cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/cpu.max /sys/fs/cgroup/cpuset.cpus.effective
    for phase in gateway direct; do
      PARA_P0_PHASE="$phase" "/measure/$1.test" -test.v -test.run "^TestP0Baseline$" -test.timeout 7m
    done' sh "$2" > "$dir/$2.log" 2>&1
}
run_load 2,3 before &
before_pid=$!
run_load 6,7 query &
query_pid=$!
status=0
wait "$before_pid" || status=1
wait "$query_pid" || status=1
test "$status" -eq 0

run_box 4,5 sh -ec '
  for revision in before query; do
    /measure/quota-$revision.test -test.run "^$" -test.bench "^BenchmarkQuotaContention$" -test.benchtime 300x -test.count 3
    /measure/quota-$revision.test -test.run "^$" -test.bench "^BenchmarkQuotaWriterLock$" -test.benchtime 30x -test.count 3
  done'

TMPDIR="$dir/tmp" GOMAXPROCS=2 PARA_P0_PHASE=gateway PARA_P0_DURATION=15s \
  taskset -c 4,5 "$dir/before.test" -test.v -test.run '^TestP0Baseline$' \
    -test.timeout 1m -test.cpuprofile "$dir/before.pprof"
"$GO" tool pprof -top -cum -nodecount 30 "$dir/before.test" "$dir/before.pprof"
```

동일 CPU의 짧은 교차 검증에는 위 함수와 바이너리를 사용한다.

```sh
run_box 4,5 sh -ec '
  for sample in before-gateway query-gateway query-direct before-direct; do
    PARA_P0_PHASE="${sample#*-}" PARA_P0_DURATION=30s "/measure/${sample%-*}.test" \
      -test.v -test.run "^TestP0Baseline$" -test.timeout 1m
  done'
```

부하 로그의 p95 상단값과 검증 결과는 `grep -E 'measured|p95|PASS|FAIL' "$dir/before.log" "$dir/query.log"`로 확인할 수 있다.

검증: `CGO_ENABLED=0 go test -count=1 ./...`, `CGO_ENABLED=0 go vet ./...`, `CGO_ENABLED=0 go build ./...` 및 `git diff --check`를 통과했다. 로컬 `gcc:14` 이미지에서 같은 Go 1.26.12를 사용한 오프라인 `CGO_ENABLED=1 go test -race -count=1 ./internal/quota ./internal/gateway`도 통과했다. 주요 할당량 회귀 테스트는 다음 명령으로 10회 반복했다.

```sh
CGO_ENABLED=0 "$GO" test -count=10 \
  -run 'Test(ConcurrentSharedGroup|ReserveWindowBoundaries|QuotaReserveCanceledWhileQueued|ReserveReadsClockUnderWriterLock|MigrateLegacyPreservesQuota)$' \
  ./internal/quota
```

## 남은 실험

풀 대기가 지배적이고 기준 프로파일에서 디스크 동기화 호출도 관측됐다. 다음 실험은 같은 CPU·볼륨에서 순서를 교차해 반복하고, 기존 롤백 저널과 `WAL + synchronous=FULL`의 커밋 벽시계 지연과 체크포인트 스파이크를 분리 측정하는 것이다. 별도 시험에서 낮은 디스크 지연이어도 일 검사 비용이 여전히 커지는지 확인해, 저널과 일 인덱스 순회가 차지하는 비중을 나눈다. 운영 설정 변경을 채택하려면 동기 수준을 낮추지 않은 상태에서 동시 기록자, 강제 종료 후 예약·정산·쿨다운 복구, 기존 바이너리 및 백업 복구까지 검증해야 한다.
