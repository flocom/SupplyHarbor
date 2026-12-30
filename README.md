<p align="center"><img src="internal/web/ui/logo.svg" alt="SupplyHarbor logo" width="96"></p>

<h1 align="center">SupplyHarbor</h1>

<p align="center"><strong>Self-hosted AliExpress and CJ Dropshipping API gateway for multiple WooCommerce stores.</strong></p>

<p align="center">
<a href="https://github.com/flocom/SupplyHarbor/actions/workflows/ci.yml"><img src="https://github.com/flocom/SupplyHarbor/actions/workflows/ci.yml/badge.svg" alt="CI status"></a>
<img src="https://img.shields.io/badge/Docker-linux%2Farm64-2496ED" alt="Docker image for linux/arm64">
<img src="https://img.shields.io/badge/Go-1.27-00ADD8" alt="Written in Go 1.27">
</p>

<p align="center">English · <a href="README.fr.md">Français</a></p>

**SupplyHarbor is a self-hosted relay that lets several WooCommerce stores share the same AliExpress
and CJ Dropshipping accounts.** It runs in a single Docker container on your own ARM server. It holds
the supplier credentials, queues API calls within supplier rate limits, and is built to prevent
duplicate dropshipping orders.

> **Status: early release.** The test suite runs against simulated AliExpress, CJ and Cloudflare
> servers. It has not been used with live supplier accounts yet. Start with purchases disabled.

