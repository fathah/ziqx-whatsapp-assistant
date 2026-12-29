# Ziqxy WhatsApp Assistant

Ziqxy is a single Go service for WhatsApp tasks, reminders, and conversations. The assistant uses a linked WhatsApp account through [whatsmeow](https://github.com/tulir/whatsmeow).

## Deploy with Docker Compose

Pushing to the `release` branch builds a Linux AMD64 and ARM64 image and publishes it to `ghcr.io/fathah/ziqx-whatsapp-assistant` with the tags `latest` and `sha-<full-commit>`.

1. Copy `.env.example` to `.env`, set `ADMIN_PASSWORD`, and configure the AI providers you want to use.
2. Wait for the first release workflow to finish. For a private package, sign in on the server with `docker login ghcr.io -u <github-username>` using a classic GitHub token with `read:packages` and access to the package. Run `docker compose up -d` and check `docker compose ps`.
3. Serve the panel over HTTPS in your reverse proxy and forward it to `127.0.0.1:8080`. Open the panel, sign in, and use **Link WhatsApp** to scan the QR through **Settings → Linked devices** on the assistant account. For a local HTTP trial only, set `ADMIN_INSECURE_HTTP=true`. Admin sessions expire 30 minutes after login.
4. Add the assistant account to a group. Use **Approve** in the panel before giving it commands. For a group the account already belongs to, send `@ziqxy` once to discover it, then approve it and send your request again. Pending groups receive no replies and their messages do not enter assistant memory.

After a release publishes, run `docker compose up -d` again to pull the updated image. Set `ASSISTANT_IMAGE` in `.env` to a specific tag or digest to deploy a fixed version.

Compose publishes the dashboard and process health on `127.0.0.1:8080`. Set `ADMIN_PORT` to change the host port. For example, with `ADMIN_PORT=3044`, run `curl -f http://127.0.0.1:3044/healthz` on the server to check the dashboard. For browser access without a reverse proxy, run `ssh -N -L 3044:127.0.0.1:3044 user@server` from your computer and open `http://localhost:3044/`. For a permanent URL, forward HTTPS traffic to the host port or, if the reverse proxy runs in Docker, to container port `8080` over a private network.

The `assistant-data` volume holds the WhatsApp device session, assistant state, and admin sessions in separate SQLite databases. Use one service replica per volume. Back up the volume with SQLite-aware backups or while the service is stopped. Removing the volume deletes the paired session, groups, tasks, reminders, and memory.

## Use the assistant

Call it by the wake word from `WAKE_WORD` or by choosing its native WhatsApp mention. In an approved group, you can also use WhatsApp **Reply** directly on Ziqxy’s message to continue without a tag. To bring Ziqxy into a reply to another member, mention Ziqxy or use its wake word in your reply. Ziqxy keeps the links between group replies so Jev and the text AI can follow a thread across messages from different people, even when WhatsApp quotes only the immediate parent. For older threads, context depends on the quotes WhatsApp supplies and the messages already saved.

- `@ziqxy add a task to send the board pack tomorrow at 4pm`
- `@ziqxy meeting with the team tomorrow at 3:40 PM` sets a one-time reminder. A clock time without a date means the next matching time that day in the assistant’s timezone. For example, at 6:49 AM, `remind me to deploy the website at 8:30` means 8:30 AM today.
- If Ziqxy asks for a missing reminder detail, use WhatsApp **Reply** on its question and supply that detail, for example `11am`. The original requester can finish scheduling this way with the task, priority, and assignee already supplied.
- Tasks and reminders are for everyone in the group by default. Jev uses native WhatsApp mentions to distinguish assignees and reminder recipients from people mentioned in context.
- `BSNL WiFi is due, @Althaf @ziqxy` assigns the task to Althaf when his tag is a native WhatsApp mention. An assigned task with no time gets a reminder at 9:00 AM the next day. The reminder tags the assignee in the group and asks if they paid it.
- `@ziqxy change task #1 to @Althaf` reassigns the task and updates its pending reminder. Use a native WhatsApp tag, `to me`, or `to everyone`.
- `@ziqxy assign to me to deploy the website at 12pm` creates a task for you with a noon reminder.
- `@ziqxy remind me to send the invoice tomorrow at 9 AM` creates a task assigned to you and tags you in the group at that time. To say `remind me to do this`, send the request as a WhatsApp reply to the message describing the task in that group.
- Reply `done` or react ✅ to a task reminder to complete the task and stop pending reminders. Any group member can use these shortcuts on a task for everyone. For assigned tasks, the shortcuts are available to the assignees. You can also reply `done` to a linked task confirmation or use `@ziqxy /task done ID`.
- `@ziqxy remind us about abc.com renewal every year on November 20th` schedules a yearly reminder. Calendar dates without a stated time for annual reminders use 9:00 AM. Yearly reminders keep their original timezone. A missed reminder is sent after reconnecting, and multiple missed yearly occurrences produce one catch-up.
- `What does EPF stand for, @ziqxy?` routes the question through Jev to the text provider.
- `@ziqxy /task memory renewal` searches saved mentions in the current chat. Use it without a search phrase for the latest entries. The assistant saves every addressed text it processes in approved groups or private chats. The text model can receive up to eight recent turns from the same chat when answering a question. Stored messages remain in SQLite across restarts.
- `@ziqxy call me as Fathah` saves your preferred name. Say `@ziqxy update my name to Boss` to change it. In a direct chat you can omit the wake word. Ask `@ziqxy what's my name?` to check. Ziqxy uses saved names in task confirmations and reminders.

Say `@ziqxy add a P1 task to pay the bill tomorrow at 9am` to set the priority when creating a task. You can specify P1 through P5. When you leave out the priority, Jev assigns one based on the task's importance and urgency. The first reminder goes out at the scheduled time. Follow-ups repeat while the task is open, with the interval measured from the last successful send.

| Priority | Task type | Follow-up interval |
| --- | --- | --- |
| P1 | Critical or high and urgent | 1 hour |
| P2 | High, with no immediate urgency | 6 hours |
| P3 | Medium importance with a meaningful deadline, dependency, or impact | 12 hours |
| P4 | Medium or routine | 24 hours |
| P5 | Low | 24 hours |

Tasks default to P4 when Jev is unavailable or returns no priority. Existing tasks get P4. For an open task whose reminder was sent before follow-ups were introduced, a priority change restarts follow-ups. You can also set a new time with `/task remind`.

Say `@ziqxy change task #1 to P1` to override the priority of an open task in that group. You can also use WhatsApp **Reply** on Ziqxy’s task confirmation, assignment message, or reminder and send `change to P1`. Use any level from P1 to P5. The new interval applies from the last successful reminder, or after the first reminder if it is still pending. If the new interval has already elapsed, the reminder is due at the next scheduler check.

Group memory, tasks, and group reminders are keyed by the WhatsApp group ID. Private chat memory is keyed by the sender’s WhatsApp identity. An admin can explicitly confirm a private message to a saved client. Group approvals prevent task actions, replies, and reminders in pending groups. Revoking a group clears its queued actions and replies while retaining its stored history. The stored assistant data is bound to the linked assistant account.

## Dashboard

In **People**, edit a contact’s preferred name or choose **Normal user** or **Admin**, then select **Save** on that row. The directory includes senders and people tagged in requests. Existing and new contacts start as Normal users. The role follows the WhatsApp contact across groups. Admins can add clients, message them and schedule client reminders from approved groups. Panel access still requires the admin password, and WhatsApp group permissions stay unchanged.

### Clients

Use **Clients → Add client** to save a client name, company name, WhatsApp number, website and project. Only the client name is required. Select **Edit** to complete or correct any record. The directory is shared across approved groups and is visible in the web panel.

With `TYPESAFE_API_KEY` configured, someone marked **Admin** in **People** can add a client from any approved WhatsApp group. For example, send `Hey @ziqxy add Abdullah as a client and link him to ABC LLP. His number is 9876543210, website example.com, project Mobile App.` Jev identifies the request and selects details from that message. The assistant confirms in the same group. If it cannot read the details confidently, resend the request with the fields clearly labeled.

Local numbers default to `+91`. For other countries, include a leading `+` and the country code. A nine-digit local number is saved as supplied with `+91` and marked **Check number**. A repeated WhatsApp number leaves the existing record unchanged. Use **Edit** in the panel to update it.

### Client messages and reminders

Configure the text provider and use a saved client’s name in an approved group. Correct any **Check number** warning before sending. Ziqxy uses the text provider to draft the message and looks up the recipient locally. The group sees the draft, the matching client names, their companies and the last four digits of each number.

- `@ziqxy ask Abdullah about the project update` prepares a direct WhatsApp message. Use WhatsApp **Reply** on the draft and type `send` to approve it.
- `@ziqxy remind Abdullah about the payment tomorrow at 9am` previews a one-time reminder with its delivery date and time in `TIMEZONE`. Reply `schedule` to approve it. Pending deliveries appear under **Reminders → Client reminders** and survive restarts.
- If several clients match, reply with the listed number, such as `1`. This both selects the client and approves the displayed message for immediate or scheduled delivery.

Only the requesting admin can confirm. Reply within 30 minutes and before the scheduled time. Reply `cancel` to the original draft to discard it or cancel a pending delivery. Ziqxy checks the admin role, group approval and selected contact again before sending. If WhatsApp is offline at the scheduled time, delivery waits for reconnection.

### Client conversations

Click a name in **Clients** to open that client's conversation, newest first. **Older messages** shows the next page. The directory shows how many replies need review. In the conversation, **Needs review** filters to highlighted messages that could not be forwarded. Follow up in WhatsApp, then select **Mark handled**. **Reopen** puts the reply back in the review list. These controls only change the dashboard.

The panel saves text, captions, media labels and timestamps for saved clients in SQLite, separately from assistant memory. It includes confirmed sends and manual messages reported by the linked WhatsApp account. Open WhatsApp for the original attachments. Previously recorded outgoing deliveries appear on upgrade. Older incoming texts cleared after forwarding and messages the assistant never received cannot be recovered from its database.

When Abdullah answers, Ziqxy forwards his message to the originating group, quotes the admin’s request, and tags the requesting admin. Photos, videos, documents, voice notes and stickers follow the tagged message. View-once media and ZAUTH codes are excluded.

- With WhatsApp **Reply**, Ziqxy checks the quoted message ID and the client’s WhatsApp identity. This works even after 24 hours.
- For ordinary private texts and attachments, Ziqxy checks successful sends to that number in the 24 hours before the client’s message. If all came from one group and one requesting admin for the same saved client, Ziqxy uses the latest request. This includes separate short messages and receipts. The window starts with each successful outbound send, including scheduled reminders.
- If different groups or admins contacted the client during that window, Ziqxy leaves unquoted replies in the private WhatsApp chat for manual handling. It sends no question to the client and forwards nothing to a group.
- Without a recent send, ordinary unquoted messages stay private. Direct assistant commands and replies to unrelated messages stay out of this fallback.

The tagged admin can use **Reply** on the forwarded notification or its attachment and type `thank him and ask for the link`. No wake word is needed. Ziqxy drafts a reply for the same saved client. Reply `send` to that new draft within 30 minutes to deliver it, or `cancel` to discard it. Each follow-up requires fresh confirmation.

Forwarding requires an approved group and an active Admin role for the requester. Revoking group approval closes existing client reply routes. Forwarding alone bypasses AI and assistant memory. When the admin asks for a draft, the text provider receives the client’s name, the previous outbound text, any client text in the quoted notification, and the admin’s instruction. Attachments stay out of the drafting request.

### Memory, knowledge and prompts

Use **Memory** to filter saved messages by chat, sender, or search text. An edit updates the text returned by memory search and used in future recent-chat context. Use **Knowledge base** to edit reference notes for a group or contact. Jev and the text model receive the current group’s notes and the sender’s contact notes for their requests. Use **AI prompts** to edit the instructions for individual Jev questions and for the text model’s conversation and task extraction. Saved changes take effect on subsequent requests.

## Google Meet

Enable the Google Calendar API for your OAuth project and obtain an offline refresh token for the calendar account. Use the `https://www.googleapis.com/auth/calendar.events.owned` scope for an owned calendar or `https://www.googleapis.com/auth/calendar.events` for a writable shared calendar. Set `GOOGLE_CALENDAR_CLIENT_ID`, `GOOGLE_CALENDAR_CLIENT_SECRET`, and `GOOGLE_CALENDAR_REFRESH_TOKEN` together. Set `GOOGLE_CALENDAR_ID` to select a calendar, or use the default `primary`. [Google OAuth setup](https://developers.google.com/identity/protocols/oauth2/web-server), [Calendar scopes](https://developers.google.com/workspace/calendar/api/auth)

- `@ziqxy schedule a meeting 1pm` creates a 30-minute meeting for today in `TIMEZONE`. Use `@ziqxy schedule a meeting for tomorrow 1pm` to pick tomorrow. Ziqxy posts the Meet link in the same approved WhatsApp group.
- Ziqxy posts the link again 10 minutes before the start and at the start time. A meeting scheduled less than 10 minutes ahead gets the confirmation and start reminder.
- Reply to the confirmation or either reminder with `reschedule to tomorrow 2pm` or `hold it for now`. A hold removes the Calendar event and its pending WhatsApp reminders. Reply to the hold confirmation with a new time to schedule it again.

### ZIQX Crew food polls

Approve the group named **ZIQX Crew** in the admin panel. The scheduler binds to its WhatsApp group ID when there is exactly one approved group with that name. At 9:00 AM it posts a native poll for the next day with Breakfast, Morning Tea, Lunch, Evening Tea, and Dinner in that order. Members can select any combination. It skips Saturday posts for Sunday and Friday posts for the second and fourth Saturdays of each month.

At 11:30 AM, the assistant sends one group reminder tagging current members who voted in any of its food polls from the previous four calendar days and have yet to vote today. The poll closes at noon. The bot posts the food date and weekday with a total for each poll option from votes stamped before noon. All times use `TIMEZONE`, which defaults to Asia/Kolkata. Polls and votes persist across restarts. After reconnecting, the bot can post the poll before 11:30 AM, retry a reminder before noon, and post the totals later that day once WhatsApp has finished replaying missed messages.

To test the WhatsApp poll in production, open **Food polls → Send test poll** in the admin dashboard while WhatsApp is connected and the assistant is running. It sends a poll marked **TEST** to the approved ZIQX Crew group at any time. Members can try voting before it closes after 10 minutes. The test poll is independent of the daily schedule, reminders, and totals.

### Explicit commands

Prefix these with the wake word. They work without AI keys.

| Command | Effect |
| --- | --- |
| `/task add TITLE` | Add a task |
| `/task add TITLE \| YYYY-MM-DD HH:MM` | Add a task with a reminder |
| `/task add TITLE \| P1` | Add a task with an explicit priority |
| `/task add TITLE \| YYYY-MM-DD HH:MM \| P1` | Add a task with a reminder and an explicit priority |
| `/task list` | Show open tasks in this group |
| `/task done ID` | Complete a task and stop its pending reminder |
| `/task remind ID \| YYYY-MM-DD HH:MM` | Set or change a task reminder |
| `/task once YYYY-MM-DD HH:MM \| TITLE` | Create a standalone reminder |
| `/task annual MM-DD [HH:MM] \| TITLE` | Create a yearly reminder |
| `/task reminders` | Show upcoming reminders in this group |
| `/task cancel-reminder ID` | Cancel a standalone reminder |
| `/task memory [SEARCH]` | Retrieve saved text within this chat |

Task and reminder IDs belong to the group. Dates use `TIMEZONE`, which defaults to `Asia/Kolkata`. One-time commands also support RFC3339 timestamps with explicit offsets. `REMINDER_CRON` checks for due reminders every minute by default. `CLEANUP_CRON` removes expired admin sessions and, when enabled, expired login challenges. Both are in-process schedules.

### AI providers

Set `TYPESAFE_API_KEY` for [TypeSafe’s System One endpoint](https://docs.typesafe.ai/api/system-one). Jev returns named JSON choices for intent, task name, priority, ownership, tagged members, and payment. It can select a task name already written in the current message or its reply chain. The text provider supplies a title when the task needs a new description and extracts the schedule. Set `TEXT_API_BASE_URL` to the base path before `/chat/completions`, plus `TEXT_API_MODEL` and the provider's API key if required. The text provider returns structured JSON for task fields and answers. Use `TEXT_API_JSON_MODE=json_object` if the endpoint supports JSON mode without JSON Schema. A group reply includes its available same-group ancestors in model requests. Standalone group messages still require a bot mention or wake word. The Go service controls which operations are available and validates every action before execution. Neither provider receives verification data or access to shell, SQL, or cron execution.

## Optional Ziqx Auth callback

Set `ZAUTH_CALLBACK_ENDPOINT=https://ziqx.cc/api/auth/whatsapp/callback` in `.env` and use the same `WHATSAPP_AUTH_BOT_TOKEN` as Ziqx Core. Restart the service with the updated environment. Send the code as a private text to the linked assistant account. The full message must start with `ZAUTH` and be exactly 17 characters, including the 12-character code after the prefix. A wake word is unnecessary.

The assistant sends `POST` to `ZAUTH_CALLBACK_ENDPOINT` with `Authorization: Bearer <WHATSAPP_AUTH_BOT_TOKEN>` and `Content-Type: application/json`. The JSON contains the full message and the sender's international phone number, for example `{"authCode":"ZAUTHAB12CD34EF56","phone":"+12025550123"}`.

The assistant reads `success` and `message` from every JSON response, including HTTP errors, and sends `message` back to the same chat. After a timeout it retries the same callback once. Replies are deduplicated by incoming WhatsApp message ID and expire 24 hours after the original message. [WhatsApp Business Messaging Policy](https://business.whatsapp.com/policy)

## Optional Ziqx Auth verification API

Login verification is off by default. It uses a separate WhatsApp Business number and keeps working when the assistant account is offline.

1. Set `AUTH_ENABLED=true` in `.env`, then fill in `AUTH_WHATSAPP_PHONE`, `META_PHONE_NUMBER_ID`, `META_WABA_ID`, `META_APP_SECRET`, `META_WEBHOOK_VERIFY_TOKEN`, and `AUTH_API_TOKEN`. Use a separate random secret for each token. The verification API and webhook listen on loopback ports `8081` and `8082`. In Docker, set `AUTH_API_LISTEN=0.0.0.0:8081` and `WEBHOOK_LISTEN=0.0.0.0:8082` for access over a private Docker network. Add loopback-only Compose port mappings if the backend or reverse proxy runs directly on the host. Keep the verification API private and expose only `/webhooks/whatsapp` over HTTPS for Meta. Register that callback and subscribe the WABA to `messages`. The webhook validates Meta’s [request signature and subscription challenge](https://developers.facebook.com/docs/graph-api/webhooks/getting-started/) and accepts events for the configured account and number.
2. Your auth backend calls `POST /v1/verifications` with an `Authorization: Bearer <AUTH_API_TOKEN>` header and a JSON body like `{"phone":"+919876543210"}`. The response contains a private challenge `id`, `whatsapp_url`, and `expires_at`.
3. Store the challenge ID server-side against the browser session and expected account. Give the browser the URL. The user opens it and sends the prefilled `ZAUTH <one-time code>` themselves. To change the auth word, set `AUTH_KEYWORD` in `.env` and restart the service with the updated environment. Existing challenges keep the word they were issued with.
4. The backend polls `GET /v1/verifications/{id}` with the bearer token. Once verified, call `POST /v1/verifications/{id}/consume` and compare the returned `phone` to the expected account before issuing a Ziqx Auth session. The success response contains `phone` and `verified_at`. Keep polling and the bearer token in your backend. Issue your own application session there.

Challenges expire after five minutes. The sender's webhook number must match the phone used to create the challenge. Each proof can be consumed once. The API returns HTTP 409 when a challenge is pending or already consumed, 410 when expired, and 404 after expired records are cleaned up. If Meta supplies a sender without a phone number, the message cannot prove ownership of an E.164 number.

## Develop locally

Use Go 1.26 or later and a C compiler for SQLite. Run `sh scripts/go-with-whatsmeow.sh test ./...` and `go vet ./...`. For a local run, configure `.env` and start with `sh scripts/go-with-whatsmeow.sh run ./cmd/assistant` from the project directory. The wrapper applies the same timed-poll transport fix as the Docker build. Exported environment variables take precedence over values in `.env`.
