# Ziqxy WhatsApp Assistant

Ziqxy is a single Go service for WhatsApp group tasks, private and group conversations, and phone verification. The assistant uses a linked WhatsApp account through [whatsmeow](https://github.com/tulir/whatsmeow). Production login uses a separate WhatsApp Business number and the official Cloud API webhook. It keeps working when the assistant account is unpaired or offline.

## Deploy with Docker Compose

Pushing to the `release` branch builds a Linux AMD64 and ARM64 image and publishes it to `ghcr.io/fathah/ziqx-whatsapp-assistant` with the tags `latest` and `sha-<full-commit>`.

1. Copy `.env.example` to `.env`, set `ADMIN_PASSWORD`, and configure the integrations you want. Use a dedicated assistant account for linking and a different number for production login.
2. Wait for the first release workflow to finish. For a private package, sign in on the server with `docker login ghcr.io -u <github-username>` using a classic GitHub token with `read:packages` and access to the package. Run `docker compose up -d` and check `docker compose ps`.
3. Serve the panel over HTTPS in your reverse proxy and forward it to `127.0.0.1:8080`. Open the panel, sign in, and use **Link WhatsApp** to scan the QR through **Settings → Linked devices** on the assistant account. For a local HTTP trial only, set `ADMIN_INSECURE_HTTP=true`. Admin sessions expire 30 minutes after login.
4. Add the assistant account to a group. Use **Approve** in the panel before giving it commands. For a group the account already belongs to, send `@ziqxy` once to discover it, then approve it and send your request again. Pending groups receive no replies and their messages do not enter assistant memory.

After a release publishes, run `docker compose up -d` again to pull the updated image. Set `ASSISTANT_IMAGE` in `.env` to a specific tag or digest to deploy a fixed version.

| Host listener | Purpose |
| --- | --- |
| `127.0.0.1:8080` | Admin dashboard and process health |
| `127.0.0.1:8081` | Private verification API for your backend |
| `127.0.0.1:8082` | Meta webhook. Publish only `/webhooks/whatsapp` over HTTPS. |

If the reverse proxy or your backend runs in Docker, route through a private Docker network to the corresponding container port. Keep each listener on its own upstream and route the verification API only to your trusted backend.

The `assistant-data` volume holds the WhatsApp device session, assistant state, admin sessions, and verification state in separate SQLite databases. Use one service replica per volume. Back up the volume with SQLite-aware backups or while the service is stopped. Removing the volume deletes the paired session, groups, tasks, reminders, and memory.

## Use the assistant

Call it by the wake word from `WAKE_WORD` or by choosing its native WhatsApp mention. Use the wake word in private messages too.

- `@ziqxy add a task to send the board pack tomorrow at 4pm`
- `@ziqxy meeting with the team tomorrow at 3:40 PM` sets a one-time reminder. If the day or AM/PM is unclear, the assistant asks for it before scheduling.
- Tasks and reminders are for everyone in the group by default. Jev uses native WhatsApp mentions to distinguish assignees and reminder recipients from people mentioned in context.
- `BSNL WiFi is due, @Althaf @ziqxy` assigns the task to Althaf when his tag is a native WhatsApp mention. An assigned task with no time gets a reminder at 9:00 AM the next day. The reminder tags the assignee in the group and asks if they paid it.
- `@ziqxy remind us about abc.com renewal every year on November 20th` schedules a yearly reminder. Calendar dates without a stated time for annual reminders use 9:00 AM. Yearly reminders keep their original timezone. A missed reminder is sent after reconnecting, and multiple missed yearly occurrences produce one catch-up.
- `What does EPF stand for, @ziqxy?` routes the question through Jev to the text provider.
- `@ziqxy /task memory renewal` searches saved mentions in the current chat. Use it without a search phrase for the latest entries. The assistant saves every addressed text it processes in approved groups or private chats. The text model can receive up to eight recent turns from the same chat when answering a question. Stored messages remain in SQLite across restarts.

The assistant never selects another chat based on a name in a prompt. Group memory, tasks, and reminders are keyed by the WhatsApp group ID. Private chat memory is keyed by the sender’s WhatsApp identity. Group approvals prevent task actions, replies, and reminders in pending groups. Revoking a group clears its queued actions and replies while retaining its stored history. Reactions, edits, and non-text messages do not trigger an assistant action. The stored assistant data is bound to the linked assistant account.

### Explicit commands

Prefix these with the wake word. They work without AI keys.

| Command | Effect |
| --- | --- |
| `/task add TITLE` | Add a task |
| `/task add TITLE \| YYYY-MM-DD HH:MM` | Add a task with a reminder |
| `/task list` | Show open tasks in this group |
| `/task done ID` | Complete a task and stop its pending reminder |
| `/task remind ID \| YYYY-MM-DD HH:MM` | Set or change a task reminder |
| `/task once YYYY-MM-DD HH:MM \| TITLE` | Create a standalone reminder |
| `/task annual MM-DD [HH:MM] \| TITLE` | Create a yearly reminder |
| `/task reminders` | Show upcoming reminders in this group |
| `/task cancel-reminder ID` | Cancel a standalone reminder |
| `/task memory [SEARCH]` | Retrieve saved text within this chat |

Task and reminder IDs belong to the group. Dates use `TIMEZONE`, which defaults to `Asia/Kolkata`. One-time commands also support RFC3339 timestamps with explicit offsets. `REMINDER_CRON` checks for due reminders every minute by default. `CLEANUP_CRON` removes expired login challenges and admin sessions. Both are in-process schedules.

### AI providers

Set `TYPESAFE_API_KEY` for [TypeSafe’s System One endpoint](https://docs.typesafe.ai/api/system-one). Jev produces typed choices for intent and payment classification. Set `TEXT_API_BASE_URL` to the base path before `/chat/completions`, plus `TEXT_API_MODEL` and the provider's API key if required. The text provider returns structured JSON for task fields and answers. Use `TEXT_API_JSON_MODE=json_object` if the endpoint supports JSON mode without JSON Schema. Group members’ text is sent only on an addressed request. The Go service controls which operations are available and validates every action before execution. Neither provider receives verification data or access to shell, SQL, or cron execution.

## Integrate Ziqx Auth

1. Fill in `AUTH_WHATSAPP_PHONE`, `META_PHONE_NUMBER_ID`, `META_WABA_ID`, `META_APP_SECRET`, `META_WEBHOOK_VERIFY_TOKEN`, and `AUTH_API_TOKEN` in `.env`. Use a separate random secret for each token. Register your HTTPS callback as `/webhooks/whatsapp` and subscribe the WABA to `messages`. The webhook validates Meta’s [request signature and subscription challenge](https://developers.facebook.com/docs/graph-api/webhooks/getting-started/). It verifies only events from the configured account and phone number.
2. Your auth backend calls `POST /v1/verifications` with an `Authorization: Bearer <AUTH_API_TOKEN>` header and a JSON body like `{"phone":"+919876543210"}`. The response contains a private challenge `id`, `whatsapp_url`, and `expires_at`.
3. Store the challenge ID server-side against the browser session and expected account. Give the browser the URL. The user opens it and sends the prefilled `ZAUTH <one-time code>` themselves. To change the auth word, set `AUTH_KEYWORD` in `.env` and restart the service with the updated environment. Existing challenges keep the word they were issued with.
4. The backend polls `GET /v1/verifications/{id}` with the bearer token. Once verified, call `POST /v1/verifications/{id}/consume` and compare the returned `phone` to the expected account before issuing a Ziqx Auth session. The success response contains `phone` and `verified_at`. Keep polling and the bearer token in your backend. Issue your own application session there.

Challenges expire after five minutes. The sender's webhook number must match the phone used to create the challenge. Each proof can be consumed once. The API returns HTTP 409 when a challenge is pending or already consumed, 410 when expired, and 404 after expired records are cleaned up. If Meta supplies a sender without a phone number, the message cannot prove ownership of an E.164 number.

## Develop locally

Use Go 1.26 or later and a C compiler for SQLite. Run `go test ./...` and `go vet ./...`. For a local run, configure `.env` and start with `go run ./cmd/assistant` from the project directory. Exported environment variables take precedence over values in `.env`.