- [Why use a dropshipping API gateway?](#why-use-a-dropshipping-api-gateway)
- [Features](#features)
- [How it works](#how-it-works)
- [Quick start](#quick-start)
- [Connect a store](#connect-a-store)
- [How duplicate orders are prevented](#how-duplicate-orders-are-prevented)
- [Security and privacy](#security-and-privacy)
- [FAQ](#faq)
- [Documentation](#documentation)

## Why use a dropshipping API gateway?

Supplier APIs are designed for one store. Running several stores raises the same problems every time:

| Problem | What SupplyHarbor does |
| --- | --- |
| An AliExpress app has one OAuth callback URL | One callback URL serves every store and every buyer account |
| CJ Dropshipping accepts one webhook URL per topic and account | Receives the webhook once, then forwards it to the right store |
| CJ returns the *existing* order as a success when an order number is reused | Prefixes each order number with a store code and checks every answer |
| Stores sharing an account compete for the same rate limit | One shared queue with priorities and fair sharing between stores |
| CJ allows at most 3 accounts per IP address in 24 hours | Counts the accounts, warns at the third and blocks the fourth |
| A connection drops in the middle of a purchase | Marks the order as uncertain and never resends it blindly |

## Features

- **Multi-store, multi-account.** Several AliExpress apps, buyer accounts and CJ accounts, each linked
  to the stores you choose.
- **AliExpress OAuth.** Automatic token renewal, with reminders 7, 3 and 1 day before you must reconnect.
- **CJ Dropshipping API v2.** Orders, stock, freight, tracking, balance and API points.
- **Rate-limit handling.** Purchases go first, then customers at checkout, tracking, freight, products
  and search.
- **Fewer API calls.** Product, freight and search answers are shared between stores, and identical
  requests are merged. The admin panel shows how many calls were avoided.
- **Outage cushion.** If a supplier blocks or fails, stores get a recent answer instead of an error.
  Orders, balances and old stock levels are never served this way.
- **Purchase safety.** Daily caps by store and by account, an emergency stop, and CJ sandbox mode by default.
- **Signed webhooks.** Deduplicated, forwarded to the right store and retried five times over about 15 hours.
- **Admin panel.** Orders, accounts, stores, errors, pauses and webhooks, readable on a phone. The
  interface is in French.
- **Live activity log.** Every store request, order change, webhook, alert and admin action on one
  timeline: time, store, account, duration, retries and result, with errors explained in plain words.
  Reads are kept for 15 days, everything else for 90. Search words and customer data are never recorded.
- **Built-in Cloudflare Tunnel.** Public HTTPS address without opening a port.
- **Cloudflare Access login.** The admin panel opens only through Cloudflare, and the relay checks the
  signature on every request. No password to manage.
- **Automatic updates.** New GitHub releases are installed within the hour, with rollback if the new
  version does not start.
- **Telegram alerts** (optional) for uncertain orders, low balance, reached caps and failed webhooks.
- **No configuration files.** No `.env`, no environment variables, no Redis, no Postgres. SQLite only.

## How it works

```mermaid
flowchart LR
  A[WooCommerce store A] -->|signed request| R
  B[WooCommerce store B] -->|signed request| R
  C[WooCommerce store C] -->|signed request| R
  R[SupplyHarbor<br>queue, cache, order ledger] --> AE[AliExpress Dropshipping API]
  R --> CJ[CJ Dropshipping API]
  CJ -->|webhook| R
  R -->|signed webhook| A
```

Each store sends signed HTTPS requests to SupplyHarbor. The relay adds the supplier credentials, waits
for its turn in the queue, calls AliExpress or CJ, and returns the supplier's JSON with the store's own
order numbers.

## Quick start

You need a 64-bit ARM server (for example an Oracle Cloud Ampere instance) with Docker, and a domain
managed by Cloudflare. Open Zero Trust once in your Cloudflare dashboard and pick a team name; the free
plan is enough.

```bash
git clone https://github.com/flocom/SupplyHarbor.git && cd SupplyHarbor && docker compose up -d --build
```

```bash
docker compose logs
```

The logs show a temporary address and a single-use code. Open the address, enter the code, and follow
the setup assistant:

1. Choose the permanent address. The assistant can create the Cloudflare Tunnel, the DNS record and the
   Cloudflare Access login for you, or use a tunnel you already have.
2. Enter your email. Cloudflare opens the admin panel to that address only. There is no SupplyHarbor
   password.
3. Let SupplyHarbor check the address and its protection. The temporary access then closes.
4. Add your AliExpress and CJ accounts, then your stores.

### Automatic updates

SupplyHarbor checks GitHub for a new release every hour. It verifies the SHA-256 checksum, lets running
purchases finish, copies the database and restarts in seconds. If the new version fails to start, it goes
back to the previous one. You can switch to manual updates in the settings.

To also refresh `cloudflared` and the base image, run this from time to time:

```bash
git pull && docker compose up -d --build
```

## Connect a store

SupplyHarbor was built for Encaisse, a private WooCommerce extension. Any other client can connect if it
follows the [HTTP protocol](docs/API.md): JSON requests signed with HMAC-SHA256, with a PHP example.

| Endpoint | Purpose |
| --- | --- |
| `POST /v1/aliexpress/call` | Call an allowed AliExpress Dropshipping method |
| `POST /v1/cj/call` | Call an allowed CJ Dropshipping endpoint |
| `GET /v1/status` | Accounts, queue, pauses and CJ points for the store |

The admin panel gives each store one link code containing the address, the identifier and the secret. It
is shown once and can be revoked.

## How duplicate orders are prevented

1. The purchase intent is saved **before** the supplier is called.
2. Each store, supplier and order reference can only have one order.
3. If the same reference arrives again, the saved result is returned without a new purchase.
4. An automatic retry happens only when the supplier clearly refused the call because of a rate limit.
5. After a timeout, a server error or a restart, the order becomes *uncertain*. For CJ, the relay looks
   the order up. For AliExpress, you check it and decide.

## Security and privacy

- Credentials and tokens are encrypted at rest with AES-256-GCM.
- The admin panel accepts only requests signed by your Cloudflare Access application (RS256). If you are
  locked out, a single-use code requested on the server lets you link it again.
- Customer names, addresses and phone numbers are never written to logs or stored in clear text. A
  waiting webhook is encrypted, then erased after delivery or after 7 days.
- The container is non-root with a read-only file system, and its port is bound to localhost only.
- A store can never read or change another store's orders.
- Daily SQLite backups, 7 kept. One file restores everything, so it includes the encryption key: store it
  as carefully as a password.

## FAQ

### Can I use one AliExpress app for several WooCommerce stores?

Yes. SupplyHarbor uses one OAuth callback URL for all stores, and one AliExpress app can hold several
authorized buyer accounts. Each store is linked to the buyer account you choose.

### Can several stores share one CJ Dropshipping account?

Yes. Each store has its own code, added in front of its order numbers, so two stores can both have an
order 1001. Webhooks from CJ are forwarded to the store that placed the order.

### How many WooCommerce stores can it handle?

Dozens. The test suite runs 60 stores on five supplier accounts at the same time. The real limit is the
supplier's own rate: a second AliExpress app or a higher CJ level raises it. Each store uses one account
per supplier; different stores can use different accounts.

### How does it reduce AliExpress and CJ API usage?

A product or freight answer is kept for 30 minutes and serves every store on the same account. Searches are
kept too, and CJ categories for a day. Identical requests sent at the same moment become one call. Orders and
balances are always read live.

### How many CJ Dropshipping accounts can I use on one server?

CJ allows 3 accounts per IP address in 24 hours. SupplyHarbor enforces this limit. Accounts with CJ's IP
whitelist enabled are not counted: the relay shows the server IP address to add in CJ. The relay never uses proxies to work around it.

### Does it place real orders automatically?

Not by default. A new store cannot buy anything, and CJ orders stay in sandbox mode until you enable real
mode. Paying from the CJ balance is a separate permission.

### Does it run on Intel or AMD servers?

No. The Docker image targets `linux/arm64` only.

### Do I need Redis, Postgres or a `.env` file?

No. SupplyHarbor is one Go binary with an embedded SQLite database. Everything is set up in the browser.

### Does SupplyHarbor update itself?

Yes. Installed relays pick up new GitHub releases automatically, without access to the Docker socket and
without a second container such as Watchtower.

### Can I add another dropshipping supplier?

Yes, in Go. Each supplier is a module behind a shared interface:
[`internal/supplier/supplier.go`](internal/supplier/supplier.go).

## Documentation

- [Full guide in French](README.fr.md): accounts, purchases, backup, restore, updates, troubleshooting
  and known limits
- [HTTP API protocol, in French](docs/API.md): signature, endpoints, errors, purchases and webhooks

Run the tests, which never call a real service:

```bash
go test -race ./...
```

---

SupplyHarbor is an independent project. It is not affiliated with or endorsed by AliExpress, CJ
Dropshipping, WooCommerce or Cloudflare.
