# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package content

struct ArxivPackageInput {
    Slug                text       @0
    PrimaryCategory     text       @8
    SecondaryCategories list<text> @16
    IncludeTarGz        bool       @24
    LatexSource         text       @32
    BibliographyBibtex  text       @40
    Track               text       @48
    Tags                text       @56
}

struct ArxivPackageResult {
    Slug                text        @0
    PrimaryCategory     text        @8
    SecondaryCategories list<text>  @16
    ArxivReady          bool        @24
    Files               list<text>  @32
    StandaloneLatex     text        @40
    TarGzBase64         text        @48
    TarGzSHA256         text        @56
    Checks              list<bytes> @64
    Audit               bytes       @72
}

struct AuditInput {
    DocType   text @0
    Slug      text @8
    Title     text @16
    Content   text @24
    Track     text @32
    ZooModels text @40
    Tags      text @48
}

struct AuditResult {
    Passed   bool        @0
    Findings list<bytes> @8
}

struct FeedModelCard {
    ModelID        text        @0
    CanonicalOrg   text        @8
    HuggingFaceURL text        @16
    GitURL         text        @24
    ZooURL         text        @32
    Claims         list<bytes> @40
    Papers         list<bytes> @48
    Posts          list<bytes> @56
    BibTeX         text        @64
    GeneratedAt    text        @72
}

struct FeedPaper {
    Slug              text       @0
    Title             text       @8
    Abstract          text       @16
    Authors           list<text> @24
    PublishedAt       text       @32
    ArxivID           text       @40
    ArxivCategory     text       @48
    DOI               text       @56
    HIPRefs           list<text> @64
    ZooModels         list<text> @72
    Track             text       @80
    Edition           text       @88
    PreambleStyle     text       @96
    BibTeX            text       @104
    PreviewHTML       text       @112
    ReviewPDFURL      text       @120
    PreprintPDFURL    text       @128
    CompiledPDFSHA256 text       @136
    CanonicalURL      text       @144
    SourceRepo        text       @152
    Tags              list<text> @160
}

struct FeedPaperList {
    Data  list<bytes> @0
    Count i64         @8
}

struct FeedPaperQuery {
    Slug text @0
    Org  text @8
}

struct FeedPapersQuery {
    Org      text @0
    Project  text @8
    Track    text @16
    ZooModel text @24
    Tag      text @32
    Limit    i64  @40
}

struct FeedPost {
    Slug          text       @0
    DocType       text       @8
    Title         text       @16
    Excerpt       text       @24
    Body          text       @32
    Author        text       @40
    Tags          list<text> @48
    Category      text       @56
    FeaturedImage text       @64
    PublishedAt   text       @72
    ZooModels     list<text> @80
    PaperSlugs    list<text> @88
    CanonicalURL  text       @96
    SourceRepo    text       @104
}

struct FeedPostList {
    Data  list<bytes> @0
    Count i64         @8
}

struct FeedPostQuery {
    Slug text @0
    Org  text @8
}

struct FeedPostsQuery {
    Org      text @0
    Project  text @8
    Tag      text @16
    ZooModel text @24
    Limit    i64  @32
}

struct GenerateInput {
    DocType  text @0
    Title    text @8
    Brief    text @16
    Product  text @24
    Design   text @32
    Channels text @40
    Project  text @48
    Voice    text @56
    Tone     text @64
    Kind     text @72
    Source   text @80
    Model    text @88
}

struct GenerateResult {
    DocType text @0
    Name    text @8
    Status  text @16
}

struct ImportRequest {
    Items  list<bytes> @0
    DryRun bool        @8
}

struct ImportResult {
    Imported i64         @0
    Updated  i64         @8
    Skipped  i64         @16
    Errors   list<text>  @24
    Items    list<bytes> @32
}

struct LatexRenderInput {
    LatexSource        text @0
    BibliographyBibtex text @8
    CoverLetterLatex   text @16
    PreambleStyle      text @24
    CompilePDF         bool @32
}

