# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package security

struct SbomHealth {
    Datastore bool @0
    Service   text @8
    Status    text @16
    Table     text @24
}

struct SbomIngest {
    ImageDigest text  @0
    ImageRef    text  @8
    SourceRepo  text  @16
    GitSha      text  @24
    Format      text  @32
    Document    bytes @40
}

struct SbomIngested {
    ComponentCount i64  @0
    ImageDigest    text @8
}

struct SbomRef {
    Ref text @0
}

struct SbomView {
    ImageDigest    text        @0
    ImageRef       text        @8
    SourceRepo     text        @16
    GitSha         text        @24
    IngestedAt     text        @32
    ComponentCount i64         @40
    Truncated      bool        @48
    Components     list<bytes> @56
}

struct Subject {
    ID        text @0
    Org       text @8
    Kind      text @16
    Ref       text @24
    Email     text @32
    Name      text @40
    CreatedAt i64  @48
    UpdatedAt i64  @56
}

struct accList {
    Data       list<bytes> @0
    Disclaimer text        @8
}

struct accView {
    ID            text @0
    SubjectID     text @8
    Method        text @16
    Basis         text @24
    Status        text @32
    EvidenceDocID text @40
    ReviewerSub   text @48
    Note          text @56
    ExpiresAt     i64  @64
    CreatedAt     i64  @72
    UpdatedAt     i64  @80
}

struct accreditationDecision {
    ID     text @0
    Status text @8
}

struct accreditationRef {
    ID text @0
}

struct accreditationReq {
    SubjectID     text @0
    Method        text @8
    Basis         text @16
    Status        text @24
    EvidenceDocID text @32
    Note          text @40
    ExpiresAt     i64  @48
}

struct addGraphNodeReq {
    ID       text @0
    Kind     text @8
    Label    text @16
    Detail   text @24
    Status   text @32
    Severity text @40
    ParentID text @48
}

struct approvalFilter {
    EngagementID text @0
    Status       text @8
}

struct approvalList {
    Data list<bytes> @0
}

struct approvalView {
    ID              text @0
    EngagementID    text @8
    TaskID          text @16
    Action          text @24
    Command         text @32
    Target          text @40
    Tool            text @48
    RiskScore       i64  @56
    RiskLevel       text @64
    Rationale       text @72
    LegacyRationale text @80
    Status          text @88
    DecidedBy       text @96
    DecidedAt       i64  @104
    CreatedAt       i64  @112
}

struct attackMatrixView {
    Tactics    list<text>  @0
    Techniques list<bytes> @8
}

struct auditIn {
    Result text @0
}

struct auditList {
    Data       list<bytes> @0
    Disclaimer text        @8
}

struct centre {
    Version       text        @0
    Generated     i64         @8
    Org           text        @16
    Profile       bytes       @24
    Controls      list<bytes> @32
    Coverage      list<bytes> @40
    Inventory     bytes       @48
    Frameworks    list<bytes> @56
    Documents     list<bytes> @64
    Subprocessors list<bytes> @72
    Policies      list<bytes> @80
    Faq           list<bytes> @88
    Updates       list<bytes> @96
    Risk          bytes       @104
}

struct chatEngagementReq {
    ID         text @0
    Message    text @8
    Command    text @16
    Target     text @24
    ApprovalID text @32
}

struct chatEngagementRes {
    UserMessage      bytes @0
    AssistantMessage bytes @8
    Approval         bytes @16
    Status           text  @24
    SandboxID        text  @32
}

struct checkList {
    Data       list<bytes> @0
    Disclaimer text        @8
}

struct checkView {
    ID        text @0
    SubjectID text @8
    Kind      text @16
    Provider  text @24
    Status    text @32
    VerifyURL text @40
    DecidedBy text @48
    DecidedAt i64  @56
    CreatedAt i64  @64
    UpdatedAt i64  @72
}

struct clauseCoverage {
    Version   text        @0
    Generated i64         @8
    Framework text        @16
    Name      text        @24
    Publisher text        @32
    Edition   text        @40
    Unit      text        @48
    Units     text        @56
    Total     i64         @64
    Automated i64         @72
    Partial   i64         @80
    None      i64         @88
    Statement text        @96
    Note      text        @104
    Clauses   list<bytes> @112
}

struct coaView {
    Data list<bytes> @0
}

struct controlList {
    Version    text        @0
    Total      i64         @8
    Automated  i64         @16
    Partial    i64         @24
    Absent     i64         @32
    Unverified i64         @40
    Statement  text        @48
    Controls   list<bytes> @56
}

struct controlRef {
    ID text @0
}

struct createEngagementReq {
    Name   text       @0
    Target text       @8
    Scope  list<text> @16
    Mode   text       @24
}

