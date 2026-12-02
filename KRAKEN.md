# kraken's tgtldr

A fork of [fr0der1c/tgtldr](https://github.com/fr0der1c/tgtldr) for kraken. Its changes used to be
build-time patches in kraken's Dockerfiles; here they are commits on `main`, and pushing to `main` builds
`ghcr.io/kevin-66/tgtldr-app` and `ghcr.io/kevin-66/tgtldr-web` (`.github/workflows/docker-images.yml`), which
kraken's nightly update pulls.

## What differs from upstream

- **Summaries go through the Antigravity CLI (`agy`)** on the signed-in Google account: a provider whose base URL
  starts with `agy:` runs `agy` in the app container instead of calling an HTTP API (`app/internal/openai/agy.go`).
  The model is an `agy models` slug (kraken: `gemini-4-hydrogen-medium`); the API key field is unused but tgtldr
  wants one, so put any word there.
  - agy keeps only about 190 KB of a message, so a longer prompt goes in parts, one turn each, in the same run.
  - The run uses a tool-less agent (written to `$TMPDIR/tgtldr-agy/.agents/agents/tldr.md`) and deny rules for
    every tool, and gets none of tgtldr's environment. Each run's saved conversation is deleted afterwards.
  - At most `TGTLDR_AGY_CONCURRENCY` runs at once (2). The client's timeout (`TGTLDR_OPENAI_TIMEOUT`) bounds a run.
  - Failures map onto tgtldr's retries: quota or capacity → 429 (retried), no sign-in → 401 and an unknown model →
    400 (not retried), anything else → 502 (retried).
- **WeChat groups** come as finished summaries from WeChat TLDR on the owner's Mac (`app/internal/api/wechat_routes.go`,
  `app/internal/summary/wechat_summary.go`, migration `906_kraken_wechat.sql`): chats of type `wechat`, whose daily
  summary is the pushed text; the digest waits for them up to `TGTLDR_WECHAT_WAIT` (30m) past the summary time.
  Telegram deliveries name them only 微信群.
- **OpenCode Go support and Gemini's Flex tier are gone** (kraken patches 2 and 13, reverted). The other
  OpenAI-compatible providers still work.
- kraken's other patches, one commit each: trusted proxy sign-in (`TGTLDR_TRUST_PROXY_AUTH`), long summaries in
  several messages, provider profiles, Discourse forums, folded and Rich Telegram messages, yesterday's summary as
  context, channels, RSS of Telegraph channels, rich Markdown prompts, the full/concise digest, and the digest export
  for home. `git log --oneline fr0der1c/main..main` lists them.

## Signing agy in (once per data volume)

agy's sign-in lives in `HOME=/var/lib/tgtldr/agy`, inside the data volume, so it survives new images. On kraken:

```bash
cd /opt/stack && docker compose exec -it tldr-app agy
```

agy sees no browser and prints a URL: open it, sign in with the Google account, paste the code back, then quit
(`/exit`). Check with `docker compose exec tldr-app agy usage`.

## Tests

```bash
cd app && go test ./...
```

`TGTLDR_AGY_LIVE=1 go test ./internal/openai -run Live` makes one real agy call (agy signed in on this machine).
`KRAKEN_DIGEST_DRYRUN=<digest id>` runs the digest dry run in `internal/dailydigest/kraken_dryrun_test.go`.

## Merging upstream

1. `git fetch upstream && git merge upstream/main` (remote `upstream` = fr0der1c/tgtldr).
2. Conflicts are most likely in `.github/workflows/docker-images.yml` (keep ours), the files kraken's commits hook
   into (`openai/client.go`, `summary/service.go`, `summary/daily_generation.go`, `bot/service.go`, `api/router.go`,
   `cmd/server/main.go`, `web/components/settings-panel.tsx`, `chats-panel.tsx`) and `web/package*.json`.
3. `cd app && go build ./... && go test ./...`, and `cd web && npm ci && npm run build`.
4. Push `main`; kraken picks up the new images on its next nightly update.
