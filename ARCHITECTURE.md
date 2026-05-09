# Architecture

Clean Architecture (Robert C. Martin, 2012) applied to this project. This document is the reference for layer boundaries, entity design, and the rationale behind each design decision.

## References

- Robert C. Martin, *The Clean Architecture* (2012). https://blog.cleancoder.com/uncle-bob/2012/08/13/the-clean-architecture.html
- Vaughn Vernon, *Implementing Domain-Driven Design* (2013) — for the `New` / `Reconstitute` constructor pattern referenced in the entity section.

## The dependency rule

The single rule from Martin's article:

> Source code dependencies can only point inwards. Nothing in an inner circle can know anything at all about something in an outer circle.

This is mechanically checkable through Go imports.

| Package                | May import                                            |
| ---------------------- | ----------------------------------------------------- |
| `internal/domain/...`  | only Go std lib                                       |
| `internal/usecase/...` | `internal/domain/...`                                 |
| `internal/adapter/...` | `internal/usecase/...`, `internal/domain/...`         |
| `internal/infra/...`   | everything below it                                   |
| `cmd/aggregator`       | everything (composition root)                         |

Verification:

```
grep -r "internal/adapter" internal/domain/    # must be empty
grep -r "internal/usecase" internal/domain/    # must be empty
grep -r "internal/adapter" internal/usecase/   # must be empty
```

## Layers in this project

| Layer            | Concern                                          | Examples here                                                              |
| ---------------- | ------------------------------------------------ | -------------------------------------------------------------------------- |
| Domain           | Enterprise-wide rules. Most stable.              | `Article`, `Feed`, `CanonicalURL`, dedupe rule, AI lifecycle               |
| Use case         | Application-specific rules. Orchestrate entities.| `FetchFeeds`, `ProcessAI`, `ListArticles`, `MarkRead`                      |
| Interface adapter| Convert between use case format and external.   | SQLite repos, HTTP handlers, `gofeed` wrapper, LLM client                  |
| Infrastructure   | Frameworks, drivers, glue.                       | `*sql.DB` setup, `*http.Server` config, env loading                        |

A personal aggregator is not an enterprise. Per Martin:

> If you don't have an enterprise, and are just writing a single application, then these entities are the business objects of the application.

That's the case here.

## Directory layout

```
/cmd/aggregator/
    main.go                    composition root

/internal/
    /domain/                   ENTITIES (innermost)
        article.go
        feed.go
        canonical_url.go
        ai_status.go
        errors.go
        article_test.go        no infrastructure required

    /usecase/                  USE CASES
        ports.go               interfaces required from outer layers
        fetch_feeds.go
        process_ai.go
        list_articles.go
        mark_read.go
        clock.go

    /adapter/                  INTERFACE ADAPTERS
        /repo/
            article_sqlite.go  implements usecase.ArticleRepository
            feed_sqlite.go
        /http/
            articles_handler.go
            router.go
            dto.go             JSON DTOs (not entities)
        /rss/
            gofeed_fetcher.go
        /llm/
            anthropic.go

    /infra/                    FRAMEWORKS & DRIVERS
        /sqlite/
            connect.go
            migrations/
        /server/
            server.go
        /config/

go.mod
```

## Common failure modes

Three patterns to actively avoid:

**1. Anemic entities.** The entity is a struct with public fields and zero methods; rules live in a "service" layer. This is a transaction script with extra folders. The entity here must enforce its own invariants.

**2. Entities doubling as ORM rows.** `gorm:"primaryKey"`, `json:"title"`, `sql.NullString`. The dependency rule is broken on first compile — the entity now references the database driver and the JSON encoder, both of which are framework concerns from the outermost layer.

**3. Pass-through use cases.** A use case whose body is `return r.repo.Find(...)` with no logic in between. If there's no orchestration, the rules have leaked into handlers or repos.

---

# The domain layer

This is where the design decisions matter most, so it gets the most depth.

## What belongs here

Three kinds of things, in order of weight:

