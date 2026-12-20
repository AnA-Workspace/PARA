# SQLite 할당량 커밋 지연 재측정

기준 소스는 `666df0e`(`3938fc8`과 동일한 트리)다. [이전 측정](sqlite-quota-contention.md)에서 5분 추가 p95는 JSON +827.00 ms, 첫 SSE 이벤트 +514.25 ms였다. 이번에는 같은 CPU·볼륨에서 실행을 겹치지 않게 했다. 아래에 실제 완료한 측정과 계획만 세운 실험을 구분해 기록한다. SQLite 저널 비교 코드는 운영 설정을 바꾸지 않고 별도 임시 DB를 사용하도록 작성했다.

## 환경과 재현

Go 1.26.12, `CGO_ENABLED=0`, Linux amd64 7.0.0-48-generic. Docker cgroup v2에서 로컬 `alpine:3.23` 이미지(`sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2`)를 사용했다. 호스트 ext4를 바인드 마운트하고 SQLite 임시 파일도 같은 마운트에 두었다. 컨테이너에서 `cpuset.cpus.effective=4-5`, `cpu.max=200000 100000`, `memory.max=1073741824`, `memory.swap.max=0`과 임시 폴더 쓰기 권한을 확인했다. 기존 벤치마크 컨테이너의 CPU 세트(0–1, 2–3, 6–7)를 피했다. 호스트와 디스크는 다른 작업과 공유되므로 전용 환경의 결과는 아니다. `--network none`에서 루프백 모의 서버만 사용했다.

아래는 워크트리 루트 기준의 **계획된 재현 절차**이며 실제 완료 범위를 뜻하지 않는다. 계획상 긴 실행에는 두 5분 단계와 SQLite 실험을 합쳐 20분의 바깥 실행 한도를 둔다. 단계별 stdout/stderr를 파일에 바로 기록하고 각 단계에서 새 프로세스와 새 임시 DB를 사용한다. 아래 명령의 두 `full-*` 실행과 `quota-*`/writer 벤치마크는 이번 실행에서 완료되지 않았다.

```sh
set -eu
umask 077
export CGO_ENABLED=0
GO=${GO:-go}
mkdir -p .ana
dir=$(mktemp -d "$PWD/.ana/sequential-quota.XXXXXX")
mkdir "$dir/tmp"
"$GO" test -c -o "$dir/gateway.test" ./internal/gateway
"$GO" test -c -o "$dir/quota.test" ./internal/quota

run_box() {
  docker run --rm --pull=never --network none --cpuset-cpus 4,5 \
    --cpus 2 --memory 1g --memory-swap 1g --user "$(id -u):$(id -g)" \
    --mount "type=bind,src=$dir,dst=/measure" \
    -e GOMAXPROCS=2 -e TMPDIR=/measure/tmp "$@"
}
run_box alpine:3.23 sh -ec '
  cat /sys/fs/cgroup/cpuset.cpus.effective /sys/fs/cgroup/cpu.max \
    /sys/fs/cgroup/memory.max /sys/fs/cgroup/memory.swap.max
  test -w /measure/tmp' > "$dir/preflight.log" 2>&1

for sample in short-a-direct short-a-gateway short-b-gateway short-b-direct; do
  run_box -e PARA_P0_PHASE="${sample##*-}" -e PARA_P0_DURATION=30s \
    alpine:3.23 /measure/gateway.test -test.v -test.run '^TestP0Baseline$' \
    -test.timeout 2m > "$dir/$sample.log" 2>&1
done
for phase in direct gateway; do
  run_box -e PARA_P0_PHASE="$phase" alpine:3.23 /measure/gateway.test \
    -test.v -test.run '^TestP0Baseline$' -test.timeout 7m > "$dir/full-$phase.log" 2>&1
done
for sample in a-delete a-wal a-wal-manual b-wal-manual b-wal b-delete; do
  run_box -e PARA_QUOTA_JOURNAL_DIAGNOSTIC="${sample#*-}" \
    alpine:3.23 /measure/quota.test -test.v -test.run '^TestQuotaJournalDiagnostic$' \
    -test.timeout 2m > "$dir/quota-$sample.log" 2>&1
done
run_box alpine:3.23 /measure/quota.test -test.run '^$' \
  -test.bench '^BenchmarkQuotaWriterLock$' -test.benchtime 30x -test.count 3 \
  -test.timeout 2m > "$dir/quota-writer.log" 2>&1
```

