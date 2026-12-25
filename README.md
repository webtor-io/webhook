# webhook

Stores webhooks from different providers and manages the resulting paid
memberships.

## Webhook receivers (public, whitelisted on the ingress)

1. Patreon — `POST /patreon`, raw events stored in `patreon.message`,
   membership derived into `patreon.member` by the rules in the view
   `patreon.member_src` (manual DDL in the helmfile repo). `patreon.member` is
   either the materialized view, rebuilt as a whole after every event, or the
   plain table that replaces it: then each event recomputes only its sender's
   row (milliseconds), and `refresh-members` (hourly) rebuilds all rows,
   which is what drops memberships that lapse with time alone (about one a
   week) and repairs a row whose update failed. The rebuild computes the rows
   without the lock that per-patron updates take, so they do not wait for it. The service
   checks which one the database holds on every event, so it runs before and
   after the swap. Older builds only know the view: once it is a table, swap
   back before rolling the service or `refresh-members` below this change. Tests that need Postgres run when `WEBHOOK_TEST_PG` names a
   disposable database (`postgres://…/<name>_test`); they drop its schemas
   `patreon`, `billing`, `manual`, `pass` and the tables `public.tier` and
   `public.tier_trial`.
2. NOWPayments — `POST /nowpayments` IPN (HMAC-SHA512 over the key-sorted
   JSON body, `x-nowpayments-sig` header). Raw callbacks stored in
   `nowpayments.message`; on `finished` the payment grants/extends
   `billing.member` and publishes `user.updated` to NATS. Empty
   `NOWPAYMENTS_IPN_SECRET` disables processing (503).

`expire-members` (CronJob, every 5 minutes) announces the ends no webhook
reports: a redeemed Friends Pass whose term is over or that was revoked
(`pass.ended`, carrying the recipient's `user_id`, no email) and an ended
`billing.member` period (`billing.expired`, with the email), both on
`user.updated`. A row qualifies 2 minutes after its end, so the claims caches
(claims-provider and web-ui, 60 s each) no longer hold the old tier. Events go
through JetStream (stream `common`), and a row is marked
(`pass.link.end_announced_at`, `billing.member.end_announced_for`) only after
the stream acknowledged its event; a crypto renewal moves `expire_at`, and the
new end is announced again. Without NATS (`NATS_SERVICE_HOST`), or when an
event is not acknowledged, the command exits with an error and leaves the rest
unmarked for the next run. Enable the CronJob only once web-ui handles
`user.updated` by `user_id`: an older consumer drops events without an email,
while their rows are already marked.

## Invoice API (cluster-internal, consumed by web-ui)

Provider-agnostic prepaid-membership purchases; the provider is selected per
request (`"provider": "nowpayments"` for now, dispatched via the
`InvoiceProvider` interface in `services/invoice.go`):

- `PUT /invoice/{id}` — create an invoice for a caller-generated uuid. A
  repeated PUT with an existing id returns the stored invoice (idempotent, no
  double-charge). Body: `provider`, `user_id`, `email`, `tier_id`,
  `period_days`; the amount always comes from the `price` table.
- `GET /invoice/{id}` — payment state.
- `GET /invoices?user_id=` — one user's payment history, newest first.
- `GET /prices` — the storefront catalog, read by web-ui to build every offer
  (tier cards, in-app upsells):
  - `prices` — plans on sale, one per (tier, period): `amount_usd`,
    `available`, and the offer terms `trial_days` (> 0 = the plan starts with
    a free trial of that length; 0 = no trial) and `is_promo` (the one plan
    in-app offers sell and the storefront recommends; a partial unique index
    allows at most one). Offer terms are how a plan is sold and live on
    `price`; what a tier grants lives on `tier`.
  - `tiers` — what each tier grants, including tiers without a price (free):
    `download_rate` (Mbit/s), `vault_points`, `site_noads`, `embed_noads`,
    the same columns the claims are built from. `null` rate or Vault Points
    = unlimited.
  - `discounts` — discount codes the membership provider honours right now
    (`expires_at` in the future): `code`, `percent_off`, `period_days` (the
    plan length whose first billing period is discounted, same units as
    `price.period_days`: 30 = first month, 365 = first year of a new
    membership, on every tier) and `expires_at`. The code is typed in at the provider's checkout (Patreon
    gives no link that carries it). web-ui hands a code out only while it has
    at least 72 h left.

  - `friends_pass` — the current Friends Pass gift: `tier_id`, `tier_name`
    and `days` (from `PASS_TIER` and `PASS_DAYS`, the tier looked up by name in
    `tier`). Absent when there is no offer: `PASS_TIER` is unset or is not a
    paid tier in `tier` (a warning is logged), or the webhook is older than
    passes.

  The three lists are always arrays; a missing list key means a webhook older
  than that part of the catalog. `friends_pass` is the exception: its absence
  means no offer or an older webhook.

  The promo index is checked per row, so move the promo in two statements —
  `UPDATE price SET is_promo = false WHERE is_promo;` then set it on the new
  plan; a single statement that clears and sets at once can abort on the index
  depending on row order.

  `trial_days` states what the storefront may promise — the trial itself is
  configured at the membership provider, change both together.

  A discount code is created at the provider first, then recorded here. The
  row states what the letter may promise, so it must match the provider's
  settings exactly; `expires_at` is the moment the provider stops honouring
  the code (Patreon codes live at most 180 days):

  ```sql
  INSERT INTO discount (code, percent_off, period_days, expires_at)
  VALUES ('<code>', 50, 30, '2027-03-22 00:00+03');
  ```

  To withdraw a code early, move its `expires_at` to now; keep the row.