1. **Entities** — objects with identity that change over time. `Article`, `Feed`. They have an ID, they mutate (mark read, attach summary), and equality is by ID, not by value.
2. **Value objects** — immutable, identity-less, equality by value. `CanonicalURL`, `AIStatus`. Two `CanonicalURL` instances with the same string are interchangeable. (Martin doesn't use the DDD term "value object," but the distinction is consistent with his model and useful in practice.)
3. **Domain errors** — sentinel errors for outer layers to recognize and react to.

Nothing else. No interfaces (those live in `usecase`), no logging, no clock, no HTTP, no SQL, no `time.Now()`.

## The Article entity

```go
// internal/domain/article.go
package domain

import (
    "fmt"
    "time"
)

// ArticleID is a typed identifier. Wrapping the primitive prevents accidentally
// passing a FeedID where an ArticleID is expected — the compiler catches it.
type ArticleID int64

// Article is an entity. It has identity (ID), a lifecycle (mark read,
// attach AI results), and enforces its own invariants.
//
// All fields are unexported. Mutation happens through methods that
// keep invariants intact. Read access happens through getters.
//
// Note what is NOT here: json tags, sql tags, *sql.DB, context.Context,
// loggers, or any reference to outer layers.
type Article struct {
    id          ArticleID
    feedID      FeedID
    guid        string
    url         CanonicalURL
    title       string
    body        string
    publishedAt time.Time
    fetchedAt   time.Time

    aiStatus  AIStatus
    aiSummary string
    aiTags    []string

    readAt *time.Time // nil = unread
}

// NewArticle is the only way to construct a valid Article. It enforces
// invariants at the boundary so no Article in the system is ever invalid.
//
// `now` is injected rather than calling time.Now() because:
//   (a) the entity must be deterministic for tests
//   (b) "when was this fetched" is information the use case has, not the entity
func NewArticle(
    feedID FeedID,
    guid string,
    rawURL string,
    title string,
    publishedAt time.Time,
    now time.Time,
) (*Article, error) {
    if feedID == 0 {
        return nil, fmt.Errorf("article: %w", ErrMissingFeedID)
    }
    if guid == "" {
        return nil, fmt.Errorf("article: %w", ErrMissingGUID)
    }
    if title == "" {
        return nil, fmt.Errorf("article: %w", ErrMissingTitle)
    }
    canonical, err := NewCanonicalURL(rawURL)
    if err != nil {
        return nil, fmt.Errorf("article: %w", err)
    }
    return &Article{
        feedID:      feedID,
        guid:        guid,
        url:         canonical,
        title:       title,
        publishedAt: publishedAt,
        fetchedAt:   now,
        aiStatus:    AIStatusPending,
    }, nil
}

// Reconstitute rebuilds an Article from persisted state. Used by the
// repository when loading from the database. It SKIPS validation
// because it trusts the data — the data was valid when Saved.
//
// This is a separate constructor on purpose. NewArticle is for new
// articles entering the system; Reconstitute is for ones already in it.
// Mixing them leads to "I can't load without a fake URL" pain.
func Reconstitute(s ArticleSnapshot) *Article {
    return &Article{
        id:          s.ID,
        feedID:      s.FeedID,
        guid:        s.GUID,
        url:         CanonicalURL{normalized: s.CanonicalURL}, // trusted
        title:       s.Title,
        body:        s.Body,
        publishedAt: s.PublishedAt,
        fetchedAt:   s.FetchedAt,
        aiStatus:    s.AIStatus,
        aiSummary:   s.AISummary,
        aiTags:      s.AITags,
        readAt:      s.ReadAt,
    }
}

// ── Behaviors ──────────────────────────────────────────────────────────

// AssignID is called by the repository after a successful insert.
// It panics if called twice — assigning an ID twice is a bug, not an error.
func (a *Article) AssignID(id ArticleID) {
    if a.id != 0 {
        panic("domain: Article.AssignID called on already-persisted article")
    }
    a.id = id
}

// MarkRead is idempotent. Reading an already-read article does nothing.
// It's a query about state plus a state change — the entity owns both.
func (a *Article) MarkRead(at time.Time) {
    if a.readAt != nil {
        return
    }
    a.readAt = &at
}

// AttachAISummary enforces "AI processing happens at most once per success."
// Trying to attach twice is a domain error, not a panic — the use case
// can recover (e.g., log and skip).
func (a *Article) AttachAISummary(summary string, tags []string) error {
    if a.aiStatus == AIStatusDone {
        return ErrAIAlreadyProcessed
    }
    if summary == "" {
        return ErrEmptySummary
    }
    a.aiSummary = summary
    a.aiTags = append([]string(nil), tags...) // defensive copy
    a.aiStatus = AIStatusDone
    return nil
}

// MarkAIFailed is the terminal failure state. Distinct from Pending so
// the AI worker knows not to retry forever.
func (a *Article) MarkAIFailed() {
    a.aiStatus = AIStatusFailed
}

// SetBody is set-once. The body is set during fetch and never overwritten.
func (a *Article) SetBody(body string) error {
    if a.body != "" {
        return ErrBodyAlreadySet
    }
    a.body = body
    return nil
}

// IsDuplicateOf encodes the cross-feed dedupe rule.
// The rule lives HERE, in the entity, because it's a fact about
// articles, not about a particular use case or database query.
func (a *Article) IsDuplicateOf(other *Article) bool {
    if a.url.Hash() == other.url.Hash() {
        return true
    }
    if a.titleHash() == other.titleHash() {
        delta := a.publishedAt.Sub(other.publishedAt)
        if delta < 0 {
            delta = -delta
        }
        return delta < 7*24*time.Hour
    }
    return false
}

// ── Getters (no setters) ───────────────────────────────────────────────

func (a *Article) ID() ArticleID          { return a.id }
func (a *Article) FeedID() FeedID         { return a.feedID }
func (a *Article) Title() string          { return a.title }
func (a *Article) URL() CanonicalURL      { return a.url }
func (a *Article) URLHash() string        { return a.url.Hash() }
func (a *Article) PublishedAt() time.Time { return a.publishedAt }
func (a *Article) AIStatus() AIStatus     { return a.aiStatus }
func (a *Article) IsRead() bool           { return a.readAt != nil }
// ... and so on
```

## Why these specific design decisions

**Private fields, public methods.** The entity owns its state. Outer layers can read via getters, mutate via behaviors. They cannot directly assign `article.aiStatus = "done"` and skip the invariant check. This is what makes the entity a real enforcer of rules, not a transport struct.

**Two constructors: `New` and `Reconstitute`.** This is the single most useful trick for Clean Architecture entities, and most tutorials skip it.

- `NewArticle` validates because new articles entering the system can be wrong.
- `Reconstitute` trusts because already-persisted articles were validated at insertion time.

Without this split, repositories end up fabricating placeholder values to pass validation when loading rows. The pattern composes cleanly with Clean Architecture even though it originates in DDD literature.

**`AssignID` panics, `AttachAISummary` returns an error.** Different categories of failure. Calling `AssignID` twice is a programming bug — it should crash loudly during development. Calling `AttachAISummary` twice could be a race or replay — recoverable, so it's an error.

**Time injected.** `now` comes in as a parameter. The entity has no clock. Tests pass `time.Date(...)` and assert exactly. The use case obtains `now` from a `Clock` interface (defined in the use case layer).

**Defensive slice copies.** `append([]string(nil), tags...)` ensures the caller can't retain a reference and mutate the entity's internal state from outside.

## Snapshots cross the persistence boundary

```go
// ArticleSnapshot is a plain data structure used by the repository
// to read state out (for inserts) and pass state in (for Reconstitute).
// It is NOT the entity. It has no methods. It has no invariants.
//
// This is the "simple data structure" Martin describes as the
// thing that crosses circle boundaries.
type ArticleSnapshot struct {
    ID           ArticleID
    FeedID       FeedID
    GUID         string
    CanonicalURL string
    Title        string
    Body         string
    PublishedAt  time.Time
    FetchedAt    time.Time
    AIStatus     AIStatus
    AISummary    string
    AITags       []string
    ReadAt       *time.Time
}

// Snapshot exposes state for persistence WITHOUT exposing mutators.
// The repository can read this and write to SQL columns;
// it can't reach in and break invariants.
func (a *Article) Snapshot() ArticleSnapshot {
    var tags []string
    if len(a.aiTags) > 0 {
        tags = append([]string(nil), a.aiTags...)
    }
    return ArticleSnapshot{
        ID:           a.id,
        FeedID:       a.feedID,
        GUID:         a.guid,
        CanonicalURL: a.url.String(),
        Title:        a.title,
        Body:         a.body,
        PublishedAt:  a.publishedAt,
        FetchedAt:    a.fetchedAt,
        AIStatus:     a.aiStatus,
        AISummary:    a.aiSummary,
        AITags:       tags,
        ReadAt:       a.readAt,
    }
}
```

This is Martin's "data crossing boundaries" rule applied to persistence:

> We don't want to cheat and pass *Entities* or Database rows. We don't want the data structures to have any kind of dependency that violates The Dependency Rule.

The same rule applies at the HTTP boundary — see DTOs below.

## Value objects: `CanonicalURL`

```go
// internal/domain/canonical_url.go
package domain

import (
    "crypto/sha256"
    "encoding/hex"
    "net/url"
    "strings"
)

type CanonicalURL struct {
    normalized string // immutable once set
}

func NewCanonicalURL(raw string) (CanonicalURL, error) {
    u, err := url.Parse(strings.TrimSpace(raw))
    if err != nil || u.Host == "" {
        return CanonicalURL{}, ErrInvalidURL
    }
    u.Host = strings.ToLower(u.Host)
    u.Fragment = ""
    q := u.Query()
    for k := range q {
        lower := strings.ToLower(k)
        if strings.HasPrefix(lower, "utm_") || lower == "fbclid" || lower == "ref" {
            q.Del(k)
        }
    }
    u.RawQuery = q.Encode() // sorts alphabetically
    return CanonicalURL{normalized: u.String()}, nil
}

func (c CanonicalURL) String() string { return c.normalized }
func (c CanonicalURL) Hash() string {
    sum := sha256.Sum256([]byte(c.normalized))
    return hex.EncodeToString(sum[:])
}
```

Immutable, by-value, no setters, no methods that mutate. Two `CanonicalURL`s with the same `normalized` are equal — that's the value-object property. The canonicalization rule lives here, in the domain, because "what counts as the same URL" is a business decision, not a database decision.

URL normalization rules follow [RFC 3986 §6](https://www.rfc-editor.org/rfc/rfc3986#section-6).

## Domain errors

```go
// internal/domain/errors.go
package domain

import "errors"

var (
    ErrMissingFeedID      = errors.New("missing feed id")
    ErrMissingGUID        = errors.New("missing guid")
    ErrMissingTitle       = errors.New("missing title")
    ErrInvalidURL         = errors.New("invalid url")
    ErrAIAlreadyProcessed = errors.New("ai already processed")
    ErrEmptySummary       = errors.New("empty summary")
    ErrBodyAlreadySet     = errors.New("body already set")
)
```

Outer layers use `errors.Is(err, domain.ErrAIAlreadyProcessed)` to react.

## Tests

Domain tests use no database, no HTTP, no fixtures, no mocks:

```go
// internal/domain/article_test.go
package domain_test

import (
    "errors"
    "testing"
    "time"

    "github.com/you/aggregator/internal/domain"
)

func TestArticle_AttachAISummary_RejectsDoubleProcessing(t *testing.T) {
    now := time.Date(2026, 5, 9, 12, 0, 0, 0, time.UTC)
    a, err := domain.NewArticle(1, "guid-1", "https://example.com/post", "Hello", now, now)
    if err != nil {
        t.Fatal(err)
    }
    if err := a.AttachAISummary("a summary", []string{"tag1"}); err != nil {
        t.Fatal(err)
    }
    err = a.AttachAISummary("another", nil)
    if !errors.Is(err, domain.ErrAIAlreadyProcessed) {
        t.Fatalf("expected ErrAIAlreadyProcessed, got %v", err)
    }
}
```

This is the second item on Martin's list of what the architecture produces:

> Testable. The business rules can be tested without the UI, Database, Web Server, or any other external element.

If domain tests need a fixture file or a mock, the entity is doing too little or the test is doing too much.

---

# The use case layer

## Ports

Use case interfaces are defined here, in the layer that uses them, per the Dependency Inversion Principle. Adapter implementations satisfy them implicitly via Go's structural typing.

```go
// internal/usecase/ports.go
package usecase

import (
    "context"
    "time"

    "github.com/you/aggregator/internal/domain"
)

type ArticleRepository interface {
    Save(ctx context.Context, a *domain.Article) error
    FindByURLHash(ctx context.Context, hash string) (*domain.Article, error)
    ListPendingAI(ctx context.Context, limit int) ([]*domain.Article, error)
}

type FeedRepository interface {
    ListAll(ctx context.Context) ([]*domain.Feed, error)
    Save(ctx context.Context, f *domain.Feed) error
}

// FeedFetcher is the port for "go get items from a feed URL."
// Implemented in adapter/rss with gofeed.
type FeedFetcher interface {
    Fetch(ctx context.Context, feedURL string) ([]FetchedItem, error)
}

// FetchedItem is a DTO crossing the adapter→usecase boundary.
// Not an entity. Not a domain type. Just data.
type FetchedItem struct {
    GUID        string
    URL         string
    Title       string
    Body        string
    PublishedAt time.Time
}

type AISummarizer interface {
    Summarize(ctx context.Context, title, body string) (summary string, tags []string, err error)
}

type Clock interface {
    Now() time.Time
}
```

## Example: `FetchFeeds`

```go
// internal/usecase/fetch_feeds.go
package usecase

import (
    "context"
    "log/slog"

    "github.com/you/aggregator/internal/domain"
    "golang.org/x/sync/errgroup"
)

type FetchFeeds struct {
    feeds       FeedRepository
    articles    ArticleRepository
    fetcher     FeedFetcher
    clock       Clock
    log         *slog.Logger
    concurrency int
}

func (u *FetchFeeds) Execute(ctx context.Context) error {
    feeds, err := u.feeds.ListAll(ctx)
    if err != nil {
        return err
    }

    g, gctx := errgroup.WithContext(ctx)
    g.SetLimit(u.concurrency)
    for _, f := range feeds {
        f := f
        g.Go(func() error { return u.fetchOne(gctx, f) })
    }
    return g.Wait()
}

func (u *FetchFeeds) fetchOne(ctx context.Context, f *domain.Feed) error {
    items, err := u.fetcher.Fetch(ctx, f.URL())
    if err != nil {
        u.log.Warn("fetch failed", "feed", f.URL(), "err", err)
        return nil // one bad feed shouldn't fail the run
    }
    for _, item := range items {
        a, err := domain.NewArticle(f.ID(), item.GUID, item.URL, item.Title, item.PublishedAt, u.clock.Now())
        if err != nil {
            u.log.Warn("invalid item", "feed", f.URL(), "err", err)
            continue
        }
        existing, err := u.articles.FindByURLHash(ctx, a.URLHash())
        if err != nil {
            return err
        }
        if existing != nil {
            continue
        }
        if err := a.SetBody(item.Body); err != nil {
            return err
        }
        if err := u.articles.Save(ctx, a); err != nil {
            return err
        }
    }
    f.RecordFetch(u.clock.Now())
    return u.feeds.Save(ctx, f)
}
```

The use case orchestrates entities and ports. It contains application-specific policy: "fan out per feed, dedupe by URL hash, skip duplicates, save new ones, update feed timestamp." None of that is in the entity (because it's not enterprise-wide), and none is in the adapters (because it's policy, not mechanism).

---

# The adapter layer

## Repository

```go
// internal/adapter/repo/article_sqlite.go
package repo

import (
    "context"
    "database/sql"
    "encoding/json"
    "errors"

    "github.com/you/aggregator/internal/domain"
    "github.com/you/aggregator/internal/usecase"
)

type ArticleSQLite struct {
    db *sql.DB
}

// Compile-time check that ArticleSQLite implements the use case port.
var _ usecase.ArticleRepository = (*ArticleSQLite)(nil)

func (r *ArticleSQLite) Save(ctx context.Context, a *domain.Article) error {
    s := a.Snapshot() // entity → plain struct
    tagsJSON, _ := json.Marshal(s.AITags)
    res, err := r.db.ExecContext(ctx, `
        INSERT INTO articles (feed_id, guid, canonical_url, url_hash, title, body,
                              published_at, fetched_at, ai_status, ai_summary, ai_tags, read_at)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
        s.FeedID, s.GUID, s.CanonicalURL, hashOf(s.CanonicalURL),
        s.Title, s.Body, s.PublishedAt, s.FetchedAt, s.AIStatus,
        s.AISummary, tagsJSON, s.ReadAt,
    )
    if err != nil {
        return err
    }
    id, _ := res.LastInsertId()
    if s.ID == 0 {
        a.AssignID(domain.ArticleID(id))
    }
    return nil
}