struct createFindingReq {
    EngagementID   text @0
    TaskID         text @8
    Title          text @16
    Severity       text @24
    Category       text @32
    CWE            text @40
    MitreTechnique text @48
    MitreTactic    text @56
    Target         text @64
    EvidenceQuote  text @72
    TrafficID      text @80
    Remediation    text @88
}

struct createRuleReq {
    EngagementID text @0
    Name         text @8
    MatchHost    text @16
    MatchPath    text @24
    Action       text @32
}

struct createTaskReq {
    EngagementID text @0
    Title        text @8
    Goal         text @16
    Phase        text @24
}

struct cyberFindingFilter {
    EngagementID text @0
    Severity     text @8
    Status       text @16
}

struct cyberFindingList {
    Data list<bytes> @0
}

struct cyberFindingView {
    ID               text @0
    EngagementID     text @8
    TaskID           text @16
    Title            text @24
    Severity         text @32
    Category         text @40
    CWE              text @48
    MitreTechnique   text @56
    MitreTactic      text @64
    Status           text @72
    Target           text @80
    EvidenceQuote    text @88
    TrafficID        text @96
    Verified         bool @104
    VerificationNote text @112
    Remediation      text @120
    CreatedAt        i64  @128
    UpdatedAt        i64  @136
}

struct cyberHealthView {
    Status  text @0
    Flag    text @8
    Backend text @16
}

struct cyberRuleList {
    Data list<bytes> @0
}

struct cyberRuleView {
    ID           text @0
    EngagementID text @8
    Name         text @16
    MatchHost    text @24
    MatchPath    text @32
    Action       text @40
    Enabled      bool @48
    CreatedAt    i64  @56
}

struct dashboardView {
    Org              text @0
    Stage            text @8
    Engagements      i64  @16
    Tasks            i64  @24
    FindingsTotal    i64  @32
    FindingsVerified i64  @40
    Critical         i64  @48
    High             i64  @56
    Medium           i64  @64
    Low              i64  @72
    PendingApprovals i64  @80
    TrafficCount     i64  @88
    RulesCount       i64  @96
    VerificationRate i64  @104
}

struct decideApprovalReq {
    ID       text @0
    Decision text @8
    Execute  bool @16
}

struct deleteRes {
    Deleted bool @0
    ID      text @8
}

struct dropped {
    Kind    text @0
    ID      text @8
    Deleted bool @16
}

struct engagementFilter {
    EngagementID text @0
}

struct engagementList {
    Data list<bytes> @0
}

struct engagementRef {
    ID text @0
}

struct engagementView {
    ID        text       @0
    Name      text       @8
    Target    text       @16
    Scope     list<text> @24
    Mode      text       @32
    Status    text       @40
    SandboxID text       @48
    CreatedAt i64        @56
    UpdatedAt i64        @64
}

struct evidenceQuery {
    Control text @0
    From    text @8
    To      text @16
    Limit   text @24
}

struct faqList {
    Faq list<bytes> @0
}

struct findingFilter {
    ScanID      text @0
    MinSeverity text @8
    Limit       i64  @16
}

struct findingList {
    Data list<bytes> @0
}

struct findingRef {
    ID text @0
}

struct findingView {
    ID          text       @0
    ScanID      text       @8
    RuleID      text       @16
    RuleName    text       @24
    Severity    text       @32
    Path        text       @40
    Line        i64        @48
    Preview     text       @56
    Fingerprint text       @64
    Commit      text       @72
    Verified    list<bool> @80
    CreatedAt   i64        @88
}

struct frameworkList {
    Frameworks list<bytes> @0
}

struct frameworkRef {
    Framework text @0
}

struct graphNodeView {
    ID        text @0
    TaskID    text @8
    Kind      text @16
    Label     text @24
    Detail    text @32
    Status    text @40
    Severity  text @48
    ParentID  text @56
    CreatedAt i64  @64
}

struct hardeningView {
    Score            i64         @0
    ScopeEnforced    bool        @8
    VerbatimVerified i64         @16
    OpenCritical     i64         @24
    Checks           list<bytes> @32
}

struct healthView {
    Status   text @0
    Provider text @8
}

struct listIn {
    Limit i64 @0
}

struct messageList {
    Data list<bytes> @0
}

struct orgRef {
    Org text @0
}

struct pgpDecryptReq {
    Ciphertext      text @0
    SignerPublicKey text @8
}

struct pgpDecryptView {
    Plaintext         text @0
    KeyID             text @8
    Fingerprint       text @16
    Signed            bool @24
    Verified          bool @25
    SignerFingerprint text @32
}

struct pgpEncryptReq {
    Plaintext          text @0
    RecipientPublicKey text @8
    Sign               bool @16
}