struct LatexRenderResult {
    Title         text        @0
    Authors       list<text>  @8
    Date          text        @16
    Abstract      text        @24
    Sections      list<bytes> @32
    Citations     list<text>  @40
    CitationCount i64         @48
    Labels        list<text>  @56
    Refs          list<text>  @64
    MathCount     i64         @72
    WordCount     i64         @80
    PreviewHTML   text        @88
    CompileStatus text        @96
    Compiler      text        @104
    CompileNote   text        @112
    PDFBase64     text        @120
    PDFSHA256     text        @128
}

struct ModelCardQuery {
    ModelID text @0
    Org     text @8
}

struct PublishInput {
    DocType    text @0
    Name       text @8
    ScheduleAt text @16
}

struct boardPage {
    Data  list<bytes> @0
    Count i64         @8
}

struct boardQuery {
    Status  text @0
    Project text @8
    DocType text @16
    Limit   i64  @24
}

struct channelList {
    Data     list<bytes> @0
    Research list<bytes> @8
}

struct transitionIn {
    DocType    text @0
    Name       text @8
    To         text @16
    ScheduleAt text @24
}

interface content {
    # Aggregates the caller org's marketing content across every publishable
    # content type into ONE queue board — the cross-type read the framework's
    # per-DocType list cannot give. It never fails on a partial outage: a content type
    # the org has not installed, or one whose search errors, is skipped and logged
    # rather than failing the whole board.
    get_content_board(req: boardQuery) returns (rep: boardPage)
    # Lists the distribution channels the caller's org has connected — the
    # social integrations a publish can target. A deployment with no distribution edge
    # wired answers 503 rather than an empty list that would read as "no channels".
    get_content_channels() returns (rep: channelList)
    # Assembles a unified live Model Card for model_id (spec.Open)
    # combining all Published cms.Paper manuscripts, Published cms.Post articles,
    # verified citation claims, BibTeX entries, and canonical repository links.
    get_content_feed_model_cards_by_model_id(req: ModelCardQuery) returns (rep: FeedModelCard)
    # Serves the public feed of Published cms.Paper manuscripts
    # (spec.Open). Draft, In Review, and Approved manuscripts are strictly excluded.
    get_content_feed_papers(req: FeedPapersQuery) returns (rep: FeedPaperList)
    # Serves one Published cms.Paper by slug (spec.Open). Unpublished
    # or missing manuscripts answer 404.
    get_content_feed_papers_by_slug(req: FeedPaperQuery) returns (rep: FeedPaper)
    # Serves the public feed of Published cms.Post and cms.Article
    # documents (spec.Open). Drafts and internal fields are strictly excluded.
    get_content_feed_posts(req: FeedPostsQuery) returns (rep: FeedPostList)
    # Serves one Published cms.Post or cms.Article by slug (spec.Open).
    # Unpublished or missing items answer 404.
    get_content_feed_posts_by_slug(req: FeedPostQuery) returns (rep: FeedPost)
    # Builds a clean, standalone arXiv source bundle (.tar.gz)
    # separated from hanzocover review editions, running LaTeX safety checks, arXiv
    # category validation, required metadata checks, and the pre-publish audit gate.
    post_content_arxiv_package(req: ArxivPackageInput) returns (rep: ArxivPackageResult)
    # Runs the fail-closed privacy/ops leak guard, brand & taxonomy guard,
    # and HIP-0311 scientific honesty guard on inline text or a stored CMS item.
    post_content_audit(req: AuditInput) returns (rep: AuditResult)
    # Draft a provider of marketing content and file it in the CMS as a draft.
    # Answers 201 with the created draft's identity — {doctype, name, status} — and the
    # document itself lands in the CMS through the SAME validate and lifecycle-hook
    # pipeline an ordinary create runs. This is a WRITE, not a preview: there is no
    # dry-run, and every call that succeeds leaves a document behind.
    # `doctype` picks which of two generation planes runs, and they are the only two.
    # Campaign and SocialPost are drafted as brand COPY on the platform AI plane (zen5 by
    # default, overridable per request with `model` or per deployment); Asset is a studio
    # image render the AI plane never sees. Everything else about the call is identical.
    # MONEY, metered in exactly one place per mode and never both. Copy rides the
    # platform's own inference meter — the org's balance is authorised before the model
    # call and debited at the exact token cost after — so content never re-bills it. A
    # studio render is invisible to that meter, so content is the sole meter for it: the
    # org is gated BEFORE the GPU compute and refused 402 when out of funds or over its
    # spend cap, and the debit is recorded only once the render actually returns, because
    # the billable event is the consumed compute and not the CMS row. `project` rides the
    # BODY rather than a server-minted identity claim, so it attributes spend but a
    # project-scoped cap stays soft on it — the org is the value that is enforced.
    # The org is the caller's own, resolved once from the validated principal and never
    # read from the body; a caller without one is refused 401. Status is not the
    # generator's to choose: a generated item is ALWAYS a draft, and the storage-boundary
    # hook enforces that a second time.
    # It fails closed rather than inventing anything. An unknown content type is 404 and a
    # deployment whose marketing module is not installed is 409 naming the install call.
    # An AI plane or studio that is unconfigured or unreachable, a graph the studio
    # rejects, and a render that does not return in time all degrade to 503 — never
    # fabricated copy, never a fake render. A `source_media` that fails the SSRF and
    # traversal validator is 400 raised before the billing gate and before the studio is
    # contacted, so a hostile source never costs the caller anything.
    post_content_generate(req: GenerateInput) returns (rep: GenerateResult)
    # Idempotently bulk-imports Markdown/MDX blog posts (cms.Post) and
    # native LaTeX manuscripts (cms.Paper), auto-upserting cms.Author records and
    # enforcing LaTeX safety validation. Items default to Draft unless publish=true
    # is explicitly requested.
    post_content_import(req: ImportRequest) returns (rep: ImportResult)
    # Validates a LaTeX manuscript for safety (fail-closed 422 on
    # shell-escape or filesystem-traversal primitives), extracts structured metadata
    # and outline, produces a sanitized KaTeX/MathJax-ready HTML preview, and
    # optionally compiles a sandboxed PDF with tectonic when installed.
    post_content_latex_render(req: LatexRenderInput) returns (rep: LatexRenderResult)
}

