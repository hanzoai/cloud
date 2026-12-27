# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package search

struct Category {
    Owner   text        @0
    ID      text        @8
    Label   text        @16
    Summary text        @24
    Order   i64         @32
    Brands  list<text>  @40
    Taxa    list<bytes> @48
}

struct Fusion {
    Status   text        @0
    Mode     text        @8
    Hits     list<bytes> @16
    Backends list<bytes> @24
    TookMS   i64         @32
}

struct Report {
    Answer    text        @0
    Sources   list<bytes> @8
    FollowUps list<text>  @16
    Mode      text        @24
    Model     text        @32
}

struct Request {
    Query    text       @0
    Mode     text       @8
    Project  text       @16
    DocTypes list<text> @24
    Index    text       @32
    Limit    i64        @40
    Offset   i64        @48
}

struct Taxon {
    Owner       text       @0
    ID          text       @8
    Name        text       @16
    Description text       @24
    Category    text       @32
    Tags        list<text> @40
    Icon        text       @48
    Route       text       @56
    Href        text       @64
    Brands      list<text> @72
    Order       i64        @80
    Published   bool       @88
}

struct Taxonomy {
    Categories list<bytes> @0
}

struct browseQuery {
    Q         text @0
    Org       text @8
    Kind      text @16
    Origin    text @24
    Archetype text @32
    Language  text @40
    Template  text @48
    Forkable  text @56
    Limit     text @64
    Offset    text @72
}

struct categoryIn {
    ID      text       @0
    Label   text       @8
    Summary text       @16
    Order   i64        @24
    Brands  list<text> @32
}

struct deleted {
    Deleted text @0
}

struct idIn {
    ID text @0
}

struct readIn {
    Brand text @0
}

struct searchIndexList {
    Indexes list<bytes> @0
}

struct searchStats {
    TotalDocuments i64         @0
    TotalSearches  i64         @8
    TotalSessions  i64         @16
    SearchesPerDay list<bytes> @24
}

struct seoAuditIn {
    URL text @0
}

struct seoBacklinkIn {
    Target text @0
}

struct seoBacklinkOut {
    Target    text @0
    Rank      i64  @8
    Backlinks i64  @16
    Domains   i64  @24
    Pages     i64  @32
    Broken    i64  @40
    Spam      i64  @48
    FirstSeen text @56
    Cost      text @64
}

struct seoCompetitorIn {
    Keywords list<text> @0
    Location i64        @8
    Language text       @16
    Limit    i64        @24
}

struct seoCompetitorOut {
    Competitors list<bytes> @0
    Total       i64         @8
    Cost        text        @16
}

struct seoIdeaIn {
    Keywords list<text> @0
    Location i64        @8
    Language text       @16
    Limit    i64        @24
}

struct seoIdeaOut {
    Keywords list<bytes> @0
    Total    i64         @8
    Cost     text        @16
}

struct seoKeywordIn {
    Keywords list<text> @0
    Location i64        @8
    Language text       @16
}

struct seoKeywordOut {
    Keywords list<bytes> @0
    Cost     text        @8
}

struct seoRankIn {
    Domain   text @0
    Location i64  @8
    Language text @16
    Limit    i64  @24
}

struct seoRankOut {
    Rankings list<bytes> @0
    Total    i64         @8
    Cost     text        @16
}

struct seoRateOut {
    Rates list<bytes> @0
}

struct taxonIn {
    ID          text       @0
    Name        text       @8
    Description text       @16
    Category    text       @24
    Tags        list<text> @32
    Icon        text       @40
    Route       text       @48
    Href        text       @56
    Brands      list<text> @64
    Order       i64        @72
    Published   list<bool> @80
}

struct webQuestion {
    Q          text       @0
    Mode       text       @8
    Sources    list<text> @16
    Language   text       @24
    MaxSources i64        @32
}