struct pgpEncryptView {
    Ciphertext      text       @0
    RecipientKeyIDs list<text> @8
    Signed          bool       @16
}

struct pgpPublicKeyView {
    PublicKey   text       @0
    KeyID       text       @8
    Fingerprint text       @16
    UIDs        list<text> @24
}

struct pgpSignReq {
    Message  text @0
    Detached bool @8
}

struct pgpSignView {
    SignedMessage text @0
    Detached      bool @8
    KeyID         text @16
    Fingerprint   text @24
}

struct pgpVerifyReq {
    Message   text @0
    Signature text @8
    PublicKey text @16
}

struct pgpVerifyView {
    Valid             bool @0
    SignerKeyID       text @8
    SignerFingerprint text @16
    Plaintext         text @24
    Reason            text @32
}

struct policyList {
    Policies list<bytes> @0
}

struct provisionSandboxReq {
    ID     text @0
    Class  text @8
    TTLSec i64  @16
}

struct recordList {
    Verifications list<bytes> @0
    Accreditation list<bytes> @8
    Disclaimer    text        @16
}

struct recordTrafficReq {
    EngagementID    text @0
    TaskID          text @8
    Method          text @16
    URL             text @24
    Host            text @32
    StatusCode      i64  @40
    RequestHeaders  text @48
    RequestBody     text @56
    ResponseHeaders text @64
    ResponseBody    text @72
    LatencyMS       i64  @80
}

struct ruleList {
    Data list<bytes> @0
}

struct ruleRef {
    ID text @0
}

struct ruleset {
    Status text @0
    Rules  i64  @8
}

struct sandboxView {
    EngagementID text @0
    SandboxID    text @8
    Status       text @16
    Image        text @24
    Workdir      text @32
    CreatedAt    i64  @40
}

struct scanDetail {
    Scan     bytes       @0
    Findings list<bytes> @8
}

struct scanList {
    Data list<bytes> @0
}

struct scanPage {
    Limit i64 @0
}

struct scanRef {
    ID text @0
}

struct scanView {
    ID        text @0
    Project   text @8
    Files     i64  @16
    Findings  i64  @24
    Critical  i64  @32
    High      i64  @40
    Medium    i64  @48
    Low       i64  @56
    CreatedAt i64  @64
}

struct sectionRef {
    Kind text @0
    ID   text @8
}

struct sectionWrite {
    Kind text  @0
    ID   text  @8
    Ord  i64   @16
    Data bytes @24
}

struct subjectList {
    Data list<bytes> @0
}

struct subjectRef {
    ID text @0
}

struct subjectReq {
    Kind  text @0
    Ref   text @8
    Email text @16
    Name  text @24
}

struct submitApprovalReq {
    EngagementID text @0
    TaskID       text @8
    Action       text @16
    Command      text @24
    Target       text @32
    Tool         text @40
}

struct submitReq {
    Project text        @0
    Files   list<bytes> @8
}

struct subprocessorList {
    Subprocessors list<bytes> @0
}

struct taskGraphView {
    Task  bytes       @0
    Nodes list<bytes> @8
}

struct taskList {
    Data list<bytes> @0
}

struct taskRef {
    ID text @0
}

struct taskView {
    ID           text @0
    EngagementID text @8
    Title        text @16
    Goal         text @24
    Status       text @32
    Phase        text @40
    CreatedAt    i64  @48
    UpdatedAt    i64  @56
}

struct trafficFilter {
    EngagementID text @0
    Host         text @8
}

struct trafficList {
    Data list<bytes> @0
}

struct trafficView {
    ID              text @0
    EngagementID    text @8
    TaskID          text @16
    Method          text @24
    URL             text @32
    Host            text @40
    StatusCode      i64  @48
    RequestHeaders  text @56
    RequestBody     text @64
    ResponseHeaders text @72
    ResponseBody    text @80
    LatencyMS       i64  @88
    CreatedAt       i64  @96
}

struct trustCoverage {
    Version    text        @0
    Generated  i64         @8
    Controls   bytes       @16
    Frameworks list<bytes> @24
}

struct trustDocuments {
    Documents list<bytes> @0
}

struct updateFindingReq {
    ID            text @0
    Status        text @8
    EvidenceQuote text @16
    TrafficID     text @24
    Remediation   text @32
}

struct updateList {
    Updates list<bytes> @0
}

struct verificationDecision {
    ID     text @0
    Status text @8
}

struct verificationRef {
    ID text @0
}

struct verificationReq {
    SubjectID text @0
    Kind      text @8
    Ref       text @16
    Email     text @24
    Name      text @32
}

struct verifyFindingReq {
    ID            text @0
    TrafficID     text @8
    EvidenceQuote text @16
}

struct written {
    Kind    text @0
    ID      text @8
    Updated i64  @16
}