func (r *ArticleSQLite) FindByURLHash(ctx context.Context, hash string) (*domain.Article, error) {
    var s domain.ArticleSnapshot
    var tagsJSON []byte
    err := r.db.QueryRowContext(ctx, `
        SELECT id, feed_id, guid, canonical_url, title, body, published_at, fetched_at,
               ai_status, ai_summary, ai_tags, read_at
        FROM articles WHERE url_hash = ?`, hash,
    ).Scan(&s.ID, &s.FeedID, &s.GUID, &s.CanonicalURL, &s.Title, &s.Body,
        &s.PublishedAt, &s.FetchedAt, &s.AIStatus, &s.AISummary, &tagsJSON, &s.ReadAt)
    if errors.Is(err, sql.ErrNoRows) {
        return nil, nil
    }
    if err != nil {
        return nil, err
    }
    _ = json.Unmarshal(tagsJSON, &s.AITags)
    return domain.Reconstitute(s), nil
}
```

The repository sees both the entity (calls `Snapshot()` / `Reconstitute()`) and SQL. It is the place where the two worlds meet. SQL never appears inside the entity; entity invariants never appear inside SQL.

The `var _ usecase.ArticleRepository = (*ArticleSQLite)(nil)` line is a compile-time assertion that the type satisfies the port — useful when method signatures drift.

## HTTP DTOs

```go
// internal/adapter/http/dto.go
package http