## 실제 실행 결과와 미실행 항목

완료한 HTTP 측정은 동일 CPU(4–5)·동일 볼륨에서 차례로 실행한 두 개의 30초 matched 교차 비교다. 위 표의 네 행은 직접/게이트웨이 각 5초 워밍업 후 30초 실행의 값이며, 각 모드의 표본 수와 오류/RSS는 표와 아래 설명에 한정된다. 5분 direct 및 gateway 측정은 이번에 완료되지 않아 새 5분 수치는 없다. 별도로 이 수정 작업에서 임시 DB 대상으로 저널 진단 테스트를 모드별 1회 실행했다. 모두 `synchronous=FULL`(PRAGMA 값 2)을 코드에서 확인하고 통과했다. `delete`: 1,200쌍 6.144 s, 풀 대기 평균/쌍 149.136 ms, 예약 BEGIN p95 34.465 µs, SQL p95 1.495 ms, COMMIT p95 2.219 ms, 정산 UPDATE 자동커밋 p95 2.149 ms. `wal`(autocheckpoint 1000): 2.854 s, 68.972 ms, 16.761 µs, 1.247 ms, 785.124 µs, 760.799 µs; 전/후 PASSIVE 체크포인트는 184/184 프레임 1.742 ms 및 309/309 프레임 0.936 ms. `wal-manual`(autocheckpoint 0): 3.041 s, 74.197 ms, 15.560 µs, 1.269 ms, 808.908 µs, 806.445 µs; 체크포인트는 184/184 프레임 1.797 ms 및 6,316/6,316 프레임 1.344 ms. 각 행의 여섯 값은 순서대로 벽시계, 풀 대기, BEGIN, SQL, COMMIT, 정산이다. 이는 단일 실행 합성 부하 결과로, 교차 반복·신뢰구간·5분 HTTP 비교가 없어 운영 저널 변경의 근거로 삼지 않는다. `BenchmarkQuotaWriterLock`은 실행하지 않았다.

## 직접 호출 대비 추가 p95

기존 `TestP0Baseline`을 수정하지 않았다. 후보 50개, 워커 32개, 5초 워밍업이며 각 워커는 JSON과 SSE를 교대로 요청한다. 수치는 0.25 ms 히스토그램 구간 상단값이며 `추가`는 게이트웨이 p95 − 직접 호출 p95다. JSON 완료에는 정산이 포함되고 첫 SSE 이벤트는 정산 전에 수신한다. RSS는 별도 게이트웨이 프로세스가 아니라 부하 발생기·모의 서버를 함께 포함한 테스트 프로세스의 `ru_maxrss`다.

| 순서 / 지표 | 직접 p95, 표본 | 게이트웨이 p95, 표본 | 추가 p95 |
| --- | ---: | ---: | ---: |
| 30초 직접 → 게이트웨이 / JSON | 3.25 ms, 315,192 | 604.75 ms, 1,937 | +601.50 ms |
| 30초 직접 → 게이트웨이 / 첫 SSE | 3.25 ms, 315,176 | 368.25 ms, 1,919 | +365.00 ms |
| 30초 게이트웨이 → 직접 / JSON | 3.50 ms, 299,392 | 598.50 ms, 1,909 | +595.00 ms |
| 30초 게이트웨이 → 직접 / 첫 SSE | 3.75 ms, 299,369 | 375.75 ms, 1,894 | +372.00 ms |