# ---------------------------------------------------------------------
# 12 op(s) here. What follows is what this schema does not carry.
#
# blocked (4) — the op is absent; the field has no wire form:
#   get_content_lifecycle  stateGraph.Paper  content.paperStateGraph  (reaches one)
#   get_content_lifecycle  stateGraph.Transitions  map[string][]string  (map)
#   post_content_by_doctype_by_name_transition  TransitionResult.Distribution  content.PublishResult  (reaches one)
#   post_content_publish  PublishResult.ExternalIDs  map[string]string  (map)
#
# opaque (14) — crosses, arrives without its name:
#   ArxivPackageResult.Audit  content.AuditResult
#   ArxivPackageResult.Checks  content.ArxivCheck (list element)
#   AuditResult.Findings  content.AuditFinding (list element)
#   FeedModelCard.Claims  content.ZooCitationClaim (list element)
#   FeedModelCard.Papers  content.FeedPaper (list element)
#   FeedModelCard.Posts  content.FeedPost (list element)
#   FeedPaperList.Data  content.FeedPaper (list element)
#   FeedPostList.Data  content.FeedPost (list element)
#   ImportRequest.Items  content.ImportItem (list element)
#   ImportResult.Items  content.ImportItemResult (list element)
#   LatexRenderResult.Sections  content.LatexSection (list element)
#   boardPage.Data  content.boardItem (list element)
#   channelList.Data  content.Channel (list element)
#   channelList.Research  content.Channel (list element)
#
# renamed (1) — spelled differently here than on every other surface:
#   get_content_feed_model-cards_by_model_id  ->  get_content_feed_model_cards_by_model_id