These routes, and `/pass/*` below, carry no auth (cluster-internal, matching
the other webtor services) — the ingress path whitelist, which covers only the
receivers above, is the only thing keeping them off the internet. Never widen
it back to `/`, and never add `/pass` to the ingress.
Empty `NOWPAYMENTS_API_KEY` disables invoice creation at the provider.

### Trial terms (`public.tier_trial`)

What an account of a tier may try free, one row per (`tier_id`, `kind`)
(migration 14). Not the membership's free trial: that one is
`price.trial_days`. claims-provider reads the rows of the tier it answers with
and web-ui gets them with the claims, so `GET /prices` does not list them.

- `kind` — the paid feature: `1` vault, `2` film, `3` stremio. The numbers are
  claims-provider's enum `TrialKind`, which is where a new one is added; `\d+`
  lists them
- `enabled` — `false` (the default) stops new tries only; a started one runs
  out its term
- `resources` — how many tries an account has
- `days` — how long each lasts
- `max_gb` — the largest torrent; `NULL` = none set, and a kind that needs one
  (`vault`) is then not offered
- `rate` — Mbit/s; `NULL` = the speed is not changed (not "unlimited", as in
  `tier`)

The table is managed by hand, like `price`: the migration leaves it empty, and
a tier without rows offers nothing. Add a row switched off, check it, then
switch it on:

```sql
UPDATE public.tier_trial SET enabled = true WHERE tier_id = <id> AND kind = <number>;
```

Any edit, switching off included, takes up to two minutes to reach the site:
claims-provider and web-ui cache for 60 s each. The table has no key to `tier`
(no migration creates that one), so a wrong `tier_id` is not refused, it just
matches no one. To stop the offers set `enabled = false`; do not run the down
migration under a claims-provider that reads the table.

### Friends Pass API (cluster-internal, no auth)

A giver gives a link; the recipient redeems it for a time-limited
membership on the gift tier. Called by web-ui only.