interface security {
    # Removes an org-scoped intercept rule.
    delete_cyber_intercept_rules_by_id(req: ruleRef) returns (rep: deleteRes)
    # Removes one record from a section of your organization's trust centre. A
    # record that is not there is a 404, never a silent success. A control that
    # belongs to the deployment's own inventory is removed by a commit, not by a
    # request.
    delete_trust_by_kind_by_id(req: sectionRef) returns (rep: dropped)
    # Returns the org's tracked accreditation-state records, newest
    # first — evidence entries the org keeps, never a platform certification.
    get_compliance_accreditation(req: listIn) returns (rep: accList)
    # Returns one tracked accreditation record.
    get_compliance_accreditation_by_id(req: accreditationRef) returns (rep: accView)
    # AuditRead is the compliance read of the SHARED tamper-evident audit plane —
    # the SOC 2 posture surface (privileged actions: who started/decided what, when). The
    # org is PINNED to the caller's validated org and the rows are narrowed to
    # compliance.* actions. Fail-closed: no principal is a 401, no configured audit
    # store a 501.
    get_compliance_audit(req: auditIn) returns (rep: auditList)
    # Reports subsystem liveness and the wired verification provider. Fail-open
    # on purpose: it never probes the external provider, so a provider outage cannot
    # fail liveness.
    get_compliance_health() returns (rep: healthView)
    # ListRecords is the unified compliance-record view for the org: its verifications
    # and accreditation records together, each provider-reported or tracked, never
    # platform-asserted. PII stays in the subject store; records carry only opaque ids
    # and statuses.
    get_compliance_records(req: listIn) returns (rep: recordList)
    # Returns the org's subjects as PII-MINIMIZED summaries — no name or
    # email, only whether an email is on file. The full record is returned only by the
    # explicit single-subject read.
    get_compliance_subjects(req: listIn) returns (rep: subjectList)
    # Returns one subject WITH its contact PII — the only surface that
    # returns it, and only to the owning org. The response is never cached by any
    # intermediary.
    get_compliance_subjects_by_id(req: subjectRef) returns (rep: Subject)
    # Returns the org's KYC/KYB verifications, newest first — opaque
    # subject references and provider-reported statuses only, no subject PII.
    get_compliance_verifications(req: listIn) returns (rep: checkList)
    # Returns one verification — its opaque subject reference and
    # provider-reported status, no subject PII.
    get_compliance_verifications_by_id(req: verificationRef) returns (rep: checkView)
    # Returns risk-scored action approvals for the caller's org.
    get_cyber_approvals(req: approvalFilter) returns (rep: approvalList)
    # Projects the org's findings onto MITRE ATT&CK tactics and techniques.
    get_cyber_attack(req: engagementFilter) returns (rep: attackMatrixView)
    # Computes prioritized Courses of Action ranked by severity and risk reduction.
    get_cyber_coa(req: engagementFilter) returns (rep: coaView)
    # Aggregates engagements, findings, verbatim proof coverage, risk-gate approvals, and traffic counts for the authenticated org.
    get_cyber_dashboard(req: engagementFilter) returns (rep: dashboardView)
    # Returns every authorized cyber engagement belonging to the caller's org.
    get_cyber_engagements() returns (rep: engagementList)
    # Returns the chronological operator and assistant message transcript for an org-scoped engagement.
    get_cyber_engagements_by_id_messages(req: engagementRef) returns (rep: messageList)
    # Returns org-scoped findings optionally filtered by engagementId, severity, and status.
    get_cyber_findings(req: cyberFindingFilter) returns (rep: cyberFindingList)
    # Evaluates enclave scope enforcement, verbatim proof coverage, and unresolved critical risk.
    get_cyber_hardening(req: engagementFilter) returns (rep: hardeningView)
    # Returns liveness status for the native Hanzo Cyber cloud subsystem.
    get_cyber_health() returns (rep: cyberHealthView)
    # Returns scope and intercept governance rules for the caller's org.
    get_cyber_intercept_rules(req: engagementFilter) returns (rep: cyberRuleList)
    # Returns cyber tasks belonging to the caller's org, optionally filtered by engagementId.
    get_cyber_tasks(req: engagementFilter) returns (rep: taskList)
    # Returns a task together with its ordered GOAL -> INTENT -> FINDING -> HINT reasoning graph.
    get_cyber_tasks_by_id_graph(req: taskRef) returns (rep: taskGraphView)
    # Returns captured HTTP exchanges belonging to the caller's org.
    get_cyber_traffic(req: trafficFilter) returns (rep: trafficList)
    # Returns everything inside one container image, addressed by its digest
    # or by its image ref.
    # Each component comes back with its name, version, type, package URL and license.
    # This read is GLOBAL, not tenant-scoped, and deliberately so: a bill of materials
    # belongs to a content-addressed digest rather than to an org, so every caller
    # deploying the same image resolves the same components, and nothing tenant-owned
    # is exposed by it. It still requires an attested caller — global is not public —
    # and answers 401 without one. Ingest is the closed half of the pair.
    # A miss is not the end of the lookup. The registry is the source of truth, so an
    # unmaterialized ref is pulled from the SBOM attached to that image, persisted, and
    # answered from the store — the first read of a freshly built image pays for the
    # pull, later ones do not. The pull reads OUR registries and nothing else, which is
    # what makes one shared answer trustworthy for every tenant: an attached document
    # is whoever controls that repository speaking, so a ref outside them answers 404
    # rather than a stranger's account of what is in their image. A bare digest with no
    # repository is not pullable and answers an honest 404, as does a ref with no
    # attached document. Repeated ingests collapse to the latest, components come back
    # ordered by type then name, and a result over 5000 components is capped with
    # `truncated` set. When the datastore is not connected the answer is 503 rather
    # than a fabricated empty image.
    get_sbom_by_wildcard1(req: SbomRef) returns (rep: SbomView)
    # Health is a pure liveness probe: the service is up; datastore reflects whether
    # the datastore store is connected. Not JWT-gated, always 200 (a disconnected
    # datastore is degraded-but-alive; the data endpoints report that as 503).
    get_sbom_health() returns (rep: SbomHealth)
    # Is the org's findings — rule, severity, path, line, masked preview
    # and fingerprint — newest first, across scans or within one.
    # A minSeverity outside critical|high|medium|low is refused rather than quietly
    # ignored, so a filter typo cannot read as "no findings". Strictly org-scoped, and
    # a caller with no validated org is refused.
    get_security_findings(req: findingFilter) returns (rep: findingList)
    # Returns a single finding: which rule fired, where (path and line),
    # the masked preview and the SHA-256 fingerprint of the secret — the raw secret is
    # not stored and cannot be read back.
    # Scoped to the caller's org, and a finding belonging to another org is the same
    # 404 as one that never existed.
    get_security_findings_by_id(req: findingRef) returns (rep: findingView)
    # Reports that the scanning subsystem is serving and how many
    # secret-detection rules the engine holds.
    # It has no external dependency — the answer is ok whenever the findings store
    # opened — so it measures this process rather than anything downstream. It reads
    # no tenant: a prober that sends no principal is answered, not refused.
    get_security_health() returns (rep: ruleset)
    # Returns the caller organization's ASCII-armored OpenPGP public
    # key, key ID, fingerprint, and user IDs derived from its KMS-custodied key.
    # Private key material is never unlocked or returned.
    get_security_pgp_public_key() returns (rep: pgpPublicKeyView)
    # Is the secret-detection catalog the engine scans with.
    # It returns every rule a scan can fire — the id, name and severity a finding
    # cites — so a caller can render or triage results without hard-coding the
    # catalog. It is the same for everyone and discloses nothing tenant-specific, so
    # it carries no org scope.
    get_security_rules() returns (rep: ruleList)
    # Is the org's scan history, newest first, each as the same summary the
    # submission answered — files read, findings fired, tally by severity.
    # Strictly org-scoped: a caller only ever sees its own scans, and one with no
    # validated org is refused.
    get_security_scans(req: scanPage) returns (rep: scanList)
    # Returns one scan together with every finding on it, so the detail view
    # is one round-trip rather than a list call per scan. The findings carry masked
    # previews and fingerprints, never secrets.
    # Scoped to the caller's org: a scan id belonging to another org is the same 404
    # as an id that never existed, so a ruleset learns nothing about what exists
    # elsewhere. No validated org is refused.
    get_security_scans_by_id(req: scanRef) returns (rep: scanDetail)
    # Reads YOUR organization's whole trust centre, including the addresses of your
    # own gated documents. Same shape as the published endpoint; the difference is that
    # this one is resolved from your validated bearer and shows you your own
    # artifacts.
    get_trust() returns (rep: centre)
    # Lists every control your organization publishes, with the counts.
    # A control names what it asserts, the mechanism behind it, the repository and
    # file where that mechanism is enforced, how it is verified, and the framework
    # clauses it maps to. Status is automated, partial or absent — and an absent one
    # still names the clause it would satisfy, which is a roadmap, while never
    # moving a coverage number.
    get_trust_controls() returns (rep: controlList)
    # Reads one control by id.
    get_trust_controls_by_id(req: controlRef)
    # Reads coverage: per framework, how many clauses have an automated control
    # behind them, how many are partial, and how many have none — each carrying the
    # unit it is counted in, because "12 of 20" is not a fact until you know what
    # the 20 are.
    # Nothing here is a verdict. There is no boolean, and a control that only a
    # person has read counts one rung weaker than it claims to be, because only a
    # check that can FAIL is evidence.
    get_trust_coverage() returns (rep: trustCoverage)
    # Reads one framework clause by clause: every clause the standard publishes,
    # what covers it, and which controls stand behind it — so a coverage number can
    # be checked line by line rather than taken on trust.
    get_trust_coverage_by_framework(req: frameworkRef) returns (rep: clauseCoverage)
    # Lists your organization's documents. Because this is your own centre, a gated
    # artifact carries its address here; through the published endpoint it does not.
    get_trust_documents() returns (rep: trustDocuments)
    # Reads the audit rows that stand behind one control, over a window.
    # The inventory decides what evidences what: a control names the audit actions
    # that are its trail, and this resolves the control id to those actions and
    # reads them. So evidence cannot drift from the inventory, and it is scoped to
    # your own organization — the query carries no organization field for a caller
    # to fill in.
    # A control that nothing in the trail evidences says so plainly rather than
    # answering an empty page, because an empty page reads like a clean quarter. A
    # deployment with no audit store answers 501 and says the trail was not read,
    # for the same reason.
    get_trust_evidence(req: evidenceQuery)
    # Lists your knowledge base — the questions a reviewer asks, answered once.
    get_trust_faq() returns (rep: faqList)
    # Lists the frameworks coverage is computed against, and how many clauses each
    # publishes. That count is the denominator of every coverage number, which is
    # what keeps an uncovered clause visible instead of dropping out of the
    # fraction.
    get_trust_frameworks() returns (rep: frameworkList)
    # Lists your organization's published policies.
    get_trust_policies() returns (rep: policyList)
    # Reads your organization's trust-centre profile — the name, tagline and
    # summary a visitor sees, whether the centre is published, and where to send
    # somebody who wants a gated document.
    get_trust_profile()
    # Reads a published trust centre — the whole thing in one answer: the
    # organization's profile, its control inventory, coverage computed against each
    # framework's whole published clause list, its documents, subprocessors,
    # policies, knowledge base, updates and risk profile.
    # This is the PUBLIC endpoint and needs no credential, because a published trust
    # centre is a public document. It answers only for an organization that has
    # published one — an organization that has not is not found rather than empty,
    # since an empty centre and a centre nobody meant to show read the same and are
    # not the same thing.
    # A gated document appears here with its title, its type and its date and NO
    # address: the listing says the artifact exists and that reading it takes a
    # grant. Nothing an independent auditor signed is ever released through this
    # endpoint.
    get_trust_published_by_org(req: orgRef) returns (rep: centre)
    # Reads your risk profile — the label and value pairs describing what your
    # organization handles and how.
    get_trust_risk()
    # Lists the third parties your organization sends data to, each naming what it
    # is for.
    get_trust_subprocessors() returns (rep: subprocessorList)
    # Lists your trust-centre updates, newest as you ordered them.
    get_trust_updates() returns (rep: updateList)
    # Updates a finding's status, bound traffic, evidence quote, or remediation text.
    patch_cyber_findings_by_id(req: updateFindingReq) returns (rep: cyberFindingView)
    # Records an ASSERTED accreditation state for a subject — the
    # subject's own assertion, with no verifier. Every CONFIRMED state
    # (provider_verified, reviewer_confirmed) and every rejected/expired state is a
    # DECISION recorded via the decision endpoint, attributed to the reviewer — a
    # create can never stamp a confirmation. The underlying figures (income, net
    # worth) are never stored; only the method, category, and state.
    post_compliance_accreditation(req: accreditationReq) returns (rep: accView)
    # Records an org reviewer's decision on an accreditation
    # record — a reviewer confirmation, a provider verification the reviewer has
    # evidence of (a CPA/attorney letter, a verifier report), a rejection, or an
    # expiry. ROLE-GATED (an org admin or platform reviewer) and ATTRIBUTED: the
    # reviewer's identity is recorded as ReviewerSub and audited. Human-in-the-loop:
    # the platform never confirms on its own, and even a provider_verified state
    # carries the reviewer who recorded it.
    post_compliance_accreditation_by_id_decision(req: accreditationDecision) returns (rep: accView)
    # Records a party the org is verifying as part of its own
    # onboarding/compliance — a team member, vendor, customer, or counterparty. The
    # subject's contact PII (name/email) is sealed at rest and returned only to the
    # owning org; downstream records reference the subject by opaque id.
    post_compliance_subjects(req: subjectReq) returns (rep: Subject)
    # Begins a KYC/KYB verification of a subject through the wired
    # provider — an existing subject by id, or one created inline from the request.
    # The returned status is provider-reported and never terminal on a fresh start:
    # starting a verification can never yield a verified record, and a provider error
    # is a 502, never a verification.
    post_compliance_verifications(req: verificationReq) returns (rep: checkView)
    # Records a privileged reviewer's MANUAL decision on a
    # verification — the human-in-the-loop path, and the ONLY route to a passing status
    # when no real provider is wired. It produces a DISTINCT reviewer_confirmed, never
    # a provider_verified (a provider decision is the provider's to report, via the
    # webhook or a reconcile), and it is ROLE-GATED (an org admin or platform reviewer)
    # AND ATTRIBUTED (the reviewer's user id is DecidedBy), so a manual pass is always
    # accountable.
    post_compliance_verifications_by_id_decision(req: verificationDecision) returns (rep: checkView)
    # Polls the wired provider for its current decision and
    # records it, ATTRIBUTED to the provider — the internal PULL reconcile. For the
    # Manual provider the check stays pending; for a hosted provider it reflects the
    # provider's settled status. A poll error is a 502, never a verification.
    post_compliance_verifications_by_id_refresh(req: verificationRef) returns (rep: checkView)
    # Evaluates a proposed cyber action with deterministic risk scoring and queues it for human approval.
    post_cyber_approvals(req: submitApprovalReq) returns (rep: approvalView)
    # Records a human Approve, Deny, or Always-Allow decision on a queued risk-gate approval.
    post_cyber_approvals_by_id_decide(req: decideApprovalReq) returns (rep: approvalView)
    # Creates a new org-scoped cyber engagement workspace with explicit target scope.
    post_cyber_engagements(req: createEngagementReq) returns (rep: engagementView)
    # Processes an operator prompt or sandbox command with scope enforcement, risk-gate approvals, and isolated sandbox execution.
    post_cyber_engagements_by_id_chat(req: chatEngagementReq) returns (rep: chatEngagementRes)
    # Provisions or resumes an isolated org-scoped sandbox for an engagement via the sandbox plane.
    post_cyber_engagements_by_id_sandbox(req: provisionSandboxReq) returns (rep: sandboxView)
    # Records a security finding inside an authorized engagement.
    post_cyber_findings(req: createFindingReq) returns (rep: cyberFindingView)
    # Performs deterministic verbatim substring verification of a finding's evidenceQuote against its bound captured HTTP traffic record.
    post_cyber_findings_by_id_verify(req: verifyFindingReq) returns (rep: cyberFindingView)
    # Adds a scope or intercept governance rule for the caller's org.
    post_cyber_intercept_rules(req: createRuleReq) returns (rep: cyberRuleView)
    # Creates a cyber task and initializes its root GOAL node in the reasoning graph.
    post_cyber_tasks(req: createTaskReq) returns (rep: taskView)
    # Appends an intent, finding, hint, or action node to a task's reasoning graph.
    post_cyber_tasks_by_id_nodes(req: addGraphNodeReq) returns (rep: graphNodeView)
    # Stores a captured HTTP exchange for inspection and verbatim finding proof binding.
    post_cyber_traffic(req: recordTrafficReq) returns (rep: trafficView)
    # Persists a CycloneDX SBOM's components keyed by image digest. Gated to a
    # validated SuperAdmin (owner == AdminOrg) — the canonical cloud super-admin
    # check, which the build fleet / CI carries. Re-ingest is idempotent: rows share
    # the (digest, name, version, purl) ORDER BY, so ReplacingMergeTree keeps the
    # latest by ingested_at (and resolve reads FINAL).
    post_sbom(req: SbomIngest) returns (rep: SbomIngested)
    # Decrypts an ASCII-armored OpenPGP message using the organization's
    # KMS-sealed security key inside the server process, so private key material
    # never leaves KMS/cloud or enters an agent prompt.
    # Requires org admin, SuperAdmin, or org machine-client authority (such as
    # hanzo-grok-bot or hanzo-cyber-security). Every call is recorded in the
    # organization's audit trail without storing plaintext or ciphertext.
    post_security_pgp_decrypt(req: pgpDecryptReq) returns (rep: pgpDecryptView)
    # Encrypts plaintext to a recipient's ASCII-armored OpenPGP public
    # key (or the caller organization's own public key when RecipientPublicKey is
    # omitted), optionally embedding a signature from the organization's KMS key.
    post_security_pgp_encrypt(req: pgpEncryptReq) returns (rep: pgpEncryptView)
    # Signs a message with the organization's KMS-sealed security key
    # inside the server process, returning either a clearsigned block (default) or an
    # ASCII-armored detached signature.
    # Requires org admin, SuperAdmin, or org machine-client authority. Every
    # signature is recorded in the audit trail.
    post_security_pgp_sign(req: pgpSignReq) returns (rep: pgpSignView)
    # Verifies either an ASCII-armored clearsigned message or a plaintext
    # message paired with a detached ASCII-armored signature against a supplied
    # public key or the caller organization's own KMS key.
    post_security_pgp_verify(req: pgpVerifyReq) returns (rep: pgpVerifyView)
    # Runs the detection engine over a batch of files and answers 201 with
    # the scan summary: how many files were read, how many findings fired, and the
    # tally by severity.
    # THE SUBMITTED CONTENT IS NEVER STORED. It is scanned in memory; what persists is
    # the finding — its rule, its path and line, a MASKED preview (first and last
    # characters kept, the middle starred) and the SHA-256 fingerprint of the raw
    # secret. The fingerprint is what makes the same secret recognisable across scans
    # and after rotation without the secret ever being written down.
    # It requires a validated org, which scopes the stored scan and every finding on
    # it; a caller with no org is refused. Bounded at 500 files and 8 MiB of total
    # content per submission — split a larger tree across scans. One scan is one
    # metered unit, and the scan is recorded in the audit log with its tally, never
    # with its findings.
    post_security_scans(req: submitReq) returns (rep: scanView)
    # Writes one record into a section of YOUR organization's trust centre —
    # profile, control, document, subprocessor, policy, faq, update or risk.
    # A control written here is held to exactly the rule a control committed to the
    # deployment's own inventory is held to, by the same validator: its prose may
    # not claim a certificate and may not name a framework (a framework belongs in
    # the mappings, where it arrives attached to a number), anything short of
    # automated must say what is missing, and a mapping to a clause no framework
    # declares is refused rather than scored as nothing.
    # A document defaults to GATED. An artifact an independent auditor signed — an
    # attestation report, a certificate, a penetration test, an auditor letter —
    # cannot be made public at all; it is released through a grant. A
    # self-assessment can, because the organization is the one attesting it.
    # The deployment's OWN control inventory is governed in git and is not writable
    # here: naming one of its ids is a conflict, not an overwrite.
    put_trust_by_kind_by_id(req: sectionWrite) returns (rep: written)
}

