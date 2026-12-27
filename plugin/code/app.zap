# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package code

struct AskAnswer {
    Question  text        @0
    Answer    text        @8
    Citations list<bytes> @16
    Degraded  bool        @24
}

struct ContextBundle {
    Query        text        @0
    Repo         text        @8
    BudgetTokens i64         @16
    UsedTokens   i64         @24
    Spans        list<bytes> @32
    Capped       bool        @40
}

struct PublicReviews {
    Items list<bytes> @0
    Page  i64         @8
    Total i64         @16
}

struct Query {
    Repo      text @0
    Rev       text @8
    Path      text @16
    Line      i64  @24
    Character i64  @32
    Relation  text @40
}

struct ReviewPage {
    Site    text @0
    Product text @8
    Page    i64  @16
}

struct ReviewPatch {
    ID     text       @0
    Status text       @8
    Reason text       @16
    Reply  list<text> @24
}

struct ReviewProduct {
    Site    text @0
    Product text @8
}

struct ReviewQuery {
    Status  text @0
    Product text @8
    Page    i64  @16
}

struct ReviewRating {
    Product text      @0
    Count   i64       @8
    Average f64       @16
    Stars   list<i64> @24
}

struct ReviewReceipt {
    ID     text @0
    Status text @8
}

struct ReviewRecord {
    ID        text       @0
    Site      text       @8
    Product   text       @16
    Handle    text       @24
    Order     text       @32
    Rating    i64        @40
    Title     text       @48
    Body      text       @56
    Name      text       @64
    Photos    list<text> @72
    Status    text       @80
    Reason    text       @88
    Reply     text       @96
    Created   text       @104
    Published text       @112
}

struct ReviewRecords {
    Items list<bytes> @0
    Page  i64         @8
    Total i64         @16
}

struct ReviewRef {
    ID text @0
}

struct ReviewSite {
    ID   text @0
    Name text @8
}

struct ReviewSiteIn {
    Name text @0
}

struct ReviewSites {
    Items list<bytes> @0
}

struct ReviewSubmission {
    Site    text       @0
    Product text       @8
    Handle  text       @16
    Order   text       @24
    Email   text       @32
    Rating  i64        @40
    Title   text       @48
    Body    text       @56
    Name    text       @64
    Photos  list<text> @72
    Website text       @80
}

struct ReviewUpload {
    URL    text        @0
    Fields list<bytes> @8
    Key    text        @16
    Expiry i64         @24
}

struct ReviewUploadIn {
    Site    text @0
    Product text @8
    Order   text @16
    Email   text @24
    Website text @32
}

struct askIn {
    Q    text @0
    Repo text @8
}

struct askPostIn {
    Q         text @0
    RepoQuery text @8
    Query     text @16
    Repo      text @24
}

struct contextIn {
    Query        text @0
    BudgetTokens i64  @8
    Repo         text @16
}

struct fileContent {
    Content text @0
    Lang    text @8
    Path    text @16
    Repo    text @24
}

struct fileIn {
    Path text @0
    Repo text @8
}

struct indexIn {
    Repo  text        @0
    Files list<bytes> @8
    Prune bool        @16
}

struct indexResult {
    Repo     text @0
    Indexed  i64  @8
    Skipped  i64  @16
    Pruned   i64  @24
    Files    i64  @32
    Symbols  i64  @40
    Chunks   i64  @48
    Vectors  i64  @56
    Semantic bool @64
}

struct reindexResult {
    Chunks        i64  @0
    Embedded      i64  @8
    Vectors       i64  @16
    ModelRevision text @24
    Dimensions    i64  @32
}

struct repoTree {
    Files list<bytes> @0
    Repo  text        @8
}

struct searchIn {
    Q     text @0
    Type  text @8
    Repo  text @16
    Limit i64  @24
}

struct searchResults {
    Degraded bool        @0
    Query    text        @8
    Results  list<bytes> @16
    Type     text        @24
    Capped   bool        @32
}

struct treeIn {
    Repo text @0
}

