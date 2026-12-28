# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package knowledge

struct CommitDiff {
    MemoryID        text        @0
    FromHash        text        @8
    ToHash          text        @16
    FromVersion     i64         @24
    ToVersion       i64         @32
    TitleChanged    bool        @40
    OldTitle        text        @48
    NewTitle        text        @56
    MetadataChanged bool        @64
    OldMetadata     text        @72
    NewMetadata     text        @80
    Lines           list<bytes> @88
}

struct CompiledRecord {
    ID              text        @0
    Title           text        @8
    Body            text        @16
    Claims          list<bytes> @24
    Edges           list<bytes> @32
    Status          text        @40
    ContentHash     text        @48
    Version         i64         @56
    SourceMemoryIDs list<text>  @64
    CreatedBy       text        @72
    UpdatedBy       text        @80
    CreatedAt       text        @88
    UpdatedAt       text        @96
}

struct File {
    ID       text @0
    Name     text @8
    Type     text @16
    Size     i64  @24
    Bucket   text @32
    Key      text @40
    Project  text @48
    Parent   text @56
    Status   text @64
    Stage    text @72
    Error    text @80
    Chars    i64  @88
    Clipped  bool @96
    Sections i64  @104
    Passages i64  @112
    Embedded i64  @120
    Done     i64  @128
    Total    i64  @136
    Note     text @144
    Created  i64  @152
    Updated  i64  @160
}

struct MIFBundle {
    Context    text        @0
    Type       text        @8
    Version    text        @16
    Tenant     text        @24
    ExportedAt text        @32
    Memories   list<bytes> @40
    Compiled   list<bytes> @48
    Edges      list<bytes> @56
    Receipts   list<bytes> @64
}

struct MemoryCommit {
    CommitHash text @0
    ParentHash text @8
    MemoryID   text @16
    Version    i64  @24
    ChangeType text @32
    Title      text @40
    Content    text @48
    Metadata   text @56
    Actor      text @64
    Timestamp  text @72
}

struct RecallReceipt {
    ReceiptID    text        @0
    Tenant       text        @8
    SessionID    text        @16
    QueryHash    text        @24
    Hits         list<bytes> @32
    Timestamp    text        @40
    Digest       text        @48
    SignatureAlg text        @56
    KeyID        text        @64
    PublicKey    text        @72
    Signature    text        @80
}

struct SessionInjection {
    ID             text @0
    SessionID      text @8
    MemoryID       text @16
    CommitHash     text @24
    ReceiptID      text @32
    RelevanceScore f64  @40
    InjectedAt     text @48
}

struct auditChainOut {
    MemoryID text        @0
    Valid    bool        @8
    Error    text        @16
    Entries  list<bytes> @24
    Total    i64         @32
}

struct auditVerifyOut {
    MemoryID       text @0
    Valid          bool @8
    EntriesChecked i64  @16
    Error          text @24
}

struct backlinksOut {
    TargetID  text        @0
    Backlinks list<bytes> @8
    Total     i64         @16
}

struct callbackIn {
    Provider text @0
    Code     text @8
    State    text @16
    Error    text @24
}

struct catalogOut {
    Connectors list<bytes> @0
}

struct checkoutCommitIn {
    ID   text @0
    Hash text @8
}

struct commitDiffIn {
    ID   text @0
    From text @8
    To   text @16
}

struct commitLogIn {
    ID    text @0
    Limit i64  @8
}

struct commitLogOut {
    MemoryID text        @0
    Commits  list<bytes> @8
    Total    i64         @16
}

struct commitWithAuditOut {
    Commit     bytes @0
    AuditEntry bytes @8
}

struct compiledDetailOut {
    Record    bytes       @0
    Backlinks list<bytes> @8
}

struct compiledIDIn {
    ID text @0
}

struct connectionOut {
    Provider text @0
    Status   text @8
    Account  text @16
}

struct createCommitIn {
    MemoryID      text       @0
    ChangeType    text       @8
    Title         text       @16
    Content       text       @24
    Metadata      text       @32
    AuditRequired list<bool> @40
}

struct createCompiledIn {
    ID              text        @0
    Title           text        @8
    Body            text        @16
    Claims          list<bytes> @24
    Edges           list<bytes> @32
    SourceMemoryIDs list<text>  @40
}

struct exportMIFIn {
    IncludeReceipts bool @0
}

struct fileGraph {
    File     bytes       @0
    Links    list<bytes> @8
    Entities list<bytes> @16
}