import "time"

// ArticleDTO is what crosses the HTTP boundary. Distinct from
// domain.Article. It has json tags. It's flat. It can change shape
// (add fields for UI display) without touching the entity.
type ArticleDTO struct {
    ID          int64     `json:"id"`
    Title       string    `json:"title"`
    URL         string    `json:"url"`
    Source      string    `json:"source"`
    PublishedAt time.Time `json:"published_at"`
    Summary     string    `json:"summary,omitempty"`
    Tags        []string  `json:"tags,omitempty"`
    Read        bool      `json:"read"`
}
```

This is the second place Martin's "data crossing boundaries" rule applies. The handler never marshals a `*domain.Article` to JSON. It builds a DTO from the entity. New API fields change the DTO, never the entity.

---

# Composition root

```go
// cmd/aggregator/main.go
func main() {
    db := infra_sqlite.MustOpen("aggregator.db")
    defer db.Close()

    articleRepo := repo.NewArticleSQLite(db)
    feedRepo := repo.NewFeedSQLite(db)
    fetcher := rss.NewGoFeedFetcher()
    summarizer := llm.NewAnthropic(os.Getenv("ANTHROPIC_API_KEY"))
    clock := infra.RealClock{}

    fetchFeeds := usecase.NewFetchFeeds(feedRepo, articleRepo, fetcher, clock, logger, 10)
    processAI := usecase.NewProcessAI(articleRepo, summarizer, clock, logger, 4)
    listArticles := usecase.NewListArticles(articleRepo)
    markRead := usecase.NewMarkRead(articleRepo, clock)

    handler := http_adapter.NewRouter(listArticles, markRead)
    // ... start server, schedule fetchFeeds and processAI goroutines, etc.
}
```

The composition root is the only place that knows the full graph. Every other file talks through interfaces.

---

# Verification checklist

When in doubt, walk this list:

1. `grep -r "database/sql\|encoding/json\|net/http\|gofeed\|anthropic\|openai" internal/domain/` — must be empty.
2. `go test ./internal/domain/...` with no DB running — must pass.
3. Open an entity. Are there public fields? Are there setters for every field? If yes, the entity is anemic — its rules live elsewhere.
4. Open a use case. Does it have any logic, or is it `return r.repo.Find(...)`? If passthrough, you don't have a use case — you have a method rename.
5. `grep -r "domain\." internal/adapter/http/handlers*.go` — entities should not be marshaled to JSON.
6. Two constructors per entity (`New` validates, `Reconstitute` trusts)?
7. Compile-time interface assertions in adapter implementations (`var _ usecase.X = (*Y)(nil)`)?

# Closing pragmatic note

The architecture earns its overhead when two conditions hold: the domain has real rules, and components swap. The first happens here through dedupe, AI lifecycle, read state, and URL canonicalization. The second is the explicit plan: SQLite ↔ Postgres/Neon and Anthropic ↔ OpenAI swaps as the project moves between home and cloud, between providers.

If a layer ever feels like ceremony with no payoff, that's a real signal — not every project needs every layer, and not every project needs Clean Architecture. The pattern is supposed to *earn* its overhead through the swaps it enables and the rules it protects.
