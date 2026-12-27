// Package social is posting to every social account you own, now or on a schedule.
//
// An org's connected channels (X, Facebook, Instagram, LinkedIn, TikTok,
// YouTube, Threads, Bluesky, Mastodon, and Hanzo CMS) and the posts it publishes
// or schedules to them.
//
// Two entities. A channel/account is a connected social or publishing target, and
// a post is content published or scheduled to one or more channels. Scheduling is
// not a third entity — it is a post with Status=="scheduled" carrying a future
// ScheduleAt.
//
// ONE PUBLISH AND SCHEDULE LIFECYCLE. This app is the only place a post is published or
// scheduled, for every org, whatever surface made it: /v1/post, /v1/social/posts, the
// social_post_* plane ops, and apps/content's distribution, which asks social over the
// plane (social_post_create with an idempotency key) instead of calling a social API of
// its own. A post exists once, here.
//
//	draft → scheduled → (publishing) → published
//	                                 ↘ failed (retryable) | rejected (edit to retry)
//
// A caller sets draft or scheduled, nothing else. published, submitted, failed and
// rejected are the provider's answer: published when the network answered with the
// live post, failed when nothing went out (a missing, expired or refused credential
// included), rejected when the provider refused this post. A 2xx that names no post
// is a failure, never published.
//
// Repeats are safe: a create carrying an idempotencyKey the org already used returns
// that post and sends nothing; a post that has gone out cannot be edited back onto the
// schedule; the publish claim (store.ClaimForPublish + in-process single-flight) lets
// at most one caller send a post.
//
// Scheduling is 100% event/timer-driven with zero polling loops: when hanzoai/tasks
// (/v1/tasks) is wired, each scheduled post enqueues one exact durable one-shot timer
// workflow keyed by `social-publish:<org>:<postID>:<scheduledAt>`; in standalone/unit
// mode with no external tasks engine, a single exact time.AfterFunc wake timer arms
// strictly to the earliest upcoming scheduled_at.
//
// The publish edge (publish.go) is native across every org: every connected account
// publishes through apps/provider using the OAuth token or credential sealed in Hanzo
// KMS for that org. An org with no deployment or sealed app credentials gets an
// itemized 503, never a fake success. A claimed attempt runs to its answer even if
// the caller gives up, so an answer is never lost and a taken post never reset to
// retryable.
//
// Tenant isolation is enforced SERVER-SIDE on every request: the org is
// principal.Acting(ctx) — minted from the VALIDATED bearer owner claim (HIP-0026) —
// and NEVER a client-supplied header. Every store query filters WHERE org=?, so one
// tenant can never read or mutate another's data.
//
// Surface (all org-scoped; /v1 only):
//
//	GET    /v1/post                      list posts (?status=&channel=&accountId=&group=)
//	POST   /v1/post                      create, schedule, or immediately publish a post (201)
//	GET    /v1/post/channels             list connected publishing channels
//	GET    /v1/post/:id                  post detail
//	PUT    /v1/post/:id                  replace a post
//	PATCH  /v1/post/:id                  partially update or reschedule a post
//	DELETE /v1/post/:id                  delete a post
//	POST   /v1/post/:id/publish          publish a post now
//	GET    /v1/post/:id/analytics        delivery metadata and metrics for a post
//	GET    /v1/channel                   list connected channels (?provider=&group=)
//	GET    /v1/channel/groups            list employee and brand channel groups
//	GET    /v1/channel/providers         publish-readiness per network (+ missing creds)
//	POST   /v1/channel/connect           start OAuth or connect a credentialed channel
//	GET    /v1/channel/:id               channel detail
//	PUT    /v1/channel/:id               update a channel
//	PUT    /v1/channel/:id/group         assign or clear a channel group
//	DELETE /v1/channel/:id               disconnect a channel
//	GET    /v1/channel/:id/analytics     delivery counts and metrics for a channel
//	GET    /v1/social/summary            per-org roll-up (posts/scheduled/published/accounts)
//	GET    /v1/social/providers          publish-readiness per network (+ missing creds)
//	GET    /v1/social/credentials        list org-sealed provider apps
//	PUT    /v1/social/credentials        save or clear org-sealed provider apps
//	GET    /v1/social/accounts           list accounts (?provider=)      -> {data:[…]}
//	POST   /v1/social/accounts           connect an account              -> socialAccount (201)
//	GET    /v1/social/accounts/:id       account detail                  -> socialAccount
//	PUT    /v1/social/accounts/:id       update an account               -> socialAccount
//	DELETE /v1/social/accounts/:id       disconnect an account
//	GET    /v1/social/posts              list posts (?status=)           -> {data:[…]}
//	POST   /v1/social/posts              create/schedule a post          -> socialPost (201)
//	GET    /v1/social/posts/:id          post detail                     -> socialPost
//	PUT    /v1/social/posts/:id          update a post                   -> socialPost
//	DELETE /v1/social/posts/:id          delete a post
//	POST   /v1/social/posts/:id/publish  publish a post now              -> socialPost
//
// serve.go auto-registers GET /v1/social/health (this subsystem does not set
// OwnsHealth, so the generic always-ok liveness route serves it).
package social