interface search {
    # Removes one empty category. A category that still has taxa
    # filed under it is refused with 409 and a count: deleting the label off a group
    # must never silently take the products wearing it, and the alternative — orphan
    # rows naming a category that no longer exists — is a catalogue that cannot be
    # rendered. Move or delete its taxa first. An id no category holds is a 404.
    delete_taxonomy_categories_by_id(req: idIn) returns (rep: deleted)
    # Removes one product from the catalogue. An id no taxon holds is a
    # 404. To take a product out of view without losing what was written about it, set
    # `published` to false instead.
    delete_taxonomy_taxa_by_id(req: idIn) returns (rep: deleted)
    # Lists the search indexes with their document counts and timestamps.
    # It reads the in-cluster Meilisearch service and reshapes its /stats and
    # /indexes replies into the rows the console's Search panel renders. The read is
    # degrade-friendly by design: an unreachable Meilisearch answers 200 with an
    # EMPTY list, so the panel shows an honest empty state instead of an error.
    # createdAt falls back to now and lastIndexedAt to null when the index list is
    # unavailable.
    get_admin_search_indexes() returns (rep: searchIndexList)
    # Totals the documents across every search index.
    # totalDocuments is summed from Meilisearch's own per-index counts. The other
    # three fields are structurally zero rather than estimated: Meilisearch keeps no
    # query-history counters, so searches, sessions and the per-day series are not
    # derivable from the index and this surface reports the honest zero instead of a
    # fabricated number. An unreachable Meilisearch answers 200 with all zeros.
    get_admin_search_stats() returns (rep: searchStats)
    # Returns the product catalogue as this caller sees it: the PLATFORM
    # catalogue — Hanzo's own products, the part that is true for everyone — plus the
    # caller's own org's rows, every category in display order and each carrying the
    # products filed under it in theirs. Another customer's rows are never in it. It
    # is readable signed out, and a signed-out visitor gets the platform catalogue
    # alone, which is what the marketing landing renders from.
    # Where the caller's org and the platform hold the same id, the caller's own row
    # is the one served. That rule exists because ids are unique per ORG and not
    # globally — two customers may each have a "crm", and refusing the second would
    # tell one of them the other exists — so a collision with the platform is possible
    # by construction and something has to win deterministically. Yours does: your own
    # catalogue is the one you edited.
    # `?brand=` narrows it the way a brand's own console does: only the categories
    # that brand admits, and within them only the taxa scoped to it. An unpublished
    # row is served only to whoever may edit it — a SuperAdmin for the platform's, an
    # org admin for their own — so a product can be staged before anyone sees it
    # without becoming invisible to the person staging it.
    get_taxonomy(req: readIn) returns (rep: Taxonomy)
    # Creates or replaces one category and returns it as stored. The id in
    # the URL is the one it is filed under whatever the body says, so a category can
    # never be written under a name it was not addressed by — which also makes create
    # and replace the same act, and is why there is no POST beside this.
    # Platform SuperAdmin only: one catalogue serves every tenant, so an org admin who
    # could rename a category would rename it for all of them.
    put_taxonomy_categories_by_id(req: categoryIn) returns (rep: Category)
    # Creates or replaces one product and returns it as stored. The id in the
    # URL is the one it is filed under whatever the body says. The category must
    # already exist — a taxon naming a category that does not is refused with 400
    # rather than stored where nothing can render it.
    # A taxon opens exactly one way: `route` for a product the console renders
    # itself, or `href` for one that genuinely lives at its own domain. Giving both,
    # or neither, is refused.
    # Platform SuperAdmin only.
    put_taxonomy_taxa_by_id(req: taxonIn) returns (rep: Taxon)
    # Researches a question on the live web and answers it with its
    # sources cited.
    # This is the DEEP one. It plans the question into topics, runs several web
    # searches, FETCHES AND READS the pages it finds, ranks them, and writes a
    # grounded answer with inline markdown citations. Use it for anything that needs
    # evidence, comparison or current fact — "what changed in X", "compare A and B",
    # "is this claim true". For a plain list of links, use search_web instead; for
    # one page you already have the URL of, use read_page.
    # `mode` buys depth: `search` is a single fast pass, `news` biases to recency,
    # `research` plans and iterates, `deep` surveys widest. `sources` narrows the
    # evidence to `web`, `news`, `academic`, `github`, `reddit` or `x` — each becomes
    # a site-scoped search, which is how this reaches X/Twitter posts.
    # EVERY CITATION IS A PAGE THIS CALL FETCHED. That is a property of the text and
    # not an instruction to the model: each source is fenced with a per-request nonce
    # so a crawled page cannot print itself a source number, and every markdown link
    # in the answer is checked against the gathered set before it is returned. So a
    # link in `answer` always appears in `sources`, and a page that was not read
    # cannot be cited.
    # It is BOUNDED and it degrades rather than failing: a mode's rounds, wall clock
    # and token ceiling all cap it, and a search that finds little or a page that
    # will not load yields a thinner answer, never an error. A validated principal is
    # required, and the answer is billed once to that principal's org.
    research_web(req: webQuestion) returns (rep: Report)
    # Is the typed op behind POST /v1/search. It does exactly two things the
    # in-process entry point must not do: resolve the tenant from the validated
    # principal, and refuse when there is none. Everything else is ForOrg.
    search(req: Request) returns (rep: Fusion)
    # Summarises who links to a target.
    # It returns the authority score, how many links point at it and from how many
    # distinct sites, how many of those are broken, and how much of the profile reads
    # as spam. Distinct sites is the number to read: a thousand links from one domain
    # is one endorsement, and a profile that grew fast in links and not in domains is
    # usually a profile somebody bought.
    # The target can be a whole domain, a subdomain, or one page URL — the summary is
    # scoped to whatever is named. It is priced per request, so a domain with ten
    # million links costs the same as one with ten.
    seoBacklink(req: seoBacklinkIn) returns (rep: seoBacklinkOut)
    # Names the domains that place for the same phrases.
    # Given a set of phrases it returns the sites that appear across them, with each
    # one's average position, how many of the phrases it places for, its share of the
    # available attention and the visits that earns. It answers "who am I actually up
    # against here", which is a different question from "who do I think my competitors
    # are" and frequently a different answer.
    # Pair it with seoRank: this says who is in the race, seoRank says where any one of
    # them finishes. It is priced per row, so Limit decides the cost.
    seoCompetitor(req: seoCompetitorIn) returns (rep: seoCompetitorOut)
    # Grows a seed phrase into the phrases nobody named yet.
    # It takes phrases you have and returns phrases in the same category that you do
    # not — relevant rather than merely containing the seed — each with its search
    # volume, click cost, competition and how hard its first page is to reach. This is
    # where a keyword list comes FROM; seoKeyword is where a list you already have gets
    # measured.
    # It is priced per row, so Limit is the knob that decides what the call costs.
    # Total says how many more there were.
    seoIdea(req: seoIdeaIn) returns (rep: seoIdeaOut)
    # Measures phrases the caller already has.
    # It answers, for each phrase named, how many people search it in a month, what an
    # advertising click on it costs, and how contested that advertising is. This is the
    # ground fact of search: everything else on this surface is a question about
    # phrases, and this is the one that says whether a phrase is worth having.
    # Give it phrases you already suspect. To find phrases you have not thought of,
    # use seoIdea; to find the ones a site already places for, use seoRank.
    # The market defaults to the United States in English. It is priced per request
    # rather than per phrase, so asking about fifty phrases costs what asking about
    # one does.
    seoKeyword(req: seoKeywordIn) returns (rep: seoKeywordOut)
    # Reports every phrase a domain already places for.
    # For each one it gives the phrase, the position on the results page, the page of
    # the site that placed, that result's headline, the phrase's monthly searches and
    # the visits the placement is estimated to earn. It is the single most direct
    # question about a site's search visibility — yours or a competitor's, since it
    # takes any domain.
    # Position is the ABSOLUTE rank, counting every element on the page — the ads, the
    # answer boxes, the map — because that is what a person scrolling actually passes.
    # An organic-only rank flatters a result that sits below half a screen of other
    # things.
    # It is priced per row, so Limit decides what the call costs, and Total says how
    # many more there were.
    seoRank(req: seoRankIn) returns (rep: seoRankOut)
    # Publishes what every call on this surface costs.
    # The numbers are read from the upstream's own published price list, not from a
    # table kept here, so a price change on their side moves this card within the hour
    # and moves what is debited with it. That is the whole of the pricing model: this
    # surface resells at cost, and the cost is theirs to state.
    # A row has two numbers because a call has two costs: a flat charge for asking, and
    # a charge per row returned. An op priced per request reports zero for the second,
    # and for one priced per row the total is `request + result x limit` — which is the
    # amount your balance is authorized against before the call, and roughly what you
    # will be debited after it.
    # It is a read and it is free: asking what something costs must not require the
    # balance that would pay for it. If the upstream cannot be reached the card comes
    # back empty rather than stale — a price nobody can confirm is not a price.
    seoRate() returns (rep: seoRateOut)
}

# ---------------------------------------------------------------------
# 15 op(s) here. What follows is what this schema does not carry.
#
# blocked (2) — the op is absent; the field has no wire form:
#   get_catalog  catalogPage.Facets  map[string]catalog.counts  (map)
#   seoAudit  seoAuditOut.Checks  map[string]bool  (map)
#
# opaque (12) — crosses, arrives without its name:
#   Category.Taxa  taxonomy.Taxon (list element)
#   Fusion.Backends  search.BackendStatus (list element)
#   Fusion.Hits  search.Hit (list element)
#   Report.Sources  answer.Source (list element)
#   Taxonomy.Categories  taxonomy.Category (list element)
#   searchIndexList.Indexes  search.searchIndex (list element)
#   searchStats.SearchesPerDay  search.dayCount (list element)
#   seoCompetitorOut.Competitors  seo.seoDomain (list element)
#   seoIdeaOut.Keywords  seo.seoMetric (list element)
#   seoKeywordOut.Keywords  seo.seoMetric (list element)
#   seoRankOut.Rankings  seo.seoRanking (list element)
#   seoRateOut.Rates  seo.seoCharge (list element)