# ---------------------------------------------------------------------
# 73 op(s) here. What follows is what this schema does not carry.
#
# blocked (1) — the op is absent; the field has no wire form:
#   get_compliance_status  statusView.Verifications  compliance.verificationTally  (reaches one)
#
# opaque (37) — crosses, arrives without its name:
#   SbomView.Components  sbom.SbomComponent (list element)
#   accList.Data  compliance.accView (list element)
#   approvalList.Data  cyber.approvalView (list element)
#   attackMatrixView.Techniques  cyber.attackTechniqueView (list element)
#   auditList.Data  audit.Wire (list element)
#   centre.Coverage  trust.coverRow (list element)
#   centre.Documents  trust.docRow (list element)
#   centre.Frameworks  trust.frameworkRow (list element)
#   centre.Inventory  trust.trustTally
#   chatEngagementRes.Approval  cyber.approvalView
#   chatEngagementRes.AssistantMessage  cyber.messageView
#   chatEngagementRes.UserMessage  cyber.messageView
#   checkList.Data  compliance.checkView (list element)
#   clauseCoverage.Clauses  trust.clauseRow (list element)
#   coaView.Data  cyber.coaItemView (list element)
#   cyberFindingList.Data  cyber.cyberFindingView (list element)
#   cyberRuleList.Data  cyber.cyberRuleView (list element)
#   engagementList.Data  cyber.engagementView (list element)
#   findingList.Data  security.findingView (list element)
#   frameworkList.Frameworks  trust.frameworkRow (list element)
#   hardeningView.Checks  cyber.hardeningCheckView (list element)
#   messageList.Data  cyber.messageView (list element)
#   recordList.Accreditation  compliance.accView (list element)
#   recordList.Verifications  compliance.checkView (list element)
#   ruleList.Data  detect.RuleView (list element)
#   scanDetail.Findings  security.findingView (list element)
#   scanDetail.Scan  security.scanView
#   scanList.Data  security.scanView (list element)
#   subjectList.Data  compliance.subjectSummary (list element)
#   submitReq.Files  security.scan (list element)
#   taskGraphView.Nodes  cyber.graphNodeView (list element)
#   taskGraphView.Task  cyber.taskView
#   taskList.Data  cyber.taskView (list element)
#   trafficList.Data  cyber.trafficView (list element)
#   trustCoverage.Controls  trust.trustTally
#   trustCoverage.Frameworks  trust.coverRow (list element)
#   trustDocuments.Documents  trust.docRow (list element)
#
# renamed (1) — spelled differently here than on every other surface:
#   get_security_pgp_public-key  ->  get_security_pgp_public_key