struct fileIn {
    Bucket  text @0
    Key     text @8
    Project text @16
}

struct fileRef {
    ID text @0
}

struct fileSearchIn {
    Query   text       @0
    Files   list<text> @8
    Project text       @16
    Limit   i64        @24
}

struct fileSearchOut {
    Passages list<bytes> @0
    Degraded bool        @8
}

struct filesIn {
    Bucket text @0
    Limit  text @8
}

struct filesOut {
    Files list<bytes> @0
}

struct forgotten {
    ID text @0
}

struct graphIn {
    Project text @0
}

struct graphOut {
    Nodes    list<bytes> @0
    Edges    list<bytes> @8
    Degraded bool        @16
}

struct importMIFOut {
    ImportedMemories i64 @0
    ImportedCompiled i64 @8
    ImportedReceipts i64 @16
}

struct kbAuthorizeOut {
    AuthorizeURL text @0
}

struct kbConnectorsOut {
    Connectors list<bytes> @0
}

struct kbSyncOut {
    Provider text @0
    Ingested i64  @8
}

struct listCompiledIn {
    Status text @0
}

struct listCompiledOut {
    Records list<bytes> @0
    Total   i64         @8
}

struct listInjectionsIn {
    SessionID  text @0
    MemoryID   text @8
    CommitHash text @16
    ReceiptID  text @24
    Limit      i64  @32
}

struct listInjectionsOut {
    Injections       list<bytes> @0
    AffectedSessions list<text>  @8
    Total            i64         @16
}

struct listReceiptsIn {
    SessionID text @0
    Limit     i64  @8
}

struct listReceiptsOut {
    Receipts list<bytes> @0
    Total    i64         @8
}

struct memoryIDPathIn {
    ID text @0
}

struct memorySearchIn {
    Query     text @0
    Limit     i64  @8
    SessionID text @16
    TraceID   text @24
    RunID     text @32
}

struct memorySearchOut {
    Hits          list<bytes> @0
    RecallReceipt bytes       @8
}

struct providerIn {
    Provider text @0
}

struct receiptIDIn {
    ID text @0
}

struct recordInjectionIn {
    SessionID      text @0
    MemoryID       text @8
    CommitHash     text @16
    ReceiptID      text @24
    RelevanceScore f64  @32
}

struct reindexOut {
    Vectors i64 @0
    Lexical i64 @8
    Removed i64 @16
    Failed  i64 @24
}

struct retrieveIn {
    Query   text       @0
    Files   list<text> @8
    Project text       @16
    Limit   i64        @24
}

struct retrieveOut {
    Sections list<bytes> @0
    Passages list<bytes> @8
    Picked   text        @16
    Degraded bool        @24
}

struct revertCommitIn {
    ID               text       @0
    TargetCommitHash text       @8
    AuditRequired    list<bool> @16
}

struct searchIn {
    Query     text       @0
    Limit     i64        @8
    Project   text       @16
    DocTypes  list<text> @24
    SessionID text       @32
    TraceID   text       @40
    RunID     text       @48
}

struct searchOut {
    Hits          list<bytes> @0
    Degraded      bool        @8
    RecallReceipt bytes       @16
}

struct sectionOut {
    File     bytes       @0
    Section  bytes       @8
    Summary  text        @16
    Text     text        @24
    Children list<bytes> @32
    Links    list<bytes> @40
    Entities list<bytes> @48
}

struct sectionRef {
    ID      text @0
    Section text @8
}

struct tocOut {
    File     bytes       @0
    Sections list<bytes> @8
}

struct transitionCompiledIn {
    ID                  text @0
    ExpectedContentHash text @8
}

struct updateCompiledIn {
    ID                  text        @0
    ExpectedContentHash text        @8
    Title               text        @16
    Body                text        @24
    Claims              list<bytes> @32
    Edges               list<bytes> @40
    SourceMemoryIDs     list<text>  @48
}

struct verifyRecallReceiptIn {
    Receipt           bytes @0
    ReceiptID         text  @8
    ExpectedPublicKey text  @16
}

struct verifyRecallReceiptOut {
    Valid       bool       @0
    ReceiptID   text       @8
    Digest      text       @16
    Algorithm   text       @24
    KeyID       text       @32
    CommitOrder list<text> @40
    Error       text       @48
}

