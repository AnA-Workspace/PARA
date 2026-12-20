# Isolated Codex dashboard login

Official contracts researched 2026-12-20:
- https://learn.chatgpt.com/docs/app-server (account authentication methods)
- https://learn.chatgpt.com/docs/auth (credential storage)
- https://learn.chatgpt.com/docs/enterprise/connect-to-a-gateway (caller credential forwarding)

## Wiring contract

`codexlogin.New(ctx, Factory, rpcTimeout)` initializes and reads account state.
Production factory: `ProcessFactory(ProcessConfig{Executable: absoluteCodexPath,
StateDir: absolutePrivatePARAStateRoot})`. No runtime is started until New is
called. The [Docker `codex-login` target](docker.md#대시보드에서-codex-로그인-사용)
installs a pinned official release and sets the executable path. For other
deployments, install and configure an official release separately. Missing
binaries return ErrRuntime with configuration guidance.

The factory starts exactly:
`codex -c 'cli_auth_credentials_store="file"' app-server --listen stdio://`
with working directory, HOME and CODEX_HOME set to
`<StateDir>/para-codex-login` (0700). StateDir must belong exclusively to PARA;
never supply a user's existing home/cache or share it with another instance.
The directory persists across Close/restarts. Only the runtime manages credentials.
The child receives only HOME, CODEX_HOME and a minimal PATH, not inherited
provider secrets, proxy settings or user configuration. stderr is discarded.

Exported manager methods:
- `Start(ctx, "chatgpt" | "chatgptDeviceCode") (Challenge, error)`
- `Status(ctx) (Status, error)` reads account metadata without forced refresh.
- `Snapshot() Status` gives local notification state without RPC.
- `Cancel(ctx) error`, `Logout(ctx) error`, `Close() error`.

Challenge exposes type, loginId, authUrl OR verificationUrl/userCode. These
are the official user-facing ceremony, never bearer/refresh tokens. Return them
only in a CSRF-protected response to the admin UI; do not log or persist them.
Poll Status/Snapshot for pending/connected/failed/cancelled/closed state; clear
challenge display on completion. Notifications may complete before Start returns,
in which case it returns an empty challenge and connected/failed state.
Errors deliberately omit runtime text. Concurrent operations serialize; each RPC
is bounded (default 15 seconds). Indeterminate Start/Cancel failures close the
runtime to terminate pending login. Close is idempotent, kills and reaps the
owned process; concurrent Close waits at most the active operation's RPC timeout.
Shutdown wiring must call Close. This package starts no inference/agent threads.

Browser flow callbacks are hosted by app-server on the server's localhost, not
by PARA's HTTP port. Remote browser users need an appropriate localhost tunnel;
use device-code flow when callback forwarding is unavailable. Device login may
require workspace enablement. Neither flow bypasses account or workspace policy.

## Actual use and limits

A successful dashboard login authenticates this dedicated app-server runtime.
Inference using that session needs a separate app-server thread/turn integration,
including permission and approval handling. This package intentionally exposes no
such executor and no token extraction. Closing the runtime preserves its managed
file session; Logout asks the runtime to clear it.

Existing PARA `/codex` routes still require each caller's ChatGPT Bearer and
separate PARA gateway credential under the documented gateway contract. Dashboard
login does not replace either credential, create a generic OpenAI provider API
key, or affect `/v1`, `free/auto`, catalog eligibility or free-tier validation.
An admin page without login allows everyone who can reach it to control this
shared runtime's login and logout; its UI must make that consequence clear.
