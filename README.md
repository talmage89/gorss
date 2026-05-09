# Aggregator

A self-hosted RSS aggregation backend with cross-feed deduplication and AI-assisted summarization and tagging. Single user, home server (Tailscale-only) or small GCP deployment. Frontend out of scope.

## Goal

Pull from a configured set of RSS/Atom feeds on a schedule. Deduplicate aggressively (within and across feeds). Extract full article bodies when the feed gives only excerpts. Run each new article through an LLM for summary and tags. Expose a small HTTP API over the resulting article list.

## Why custom (instead of Miniflux/FreshRSS)

Three things, no more:

1. **Cross-feed dedupe.** GUID dedupe within a feed isn't enough — the same article appears in NYT, Hacker News, weekly newsletters. URL canonicalization plus title hashing handles ~95% of cases.
2. **AI as a first-class pipeline step.** Per-article summary, tags, optional relevance ranking.
3. **Programmable filters.** "Only LLM-tagged 'rust' from the last 6 hours."

Strip these and just self-host Miniflux.

## Scope

**In**

- Feed CRUD (URLs only; metadata derived from the feed itself)
- Scheduled hourly fetch with bounded concurrency
- URL canonicalization (strip `utm_*`/`fbclid`/`ref`, lowercase host, sort query params)
- Cross-feed dedup via URL hash + soft dedup via title hash within a 7-day window
- Body extraction via readability when the feed only provides excerpts
- Background AI processing (summary + tags)
- HTTP API: list articles, mark read, filter by tag/source/read-state
- SQLite (home) or Postgres/Neon (GCP) — repository abstraction makes the swap trivial

**Out**

- Frontend (separate project)
- Authentication (Tailscale handles network access)
- OPML import/export (defer)
- Multi-user
- Push notifications

## Tech stack

| Concern         | Choice                                                                   |
| --------------- | ------------------------------------------------------------------------ |
| Language        | Go 1.22+                                                                 |
| RSS parsing     | `mmcdole/gofeed`                                                         |
| Body extraction | `go-shiori/go-readability`                                               |
| HTTP router     | `net/http` (Go 1.22 patterns); `chi` if routing grows                    |
| SQLite driver   | `modernc.org/sqlite` (pure Go, no CGo) or `mattn/go-sqlite3`             |
| Postgres driver | `jackc/pgx`                                                              |
| Migrations      | `pressly/goose`                                                          |
| LLM             | Anthropic or OpenAI SDK (adapter swappable)                              |
| Concurrency     | `golang.org/x/sync/errgroup`, std lib `context`                          |
| Logging         | `log/slog`                                                               |

## Architecture

Clean Architecture (Robert Martin, 2012). Four layers, dependency rule strictly inward. Layout, entity design, and full rationale: see [`ARCHITECTURE.md`](./ARCHITECTURE.md).

The concurrency surface lives in two places:

- **Fetch stage.** `errgroup` with a concurrency limit (~10), fans out per-feed HTTP requests on each scheduled tick. Completes in seconds.
- **AI stage.** Long-running worker pool (3–5 workers) loops over articles where `ai_status='pending'`, calls the LLM, updates the row. Runs continuously.

SQLite is opened in WAL mode with a single writer connection and separate readers — see [SQLite WAL docs](https://www.sqlite.org/wal.html).

## Phases

Each phase ships independently. Later phases only add adapters and use cases — they should not modify the domain.

1. **Skeleton.** Domain entities (`Article`, `Feed`, `CanonicalURL`), repository interfaces, in-memory repo, table-driven entity tests.
2. **Persistence.** SQLite repo, migrations, snapshot/reconstitute mapping.
3. **Fetch.** `gofeed` adapter, `FetchFeeds` use case with `errgroup`, scheduled tick.
4. **Body extraction.** Readability adapter, integrated into fetch.
5. **AI.** LLM adapter, `ProcessAI` use case with worker loop.
6. **HTTP API.** List / mark-read / filter handlers with DTOs.
7. **Postgres/Neon variant.** Second repository implementation. The real test of whether the architecture earned its overhead.

## Layout

```
/cmd/aggregator/        composition root
/internal/
    /domain/            entities + value objects + domain errors
    /usecase/           application logic + ports
    /adapter/           repos, http handlers, rss client, llm client
    /infra/             db setup, server config, env loading
```

Imports flow inward only — see `ARCHITECTURE.md` for the import matrix and verification checklist.
