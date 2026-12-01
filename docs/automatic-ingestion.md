# Automatic transaction ingestion

FinTrack uses the Go API and ledger to post bank events. The Edge Function authenticates a Shortcut and queues its notification in the same PostgreSQL database. The Gmail worker queues verified alerts from a mailbox the user authorized. Both sources use the same parser, accounting rules, deduplication and classifier.

The initial Techcombank, Cake and VPBank templates are tested using synthetic messages. Real bank formats and the exact authenticated sender addresses need verification with redacted samples and a device before relying on coverage. Unrecognized messages appear in **Transactions → Unposted bank events**. Supported templates use VND with a bank reference, account or card suffix and original transaction time. FinTrack has one currency per ledger.

## iPhone setup

1. Start the Go backend against the target Supabase PostgreSQL project. It applies migration 006 and polls the inbox every 10 seconds. Deploy the function explicitly with `supabase functions deploy ingest-notification --project-ref YOUR_PROJECT_REF`.
2. Open **Accounts → Automatic tracking**. Select your bank, enter the last four digits, and choose or create a Shortcut device. Copy the new device token when FinTrack shows it. Use the same bank and masked digits for notification and email on that account.
3. In your iPhone Shortcut, send JSON to `https://YOUR_PROJECT_REF.supabase.co/functions/v1/ingest-notification` using POST. Set `Content-Type: application/json` and `X-Ingestion-Token: YOUR_DEVICE_TOKEN`. The JSON needs `channelId`, a stable `deliveryId` for the original alert and its notification `body`. The endpoint accepts up to 16 KiB. A 202 response means PostgreSQL accepted the delivery. A 401 means the token, device or channel is unavailable.
4. Select **Test delivery**, send the sample JSON from the Shortcut with `test: true` and a fresh delivery ID, then refresh the tracking status. A successful test verifies delivery to the channel. It creates zero ledger entries and covers only the tested route.
5. Revoke the device under **Automatic tracking** if you lose access to it. For one channel, replace its token and repeat the delivery test. A shared device revocation applies to every channel using that device.

The Edge Function uses its injected server secret to call only the queue RPC. The Shortcut needs only its device token. The database stores a hash of the token. Direct access to ingestion tables is revoked for Supabase client roles. Raw messages are cleared after 14 days and event receipts after 90 days by the Go worker. Ledger deduplication survives that purge. Keep raw payloads and authorization query strings out of any additional proxy or database logs.

## Gmail setup

1. Enable Gmail API for a Google Cloud OAuth web client. Register your application URL plus `/api/ingestion/gmail/callback` as an authorized redirect URI.
2. Put `GMAIL_CLIENT_ID`, `GMAIL_CLIENT_SECRET`, `GMAIL_REDIRECT_URI` and a random 32-byte hex `GMAIL_ENCRYPTION_KEY` in Go server configuration. Keep the encryption key with your protected backups. `openssl rand -hex 32` generates it. Keep these values out of browser and native builds.
3. Under **Automatic tracking**, select **Authorize Gmail read access** and finish Google's consent screen. Return to FinTrack, refresh, and attach the mailbox and exact bank sender to each account. A mailbox can serve several accounts. Disconnect removes FinTrack's stored credentials and stops synchronization. Reconnect with the same mailbox to retain its account links and cursor.
4. Select **Check mailbox** to request a poll. **Verified** appears after the first matching authenticated financial message. The first connection captures new mail from the consent time. If Gmail expires a cursor, FinTrack searches known senders from the last successful poll with an overlap and resumes incremental polling.

The worker uses the Gmail read-only scope, first checks Gmail's delivery authentication, the configured sender and a supported financial subject, then reads the inline text of matching messages. Synthetic subjects are `Techcombank transaction alert`, `Cake transaction alert` and `VPBank card transaction alert`. Message IDs prevent duplicate Gmail deliveries. The original bank reference, account identity and transaction day deduplicate the same event across Gmail and Shortcuts. A reference with inconsistent accounting data goes to review. Gmail history and scope behavior follow the [Gmail sync guide](https://developers.google.com/workspace/gmail/api/guides/sync) and [OAuth web server flow](https://developers.google.com/identity/protocols/oauth2/web-server).

## Accounting and learning

- Track a card as its own FinTrack account with its opening balance. A purchase debits the card and counts as an expense. A verified direct repayment credits it through a transfer. Funding a linked bank account transfers to that account only. Internal transfers require both tracked accounts and a shared reference. MoMo outflows count as external expenses.
- The worker locks the event and commits the financial posting, enrichment and completion together. Failed writes retry with backoff, then enter review. Uncertain account, currency, direction or transfer matches stay in review. Review events can be retried or discarded without altering balances.
- Reliable transactions post immediately. FinTrack uses Uncategorized if the category is uncertain and shows **Needs review** if category or detail needs attention. Edit either in the existing transaction form to confirm the new label. An optional counterparty rule takes priority over learned labels. The classifier learns independently from confirmed category and detail changes, using the counterparty, account, amount bucket, time, weekday and description. It runs locally in Go without Gemini.

## Pause automatic tracking

Disable channels in **Automatic tracking** to pause new posts. Disconnect Gmail to stop mailbox polling. Existing transactions and their balances follow the ordinary ledger edit or delete workflow. To roll back an application release, keep the additive migration and any ledger entries created since enabling ingestion.

## Synthetic verification

Run the Go unit and PostgreSQL integration commands in `AGENTS.md`. Run `deno test supabase/functions/ingest-notification` for Edge request checks. To verify the complete flow, start the disposable PostgreSQL fixture, build the web app with the existing browser fixture credentials, and run `FINTRACK_INGESTION_E2E=1 bash scripts/test-browser.sh`. This uses the real Edge handler and Go API against a disposable VND database with a loopback Supabase RPC double.