interface knowledge {
    # Revokes a connection: it tombstones the stored credential
    # so a later sync cannot reuse it, removes this provider's passages from the
    # org's store, and marks the connector disconnected. The documents already
    # ingested stay in the org's store — they are the org's own data — but stop being
    # retrievable by search; a caller deletes them through the document surface.
    delete_knowledge_connectors_by_provider(req: providerIn) returns (rep: connectionOut)
    # Removes one of the caller's org files from the index — its table of
    # contents, passages, full-text rows, mentions and links — and its record. The
    # file is gone from every read when this answers: its listing, its contents,
    # search and retrieval. What the index held of it is removed after, a batch at
    # a time, so forgetting a file of any size answers at once. The object itself
    # stays in its bucket; delete it there. Drive calls this when it deletes a file.
    # Only the person who registered the file or an admin of the org may forget it;
    # anyone else in the org, who can still read it, is refused 403. A file
    # registered before uploaders were recorded is forgotten by an admin alone.
    delete_knowledge_files_by_id(req: fileRef) returns (rep: forgotten)
    # Returns every supported knowledge connector with THIS org's
    # connection state and the REAL number of documents each has ingested into the
    # org's store. A provider that is configured for the deployment but not yet
    # connected appears as disconnected, so the console can offer a Connect button.
    # No secret is ever returned.
    get_knowledge_connectors() returns (rep: kbConnectorsOut)
    # CompleteConnectorOAuth finishes an OAuth connection: it exchanges the
    # provider's code for a token, seals that token in KMS, and records the
    # connection. THE ORG COMES FROM THE SIGNED STATE, not from a header and not from
    # the provider, so an attacker cannot bind their own account to someone else's
    # org — a tampered, expired or foreign-provider state is refused outright. The
    # token itself is never returned, never written into the document, and never
    # logged; the document holds only its KMS path.
    get_knowledge_connectors_by_provider_callback(req: callbackIn) returns (rep: connectionOut)
    # StartConnectorOAuth returns the provider authorize URL the console opens to
    # connect this org's account. There is no server-side redirect — the console
    # stays in control of the navigation. The URL carries a state this server SIGNED
    # over the caller's validated org, so the connection the callback completes can
    # only ever land in that org.
    get_knowledge_connectors_by_provider_connect(req: providerIn) returns (rep: kbAuthorizeOut)
    # Returns the ONE catalog of everything a caller can
    # connect: every first-party connector and every long-tail one, in a single list
    # sorted by provider. `configured` reports whether this deployment holds OAuth
    # credentials for a source, so the console can show Connect rather than a dead
    # button, and `kind` is a badge only — the connect and sync lifecycle is
    # identical for both. The catalog itself is org-independent; a validated
    # principal is still required. It is metadata only: no secret is ever returned.
    get_knowledge_connectors_catalog() returns (rep: catalogOut)
    # Answers the caller's org files, most recently changed first, each
    # with its status and stage — optionally only those in one bucket, which is how
    # Drive shows a folder's files with their index state.
    get_knowledge_files(req: filesIn) returns (rep: filesOut)
    # Answers one of the caller's org files: what it is, where its bytes
    # are, and how far its ingest has got. 404 for an id the org holds no file for.
    get_knowledge_files_by_id(req: fileRef) returns (rep: File)
    # Answers one of the caller's org files' place in the org's graph:
    # the files it links to and is linked from (a hyperlink, a citation by name),
    # the files that name the same entities, and the entities it names. It is how
    # an agent finds the other documents a question about this one needs.
    get_knowledge_files_by_id_graph(req: fileRef) returns (rep: fileGraph)
    # Answers one section of one of the caller's org files: its own
    # text, its subsections, the sections it links to or shares entities with —
    # in this file or another — and the entities it names. Open the document
    # itself with section 0.
    get_knowledge_files_by_id_sections_by_section(req: sectionRef) returns (rep: sectionOut)
    # Answers one of the caller's org files' table of contents: every
    # section in document order with its depth, its parent and a one-line summary.
    # It is the map a reader — a person in Drive, or an agent deciding where to
    # look — reads before opening a section with GET
    # /v1/knowledge/files/{id}/sections/{section}.
    get_knowledge_files_by_id_toc(req: fileRef) returns (rep: tocOut)
    # Returns the caller org's knowledge as a node/edge graph
    # shaped for a force-directed renderer: pages, memories and synced sources as
    # nodes; the page parent tree, the wikilinks between pages, and each source's
    # connector provenance as edges. Wikilink targets are resolved HERE by title or
    # slug, so a rename never needs an edge rewrite and a link that matches no page
    # renders as its own "unresolved" node instead of vanishing. ?project= narrows
    # it. A store outage degrades to an honest empty graph, never a 5xx.
    get_knowledge_graph(req: graphIn) returns (rep: graphOut)
    # Returns the full per-memory hash-chained ML-DSA-65 audit
    # trail alongside its cryptographic verification status.
    get_knowledge_memory_audit_by_id(req: memoryIDPathIn) returns (rep: auditChainOut)
    # Returns the exact verified immutable snapshot of a memory
    # at commit_hash, failing closed if the stored hash does not match its content.
    get_knowledge_memory_commits_by_id_checkout_by_hash(req: checkoutCommitIn) returns (rep: MemoryCommit)
    # Computes a deterministic line-level and metadata diff between
    # two immutable commits of a memory.
    get_knowledge_memory_commits_by_id_diff(req: commitDiffIn) returns (rep: CommitDiff)
    # Returns the immutable content-addressed version history
    # (newest first) for one memory.
    get_knowledge_memory_commits_by_id_log(req: commitLogIn) returns (rep: commitLogOut)
    # Lists compiled knowledge records for the caller's org.
    get_knowledge_memory_compiled(req: listCompiledIn) returns (rep: listCompiledOut)
    # Returns one compiled knowledge record alongside its
    # query-time derived backlinks.
    get_knowledge_memory_compiled_by_id(req: compiledIDIn) returns (rep: compiledDetailOut)
    # Computes incoming links_to, cites, and supersedes edges
    # dynamically at query time for any compiled record or memory ID.
    get_knowledge_memory_compiled_by_id_backlinks(req: compiledIDIn) returns (rep: backlinksOut)
    # Queries session_memory_injections by session_id,
    # memory_id, commit_hash, or receipt_id for poisoned-memory blast-radius forensics.
    get_knowledge_memory_injections(req: listInjectionsIn) returns (rep: listInjectionsOut)
    # Exports the caller org's latest memory commits, compiled records,
    # derived semantic edges, and optional recall receipts as a MIF 1.0 JSON-LD
    # bundle for interop with NCZ MNEMOS and zoo.network memory banks.
    get_knowledge_memory_mif_export(req: exportMIFIn) returns (rep: MIFBundle)
    # Lists stored Signed Recall Receipts for the caller's org.
    get_knowledge_memory_receipts(req: listReceiptsIn) returns (rep: listReceiptsOut)
    # Fetches one stored Signed Recall Receipt by ID.
    get_knowledge_memory_receipts_by_id(req: receiptIDIn) returns (rep: RecallReceipt)
    # Pulls the provider's documents for the caller's org and files
    # them as knowledge sources, which the store's own hook then indexes — so a
    # synced document is retrievable exactly like a hand-written page. The org is the
    # validated tenant and the credential is read from KMS, so an org can only ever
    # sync its own connection. A provider failure is reported honestly (502) and
    # recorded on the connector rather than silently swallowed.
    post_knowledge_connectors_by_provider_sync(req: providerIn) returns (rep: kbSyncOut)
    # Makes an object in one of the caller's org buckets a workspace
    # file. Upload the bytes first — POST /v1/s3/buckets/{bucket}/objects mints a
    # presigned PUT, POST /v1/s3/buckets/{bucket}/uploads starts a multipart upload
    # for a large one — then register the key here. The object's name, type and
    # size are read from the store. The file is recorded as queued, a file_stored
    # event is stated on the org's event plane, and a durable ingest is queued that
    # extracts its text and structure, summarizes its table of contents, cuts and
    # embeds its passages and links it into the org's graph. An archive (.zip) is
    # unpacked and every file inside becomes a workspace file of its own. Poll GET
    # /v1/knowledge/files/{id} for status. Registering an object again answers the
    # same file, and re-indexes it only when the object changed or its last ingest
    # failed.
    # Registering a changed object again changes its file, which only the person
    # who registered it or an admin of the org may do: anyone else is refused 403
    # and the file keeps its version. Registering an unchanged object is a read.
    post_knowledge_files(req: fileIn) returns (rep: File)
    # Grounds an answer in the caller's org files, table of contents
    # first: candidate documents are found by searching their passages; a model
    # reads their tables of contents — titles and one-line summaries — and picks
    # the sections the answer is in; hybrid search drills into the passages of
    # those sections; and the graph expands to the sections they link to or name
    # the same entities as, in any file of the workspace. Every passage cites its
    # file › section › paragraph, so an answer can say exactly where it came from.
    # This is what a chat runs before it answers about an attached file, and what
    # an agent runs before it answers about a workspace.
    post_knowledge_files_retrieve(req: retrieveIn) returns (rep: retrieveOut)
    # Answers the passages of the caller's org files that match a query,
    # each citing its file › section › paragraph: the search behind Drive's box,
    # and the first step an agent takes across a workspace. Name file ids to search
    # only those files; name none to search them all. A semantic leg compares the
    # query with every embedded passage and a full-text leg finds the passages
    # holding its words; the two are fused, so a passage both found comes first.
    post_knowledge_files_search(req: fileSearchIn) returns (rep: fileSearchOut)
    # Cryptographically validates a memory's entire SHA-256
    # hash chain and FIPS 204 ML-DSA-65 signatures from GenesisHash to HEAD.
    post_knowledge_memory_audit_by_id_verify(req: memoryIDPathIn) returns (rep: auditVerifyOut)
    # Appends an immutable content-addressed commit to a memory's
    # DAG and atomically chains a FIPS 204 ML-DSA-65 signed audit entry. When
    # audit_required is true (the default), any signing or audit write failure rolls
    # back the entire transaction so no unaudited mutation can ever land.
    post_knowledge_memory_commits(req: createCommitIn) returns (rep: commitWithAuditOut)
    # Restores a historical commit snapshot by appending a new
    # immutable revert commit on top of HEAD (never rewriting history) and signing
    # the revert into the per-memory ML-DSA-65 audit chain.
    post_knowledge_memory_commits_by_id_revert(req: revertCommitIn) returns (rep: commitWithAuditOut)
    # Validates a compiled draft through the hard
    # verbatim-span quote firewall (ValidateCompiledDrafts) and stores it in draft
    # state with an optimistic content_hash lock and ML-DSA-65 audit entry.
    post_knowledge_memory_compiled(req: createCompiledIn) returns (rep: CompiledRecord)
    # Promotes a verified compiled record to published
    # (rejects draft records with 409 Conflict).
    post_knowledge_memory_compiled_by_id_publish(req: transitionCompiledIn) returns (rep: CompiledRecord)
    # Promotes a compiled record from draft to verified
    # after verifying its optimistic content_hash lock and re-running the verbatim
    # quote firewall against current source commits.
    post_knowledge_memory_compiled_by_id_verify(req: transitionCompiledIn) returns (rep: CompiledRecord)
    # Logs one memory commit injected into an agent session
    # so poisoned or stale memories can always be traced back to affected sessions.
    post_knowledge_memory_injections(req: recordInjectionIn) returns (rep: SessionInjection)
    # Validates and imports a MIF 1.0 JSON-LD bundle (verifying commit
    # hashes, verbatim quote grounding, and recall receipt signatures) into the
    # caller org's signed memory DAG.
    post_knowledge_memory_mif_import(req: MIFBundle) returns (rep: importMIFOut)
    # Cryptographically verifies a Pure-PQ ML-DSA-65 Signed
    # Recall Receipt (canonical digest over query_hash, ordered hits, timestamp,
    # tenant, and session_id plus ML-DSA-65 signature).
    post_knowledge_memory_receipts_verify(req: verifyRecallReceiptIn) returns (rep: verifyRecallReceiptOut)
    # Searches the caller org's immutable memory commits and returns
    # a FIPS 204 ML-DSA-65 Signed Recall Receipt. When session_id is supplied, every
    # recalled commit is recorded in session_memory_injections, and a verified
    # provenance span event is emitted to Hanzo O11y.
    post_knowledge_memory_search(req: memorySearchIn) returns (rep: memorySearchOut)
    # Rebuilds the caller org's retrieval from its documents: every passage
    # is removed, and every page, memory and source is cut into passages and
    # embedded again with the configured model; the lexical index is reconciled to
    # the same documents. It is what an operator runs after the embedding model
    # changes — passages of another model are never compared with the query, so
    # until then they are unread — and what puts an org's retrieval right after an
    # outage of the ai plane. It requires ORG ADMIN and runs inline: an org's
    # knowledge is a few thousand documents, and the answer is the count.
    # The request has no body. Response: {"vectors": 412, "lexical": 412, "removed": 3, "failed": 0}
    post_knowledge_reindex() returns (rep: reindexOut)
    # Runs a hybrid search over the caller org's own knowledge —
    # its wiki pages, its agent memories and everything its connectors have synced.
    # This is the RAG entry point: an agent asks "what does this org know about X"
    # and the org's OWN knowledge answers. Two legs run and are fused by reciprocal
    # rank: a semantic leg that embeds the query and compares it with every passage
    # of every document in reach (a document is cut into passages of about 2000
    # bytes, so a fact deep in a long page is found), and a keyword leg over the
    # org's knowledge index. The org comes from the validated principal and its
    # passages live in its own database, so cross-tenant retrieval is impossible. A
    # failed leg answers 200 with what the other leg found and degraded=true, never
    # a 5xx.
    post_knowledge_search(req: searchIn) returns (rep: searchOut)
    # Applies a manual edit guarded by an optimistic
    # content_hash lock (409 on stale hash), re-runs the verbatim-span quote gate,
    # and demotes verified or published records back to draft.
    put_knowledge_memory_compiled_by_id(req: updateCompiledIn) returns (rep: CompiledRecord)
}