단기 실행의 워밍업·측정 요청 검증 오류는 모두 0건이다. 첫 쌍의 최고 RSS는 직접 19.1 MiB / 게이트웨이 20.9 MiB, 역순 쌍은 직접 19.5 MiB / 게이트웨이 21.0 MiB였다.

## SQLite 분해 방법 및 실행 범위

아래는 테스트가 수행하도록 작성된 방법이다. 이번 작업에서 실제로 실행한 것은 위 결과 절의 임시 DB 모드별 1회 테스트뿐이며, 위 계획 명령의 6회 반복 및 별도 writer-lock 벤치마크는 수행하지 않았다.

`TestQuotaJournalDiagnostic`은 기본 실행에서 건너뛴다. 실행 시 새 quota v1 DB에 한 시간 전의 같은 그룹 사용량 10,000건을 삽입한 뒤, 32개 워커가 운영 코드의 `Reserve`/`Settle`을 1,200쌍 실행한다. 고정 시각과 높은 합성 한도를 사용하고, 끝에서 정산 1,200건을 확인한다. `DB.Stats` 차분은 두 작업의 풀 대기를 합산한 값이다. 풀을 통과한 후 드라이버에서 `BEGIN IMMEDIATE`, 그 반환부터 `COMMIT` 호출까지(시계 읽기·SQL·스캔 등), 그리고 `COMMIT` 호출을 분리 측정한다. 정산 `UPDATE`는 자동 커밋 문장이므로 SQL 실행과 내구성 비용을 합쳐 기록한다. 각 구간의 p95는 독립적으로 계산되어 합산할 수 없다. 두 번째 `Store`가 25 ms 동안 잠금을 잡는 별도 `BenchmarkQuotaWriterLock`은 독립 기록자 지연을 단일 풀 경합과 구분한다.

세 모드 모두 `synchronous=FULL`을 확인한다. `wal`은 기본 1,000페이지 자동 체크포인트를 유지해 자동 체크포인트 비용을 드라이버 호출 지연에 포함한다. `wal-manual`은 비교용 임시 DB에서만 자동 체크포인트를 끈 뒤 같은 연결의 부하 전후 `PASSIVE` 체크포인트 소요 시간과 프레임 수를 별도로 잰다. `wal`에서도 같은 위치의 `PASSIVE` 체크포인트를 재지만 자동 수행분을 직접 계측한 수치는 아니다. 이 실험에서의 WAL 설정은 배포 후보 설정이 아니다.

## 운영 변경 검토 조건

WAL을 별도 변경으로 검토할 때는 먼저 임시 DB로 동일한 5분 HTTP 비교를 실행해 기본 자동 체크포인트가 부하 중 일어나는 구간의 추가 p95, 커밋 꼬리 지연과 WAL 파일 크기를 함께 확인한다. 아래 항목도 변경 검토의 전제다.

- **업그레이드·되돌리기:** 기존 v0·v1 파일에서 사용량, 미결 예약, ID 시퀀스와 쿨다운이 보존되는지 확인한다. 기존 바이너리 재시작과 롤백 저널 복귀 시 열린 연결·체크포인트·저널 모드를 다룬다.
- **독립 연결·경합:** 두 프로세스가 같은 파일을 열었을 때 새 연결마다 `synchronous=FULL`과 busy timeout을 확인한다. 동시 기록, 장시간 읽기, 체크포인트 지연·WAL 증가, 취소와 시간 초과, 예약 한도 초과 방지와 정산 중복 방지를 검증한다.
- **장애·백업·복구:** 예약 커밋 전후와 정산·체크포인트 도중 프로세스를 강제 종료해, 발송할 수 있었던 예약이 재시작 후 누락되지 않는지 확인한다. 활성 WAL 상태에서 SQLite 온라인 백업과 중지 상태 파일 백업을 각각 복구한 뒤 `integrity_check`와 할당량 상태를 검증한다. [기존 호환성 문서](compatibility.md#백업과-업그레이드-절차)의 보조 파일 보존 절차를 함께 검토한다.
