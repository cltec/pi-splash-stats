# ADR 0003: A separate Splash Manager behind an authenticated loopback gateway

Switching models within one Pi conversation, and sharing the backends across Pi windows, needs a process that outlives any single Pi session. We built it as a separately installed Go **Splash Manager** (`splash-man`) that supervises a pinned, unmodified llama-swap behind its own authenticated loopback gateway. The extension stays thin per ADR 0001: it talks to the gateway only in **Managed Splash** sessions, and **Direct Splash** behavior is unchanged.

## Considered Options

- **Extension-owned server**: dies with the Pi window that started it, so other windows cannot share it, and it would break ADR 0001's thin-extension rule.
- **Fork of llama-swap**: adding Splash verification and admission control to the fork would make us maintain a fork. We pin upstream v286 and wrap it instead.
- **Taking over Splash Desktop**: it would interfere with the user's live service and model store, which this project must never change.

## Consequences

- Users install `splash-man` and llama-swap separately; the npm package never bundles or installs them.
- Statistics are attributed through **Verification** of the real Splash model, not provider names or llama-swap's catalog.