interface code {
    # Makes a site the org's storefront sends reviews from and shows them
    # on. Making one that exists answers it unchanged. Org admins only.
    create_review_site(req: ReviewSiteIn) returns (rep: ReviewSite)
    # Signs a form a buyer posts one photo through: a JPEG of at most 2 MB,
    # for a product of an order they prove with its number and email. The key it
    # answers goes in the review's photos; at most four go in one review. No
    # credential is needed.
    create_review_upload(req: ReviewUploadIn) returns (rep: ReviewUpload)
    # Erases one review. Its photos stay in the org's bucket, where no
    # link to them is signed again. Org admins only.
    delete_review(req: ReviewRef)
    # Answers a question about the caller org's code with a CITED answer:
    # retrieval packs grounding context, then the synthesizer writes the answer over
    # exactly those spans, which come back alongside it. It never answers without
    # grounding — with no matched code the answer is empty and says so, and with no
    # synthesizer available the citations still come back with "degraded": true so
    # the caller can reason over the spans itself.
    get_code_ask(req: askIn) returns (rep: AskAnswer)
    # Returns the INDEXED content of one file — read_file over the chunks the
    # search tiers hold, for pulling up code an agent just found. It is NOT
    # byte-verbatim: the git object plane is the source of record for exact bytes,
    # history and blame. A file absent from the index is a 404, so an agent can tell
    # "not indexed" from "empty file".
    get_code_file(req: fileIn) returns (rep: fileContent)
    # Finds code in the caller org's index across three orthogonal retrieval
    # tiers fused by reciprocal-rank fusion: lexical (FTS5 trigram over
    # code-tokenized text), symbolic (real definition and reference edges), and
    # semantic (embedding cosine over AST-boundary chunks). Pick one tier with
    # `type`, or leave it to run all three as hybrid, which is what a coding agent
    # usually wants. It is FAIL-HONEST: a retrieval outage answers 200 with an empty
    # result set and "degraded": true rather than a 5xx, so an agent degrades instead
    # of stalling. A malformed regex is a 400.
    get_code_search(req: searchIn) returns (rep: searchResults)
    # Returns one repository's file structure with a per-file symbol count —
    # get_repo_structure over the org's own index, with no git checkout involved. A
    # repository that has not been indexed answers an empty tree rather than an
    # error, so an agent can tell "nothing here" without handling a failure.
    get_code_tree(req: treeIn) returns (rep: repoTree)
    # Is what a product's published reviews add up to: how many, their mean
    # rating and how many gave each rating. A product nobody has reviewed, or one
    # whose reviews are all still waiting, is a count of 0. No credential is needed.
    get_review_rating(req: ReviewProduct) returns (rep: ReviewRating)
    # Is a page of one product's published reviews, newest first, ten
    # at a time, each with links to its photos. A review that is waiting or was
    # rejected is never in it. No credential is needed.
    list_product_reviews(req: ReviewPage) returns (rep: PublicReviews)
    # Lists the org's sites. Org admins only.
    list_review_sites() returns (rep: ReviewSites)
    # Is a page of the org's reviews, newest first, fifty at a time:
    # the moderation queue when asked for status pending. Org admins only.
    list_reviews(req: ReviewQuery) returns (rep: ReviewRecords)
    # Publishes, rejects or returns to pending one review, or sets the
    # shop's reply to it. A rejection needs a reason. Org admins only.
    moderate_review(req: ReviewPatch) returns (rep: ReviewRecord)
    # Answers a question about the caller org's code with a CITED answer,
    # taking the question from the request BODY, for a question too long or too
    # awkward to put in a URL. `query` and `repo` in the body take precedence over
    # `?q=` and `?repo=`; either source works alone.
    post_code_ask(req: askPostIn) returns (rep: AskAnswer)
    # Packs the most relevant code for a query into a token budget — THE
    # primitive for a coding agent that has to decide what to put in a prompt. It
    # retrieves seed spans, expands each with the definitions it calls and its key
    # callers, then greedily fills the budget, so the answer is a coherent slice of
    # the codebase rather than a list of disconnected matches. The top match is
    # always included, truncated if it alone overflows, so a matched query never
    # comes back empty. A retrieval outage answers 200 with an empty bundle rather
    # than a 5xx.
    post_code_context(req: contextIn) returns (rep: ContextBundle)
    # (re)indexes a repository for the caller's org, incrementally: files whose
    # content hash is unchanged are skipped, so re-sending a whole tree is cheap.
    # Each file is parsed for symbols, split at AST boundaries and — when the
    # semantic tier is available — embedded, which is what makes it searchable across
    # all three retrieval tiers. Pass `prune` to also DELETE indexed files absent
    # from the request, which turns the call into a full sync; without it the call is
    # an upsert. The index is written to the caller org's own physically separate
    # database.
    post_code_index(req: indexIn) returns (rep: indexResult)
    # Rebuilds the caller org's code index in the embedding space this
    # deployment embeds in, from the code the index already holds, across every
    # repository. An index created in another space (another model, revision,
    # dimension, normalization or task prefix) has every chunk embedded again, and
    # its old vectors and the record of their space are replaced in the same
    # transaction as the first new ones. An index already in this space keeps its
    # vectors: the first chunk is embedded again to learn whether the model still
    # answers at the index's dimension, then only the chunks that have no vector
    # are, so a reindex that stopped part way is finished by calling it again. It
    # requires ORG ADMIN, bills the embeddings to the caller's org and runs inline.
    # An embedding failure part way answers 502 with how far it got; the index is
    # then in the new space with the chunks it reached.
    # The request has no body. Response: {"chunks": 2048, "embedded": 2048, "vectors": 2048, "model_revision": "zen-embedding", "dimensions": 1024}
    post_code_reindex() returns (rep: reindexResult)
    # Receives a buyer's review of one product of their order. The order's
    # number and email must match a fulfilled order of that product in the shop's
    # connected store; any mismatch is the same 403, so the answer says nothing
    # about which part was wrong. One order holds one review of each product: a
    # second is a 409. Every review waits as pending until the shop publishes it.
    # No credential is needed.
    submit_review(req: ReviewSubmission) returns (rep: ReviewReceipt)
}

# ---------------------------------------------------------------------
# 17 op(s) here. What follows is what this schema does not carry.
#
# blocked (5) — the op is absent; the field has no wire form:
#   post_lsp_complete  Answer.Diagnostics  []lsp.Diagnostic  (no wire form)
#   post_lsp_diagnostics  Answer  lsp.Answer  (reaches one)
#   post_lsp_hover  Answer  lsp.Answer  (reaches one)
#   post_lsp_locate  Answer  lsp.Answer  (reaches one)
#   post_lsp_symbols  Answer  lsp.Answer  (reaches one)
#
# opaque (9) — crosses, arrives without its name:
#   AskAnswer.Citations  code.Citation (list element)
#   ContextBundle.Spans  code.Span (list element)
#   PublicReviews.Items  review.PublicReview (list element)
#   ReviewRecords.Items  review.ReviewRecord (list element)
#   ReviewSites.Items  review.ReviewSite (list element)
#   ReviewUpload.Fields  review.ReviewField (list element)
#   indexIn.Files  code.fileInput (list element)
#   repoTree.Files  code.TreeEntry (list element)
#   searchResults.Results  code.Span (list element)