Who may give: whoever holds now — through Patreon, crypto or a row in
`manual.member` — a tier not below `PASS_TIER` (silver at launch) that has a
monthly limit. The limit is the column `public.tier.pass_links_per_month`
(migration 12, which seeds silver, gold and sparkling; every other tier gets 0
= cannot give). `public.tier` is managed by hand, so a new tier gets its number
by an `UPDATE`; the change applies to the next request, links already given
stay. The limit counts links per UTC calendar month under the payer key the
link is stored under: `patreon:<user_id>`, `email:<hex fp>` (crypto, or a
patron without a Patreon id), `manual:<hex fp>` — the `manual.member` rows of
one email (the account's email or its linked Patreon email) — and
`tech:<hex fp>`, a `manual.member` row on a `.invalid` email (a test account).
Test accounts give like everyone else: their tier's limit, counted under
their own `tech:` key; nothing is unlimited. With
several sources the highest tier wins, on a tie a paid source. At redeem the
source behind the key must still hold the link's tier (`giver_not_paying`
otherwise). Metrics: `manual:` is a separate source — its recipients count,
its givers are not payers; `tech:` is excluded everywhere.

- `POST /pass/giver` — what the giver may do and their links
- `PUT /pass/link/{link_id}` — create a link (idempotent per caller-supplied uuid)
- `POST /pass/peek` — look a link up by code. With the visitor's `user_id`,
  `email` and `account_first_seen_at` (RFC 3339; `patreon_user_id` optional)
  an active link also answers `refusal`: the code redeem would refuse this
  visitor with by checks 5–9 (`self`, `not_new`, `already_received`,
  `patreon_history`, `has_tier`), through the same code as redeem. Absent when
  none applies or a field is missing. Never `giver_not_paying`: peek does not
  reveal whether the giver still pays. Advisory — redeem checks everything again;
  if the checks fail on a DB error, peek answers without `refusal` (logged).
- `POST /pass/redeem` — activate a link for a user
- `POST /pass/ending` — every redeemed, unrevoked pass whose `pass_expires_at` falls in `[from, to)`: `recipient_user_id`, `pass_expires_at`, `tier_name`

`PUT /pass/link` answers 400 when the `link_id` already belongs to another account.
`/pass/giver` and `PUT /pass/link` answer 503 when `PASS_TIER` names no paid tier in
`tier` (start and `/prices` log a Warn).

No auth, like the invoice API: the ingress path whitelist is the only
protection. Never add `/pass` to the ingress.

Settings:

- `PASS_TIER` — the gift tier name (matched in `tier`, lowercased). Empty =
  passes are off: `/pass/*` answers 503, `/prices` has no `friends_pass`, one
  Info line at start, no FATAL.
- `PASS_DAYS` — the term, 1…365. Outside it with `PASS_TIER` set = FATAL at start.

The tier and term are stored on the link when it is created, so changing the
settings never alters links already given.

Never run `migrate down` past 9 in production: `9_pass.tx.down.sql` drops schema `pass` — every link, every active pass and the one-gift-per-email history. Roll back by image (the schema stays) and stop gifts with the web-ui flag `FRIENDS_PASS` (active passes run out their term).
Down of 10 (`10_pass_manual_givers`) is safe — it only restores 9's functions — but links under `manual:` keys then fail check 4 (`giver_not_paying`) until it is up again.
`pass.giver_tier` still returns the column `unlimited`; this code no longer reads it, so rolling the image back alone makes `.invalid` givers unlimited again. The column goes with the next migration that replaces `pass.giver_tier`.
Rolling the image back to before migration 12 is safe: the old code has the limits in Go and ignores `public.tier.pass_links_per_month`; the down migration is not needed for it. Edits to the column have no effect until the image is back on 12.
Down of 12 under this image breaks giving: `POST /pass/giver` and `PUT /pass/link` answer 500 (no column) until it is up again, so run it only with the image rolled back. The same holds for a local database whose `tier` was created after the migrations ran (the up skips it).

A refusal is HTTP 200 `{"ok":false,"reason":"<code>"}`. Codes: `not_paying`,
`limit` (link creation); `not_found`, `expired`, `used`, `giver_not_paying`,
`self`, `already_received`, `not_new`, `patreon_history`, `has_tier`
(redeem; `not_found` also from peek).

State lives in schema `pass`: table `pass.link` and helper functions, among
them `pass.fp(text)` — the email fingerprint, defined only there (claims-provider
calls it too).

Before the rollout, create the index on `patreon.message` for the by-email
history lookup by hand (it is not a migration; see the helmfile change).