# ---------------------------------------------------------------------
# 40 op(s) here. What follows is what this schema does not carry.
#
# opaque (45) — crosses, arrives without its name:
#   CommitDiff.Lines  memproof.DiffLine (list element)
#   CompiledRecord.Claims  memproof.CompiledClaim (list element)
#   CompiledRecord.Edges  memproof.CompiledEdge (list element)
#   MIFBundle.Compiled  memproof.CompiledRecord (list element)
#   MIFBundle.Edges  memproof.MIFEdge (list element)
#   MIFBundle.Memories  memproof.MemoryCommit (list element)
#   MIFBundle.Receipts  memproof.RecallReceipt (list element)
#   RecallReceipt.Hits  memproof.RecallHit (list element)
#   auditChainOut.Entries  memproof.AuditEntry (list element)
#   backlinksOut.Backlinks  memproof.Backlink (list element)
#   catalogOut.Connectors  knowledge.catalogEntry (list element)
#   commitLogOut.Commits  memproof.MemoryCommit (list element)
#   commitWithAuditOut.AuditEntry  memproof.AuditEntry
#   commitWithAuditOut.Commit  memproof.MemoryCommit
#   compiledDetailOut.Backlinks  memproof.Backlink (list element)
#   compiledDetailOut.Record  memproof.CompiledRecord
#   createCompiledIn.Claims  memproof.CompiledClaim (list element)
#   createCompiledIn.Edges  memproof.CompiledEdge (list element)
#   fileGraph.Entities  knowledge.fileEntity (list element)
#   fileGraph.File  knowledge.File
#   fileGraph.Links  knowledge.fileLink (list element)
#   fileSearchOut.Passages  knowledge.citedPassage (list element)
#   filesOut.Files  knowledge.File (list element)
#   graphOut.Edges  knowledge.graphEdge (list element)
#   graphOut.Nodes  knowledge.graphNode (list element)
#   kbConnectorsOut.Connectors  knowledge.connectorView (list element)
#   listCompiledOut.Records  memproof.CompiledRecord (list element)
#   listInjectionsOut.Injections  knowledge.SessionInjection (list element)
#   listReceiptsOut.Receipts  memproof.RecallReceipt (list element)
#   memorySearchOut.Hits  knowledge.memorySearchHit (list element)
#   memorySearchOut.RecallReceipt  memproof.RecallReceipt
#   retrieveOut.Passages  knowledge.citedPassage (list element)
#   retrieveOut.Sections  knowledge.pickedSection (list element)
#   searchOut.Hits  knowledge.hit (list element)
#   searchOut.RecallReceipt  memproof.RecallReceipt
#   sectionOut.Children  knowledge.tocEntry (list element)
#   sectionOut.Entities  knowledge.fileEntity (list element)
#   sectionOut.File  knowledge.fileBrief
#   sectionOut.Links  knowledge.sectionLink (list element)
#   sectionOut.Section  knowledge.sectionBrief
#   tocOut.File  knowledge.File
#   tocOut.Sections  knowledge.tocEntry (list element)
#   updateCompiledIn.Claims  memproof.CompiledClaim (list element)
#   updateCompiledIn.Edges  memproof.CompiledEdge (list element)
#   verifyRecallReceiptIn.Receipt  memproof.RecallReceipt
