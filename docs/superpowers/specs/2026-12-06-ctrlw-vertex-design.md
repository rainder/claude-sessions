# Ctrl+W switches a host to Vertex and back

Date: 2026-12-06. Size: small change. Approved by Andy in chat.

## Intent

Hosts now bill Claude Code either through a subscription account or
through Vertex (settings.json env `CLAUDE_CODE_USE_VERTEX=1`). Andy wants
the Ctrl+W account picker to switch a host, local or remote, to `vertex`
and back to any subscription account, the same way it switches accounts.

## Approaches

1. **Provider snapshot + settings.json env patch (picked).** Switching to
   `vertex` restores saved Vertex env keys into `~/.claude/settings.json`;
   switching to an account saves those keys and removes them. Reuses the
   picker, `/account/switch`, the account lock and the FLEET notice.
2. Separate "provider" toggle key in the picker. Extra UI and API for the
   same effect; rejected.
3. Wrapper env in the tmux spawn instead of settings.json. Misses sessions
   Andy starts by hand; rejected.

## Design

- **Reserved name** `vertex` (`claudeProviderVertex`). `account save` refuses
  it; `accountNameOK` still accepts it, so `/account/switch`, the CLI and
  the FLEET account event carry it unchanged.
- **Keys moved** (`vertexProviderEnvKey(k) bool`): `CLAUDE_CODE_USE_VERTEX`,
  `ANTHROPIC_VERTEX_PROJECT_ID`, `CLOUD_ML_REGION`, `CLAUDE_CODE_SKIP_VERTEX_AUTH`,
  `ANTHROPIC_MODEL`, `ANTHROPIC_SMALL_FAST_MODEL`, prefix `VERTEX_REGION_`,
  and `ANTHROPIC_DEFAULT_*_MODEL`. The model names move because the Vertex
  form (`claude-haiku-4-5@20251001`) is wrong on the subscription API.
- **Snapshot** `provider-vertex.json` (0600) next to the account snapshots:
  `{"env": {...}}`. Written every time a host leaves Vertex.
- **settings.json patch** (`patchClaudeSettingsEnv(set map[string]string,
  remove func(string) bool) error`): decode to `map[string]json.RawMessage`,
  touch only `env`, write temp-then-rename keeping the mode, through a
  symlink to its target, 2-space indent. Key order is not preserved
  (accepted: cosmetic).
- **Switch to `vertex`**, all under `withAccountLock`, one lock (flock is per
  fd: never nest): refuse while the pending-switch marker is armed → no-op
  when `claudeProvider()` is already `vertex` → require the snapshot
  (`no_vertex_snapshot` otherwise) → check `gcloud auth application-default
  print-access-token` succeeds within 20 s (`gcloud_not_ready` otherwise;
  never log its output) → warn about live sessions (never refuse) → patch
  env. The OAuth credential is not touched.
- **Switch to account X while on Vertex**: one lock: run every validation
  step of `switchAccountLocked` that comes before any write (name, identity
  snapshot, pending marker) → save the Vertex keys to the snapshot → remove
  them from settings.json → the rest of the normal switch (a no-op when X is
  already the live credential). If a later step fails, restore the removed
  keys and report the error.
- **Picker**: a `vertex` row after the accounts when the host has a snapshot
  or is on Vertex now; the active marker is on `vertex` while the host bills
  through it (and on no account). Local rows from `claudeProvider()` + the
  snapshot; remote rows from the server's account list, which gains that
  entry (`provider: true`). An old server sends none, so no row.
- **Remote**: `POST /account/switch {"name":"vertex"}` routes to the switch
  above; same refusal envelope style as account switches; the TUI's FLEET
  terminal-switch notice runs unchanged (`from`/`to` may be `vertex`).
- **After**: the TUI kicks the provider and usage hubs (already on Ctrl+W).
  Only sessions started later change billing.

## Not included

Setting up Vertex on a host that never had it (no snapshot, not on Vertex):
no `vertex` row there.
