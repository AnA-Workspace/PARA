# Codex / ChatGPT 구독 경로

`internal/codex`는 공식 `codex app-server`의 stdio JSONL 프로토콜 어댑터다.
현재 서버 라우팅에는 연결하지 않았다. OAuth 토큰을 직접 취급하지 않고,
로그인과 토큰 갱신은 공식 Codex 런타임이 담당한다.

확인한 공식 자료 (2026-12-18):

- [Authentication](https://learn.chatgpt.com/docs/auth): ChatGPT 로그인과 API 키의 과금 및 계정 정책은 다르다.
- [App Server](https://learn.chatgpt.com/docs/app-server): 제품 내 임베딩을 위한 양방향 JSONL 인터페이스와 인증·스레드·턴 이벤트.
- [Connect to a gateway](https://learn.chatgpt.com/docs/enterprise/connect-to-a-gateway): Codex 클라이언트를 조직 게이트웨이에 연결하는 설정. 게이트웨이 OAuth와 ChatGPT 로그인은 별개다.

구독을 무료 공급자로 등록하면 안 된다. 기존 free/auto 선택, 무료 근거 검사,
quota 예약에 섞지 말고 명시적으로 선택하는 별도 구독 경로로 연결한다.
사용자가 구독 사용과 사용량 제한에 동의한 요청만 `AllowSubscription: true`로 전달한다.
자동 fallback이나 자동 재시도는 하지 않는다. 출력 후 오류는 이미 전달된 응답으로 처리한다.

## 통합 계약

```go
text, err := codex.Run(ctx, dedicatedConnection, codex.Request{
    AllowSubscription: true, // 별도 경로에서 받은 명시적 동의
    Model: selectedModel,    // 운영자가 model/list에서 확인한 실제 모델
    Text: prompt,
    CWD: isolatedEmptyDir,
}, emitDelta) // 수집만 하려면 nil
```

- `dedicatedConnection`은 요청 하나의 공식 app-server stdio 연결이다. 한 번만 사용한다.
  `io.ReadWriteCloser.Close`는 읽기/쓰기를 해제하고 해당 런타임의 작업을 종료해야 한다.
  파이프만 닫는 구현은 부족하다. 호출자가 자식 프로세스 종료와 Wait/reap을 감독한다.
- 공식 런타임을 운영자가 별도로 설치하고 버전을 고정한다. 해당 버전에서
  `codex app-server generate-json-schema --out <directory>`로 계약을 검증한다.
  이 변경은 런타임 설치나 버전 호환성을 실환경에서 검증하지 않았다.
- 전용 격리 환경에서 운영자가 직접 `codex login`을 완료한 뒤
  `codex app-server`를 stdio 모드로 실행한다. 이 작업 중에는 로그인하지 않았다.
  토큰·인증 캐시를 PARA에 복사하거나 관리 API에 입력하지 않는다.
- `initialize` → `initialized` → `account/read` → `thread/start` → `turn/start` 순서다.
  활성 OpenAI 인증이 있는 `chatgpt` 계정만 허용한다. API 키·미로그인은 거절한다.
- OpenAI 공급자, ephemeral 스레드, read-only sandbox, approvalPolicy=never를 지정한다.
  이것만으로 도구 실행 전체가 금지되지는 않는다. 런타임을 빈 작업 디렉터리와
  별도 OS 사용자/컨테이너에서 실행하고, 사용자 파일·호스트 소켓·공유 작업공간을
  마운트하지 않는다. 런타임 설정의 MCP·플러그인·훅·도구도 운영자가 제한해야 한다.
  공개/불특정 사용자용 실행 경로로 노출하지 않는다.
- 텍스트 입력과 agentMessage 텍스트 델타만 지원한다. 임의 OpenAI chat JSON,
  도구 호출, 이미지, logprobs, token usage 집계는 지원하지 않는다.
  통합 계층은 지원하지 않는 입력을 명확히 거절해야 하며 조용히 버리지 않는다.
- `emitDelta`는 동기 콜백이다. 취소를 따르고 무기한 블록하지 않아야 한다.
  callback의 오류는 그대로 반환한다. HTTP/SSE 프레이밍은 통합 계층 책임이다.
- 서버의 승인·도구·토큰 갱신 요청은 `ErrInteraction`으로 종료한다.
  외부 토큰 공급 방식과 비공개 OAuth client ID/backend 호출은 구현하지 않는다.
- 한 메시지는 4 MiB, 총 읽기는 32 MiB, 입력 텍스트는 1 MiB로 제한한다.
  오류에는 런타임 원문이나 계정 이메일을 포함하지 않는다.

## 검증과 남은 연결

`go test ./internal/codex`는 mock JSONL로 인증, 요청 순서, 보호 설정,
수집/스트리밍, 응답 전 이벤트, 실패 턴, 잘못된 ID, 승인 요청, 크기 제한,
전송 종료, downstream 오류와 취소를 검증한다. 실제 공급자 호출은 없다.

lead의 후속 통합에는 전용 프로세스 감독자, 별도 명시적 route/설정,
인증 및 사용자별 접근 제한, 지원 입력 검증, HTTP 응답 변환이 필요하다.
기존 provider/catalog/gateway/cmd는 이 변경에서 수정하지 않았다.
