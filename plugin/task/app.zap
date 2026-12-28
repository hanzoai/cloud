# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package task

struct boardView {
    ID          text @0
    Org         text @8
    Key         text @16
    Name        text @24
    Description text @32
    CreatedAt   i64  @40
    UpdatedAt   i64  @48
}

struct channelRef {
    Channel text @0
    Project text @8
}

struct commentList {
    Data list<bytes> @0
    Home text        @8
}

struct issueClaim {
    Key text @0
    Num i64  @8
}

struct issueEdit {
    Key         text       @0
    Num         i64        @8
    Title       text       @16
    Description text       @24
    Status      text       @32
    Priority    text       @40
    Assignee    list<text> @48
    Comment     text       @56
    Reply       bytes      @64
}

struct issueHit {
    Project  text @0
    Number   i64  @8
    Kind     text @16
    Source   text @24
    Repo     text @32
    Channel  text @40
    Title    text @48
    Status   text @56
    Priority text @64
    Assignee text @72
    URL      text @80
}

struct issueHits {
    Issues list<bytes> @0
    Count  i64         @8
}

struct issueQuery {
    Key           text @0
    Status        text @8
    Kind          text @16
    Repo          text @24
    Label         text @32
    Source        text @40
    Scheduled     bool @48
    WorkflowID    text @56
    OpportunityID text @64
}

struct issueRef {
    Key text @0
    Num i64  @8
}

struct issueSearch {
    Q        text @0
    Project  text @8
    Status   text @16
    Kind     text @24
    Repo     text @32
    Channel  text @40
    Source   text @48
    Assignee text @56
    Limit    i64  @64
}

struct issueView {
    ID                text       @0
    Identifier        text       @8
    ProjectKey        text       @16
    Number            i64        @24
    Num               i64        @32
    OrgID             text       @40
    Kind              text       @48
    Source            text       @56
    Repo              text       @64
    ExtRef            text       @72
    Title             text       @80
    Description       text       @88
    Status            text       @96
    Priority          text       @104
    Assignee          text       @112
    Labels            list<text> @120
    StartAt           i64        @128
    DueAt             i64        @136
    CreatedAt         i64        @144
    UpdatedAt         i64        @152
    URL               text       @160
    Stage             text       @168
    WorkflowID        text       @176
    OpportunityID     text       @184
    FlowRunID         text       @192
    CheckpointDigest  text       @200
    PayloadHash       text       @208
    IdempotencyKey    text       @216
    ApprovalID        text       @224
    ApprovalReceiptID text       @232
    CommsReceiptID    text       @240
    ContractReceiptID text       @248
    CompletedAt       text       @256
}

struct newIssue {
    Key            text  @0
    Title          text  @8
    Description    text  @16
    Status         text  @24
    Priority       text  @32
    Reply          bytes @40
    IdempotencyKey text  @48
}

struct projectRef {
    Key text @0
}

interface task {
    # Returns a board's issues — work items with their column, priority,
    # assignee, labels and schedule.
    # WHICH board is a filter, not an address. Bound to a repository (the key from
    # the path) it is that project's board; left unbound it is the org's whole
    # board; narrowed by label it is a board smaller than any repository — which is
    # the only way an app that lives as a directory inside a shared repository can
    # have one. Every combination is the same rows through the same projection, so
    # no two boards can disagree about what a column means.
    # The column is a LABEL on Hanzo Factory, so the board and Hanzo Factory web UI are the
    # same object seen twice: relabelling in either moves the card in both. A closed
    # issue reads as done whatever its labels say.
    get_task_board(req: issueQuery)
    # Answers across every project in the org.
    # The org comes from the validated principal and never from the request: a
    # caller able to name the org could read another tenant's backlog, and a search
    # is exactly the shape that would quietly return it.
    get_task_issues(req: issueSearch) returns (rep: issueHits)
    # Returns the boards of your org — the places your work actually
    # is. The key addresses the board's issues.
    # A BOARD IS A PLACE WORK IS, not an object somebody provisioned. So the list is
    # assembled from the work itself: the repositories your org has filed issues on,
    # plus the boards the index holds. A repository with nothing on it is not in the
    # list and is still perfectly addressable — GET /projects/<name> reads it and a
    # create files into it — so nothing is lost by leaving it out.
    # Measured, which is why: reading Hanzo Factory's whole repository inventory put 745
    # boards here, of which all but a handful were vendored forks and mirrors
    # (.github, .profile, DOMPurify, BoatAttack) that will never carry this org's
    # work. A list that long is not a list — the estate's real roadmap was in it
    # somewhere and no one could see it.
    # Hanzo Factory half is Hanzo Factory's answer for your own account, so two people in
    # one org can legitimately see different boards.
    get_task_projects()
    # Returns one board of your org by its key — the repository name.
    # 404 when your org has no repository under that key, or when your own forge
    # account cannot see it.
    get_task_projects_by_key(req: projectRef) returns (rep: boardView)
    # Returns a board's issues — work items with their column, priority,
    # assignee, labels and schedule.
    # WHICH board is a filter, not an address. Bound to a repository (the key from
    # the path) it is that project's board; left unbound it is the org's whole
    # board; narrowed by label it is a board smaller than any repository — which is
    # the only way an app that lives as a directory inside a shared repository can
    # have one. Every combination is the same rows through the same projection, so
    # no two boards can disagree about what a column means.
    # The column is a LABEL on Hanzo Factory, so the board and Hanzo Factory web UI are the
    # same object seen twice: relabelling in either moves the card in both. A closed
    # issue reads as done whatever its labels say.
    get_task_projects_by_key_issues(req: issueQuery)
    # Returns ONE work item in full — its description included.
    # The list reads answer a board, and a board is a summary: the description is
    # where the actual content of a work item lives — what an issue asks for, what
    # an epic's acceptance criteria are — and no read on this surface returned it.
    # The address is the one PATCH already accepts, so an item you can move is now
    # an item you can read.
    # It reads Hanzo Factory directly rather than filtering the org fan-out, then falls
    # back to the index for a board Hanzo Factory has never heard of — the same order,
    # and the same reason, as GetProject: a row is one kind of thing however it came
    # to exist, so a caller does not have to know which store it is in to fetch it.
    get_task_projects_by_key_issues_by_num(req: issueRef) returns (rep: issueView)
    # Is one issue's conversation, oldest first, read as the caller.
    # An issue that lives on GitHub names its home and is read there.
    get_task_projects_by_key_issues_by_num_comments(req: issueRef) returns (rep: commentList)
    # Edits a work item — rename it, rewrite it, move it to another
    # column, re-prioritise it, hand it to somebody, or comment on it. Absent fields
    # are left alone. An issue on GitHub is edited there.
    # MOVING A CARD IS A RELABEL. The column lives in Hanzo Factory's label set, so the
    # move replaces that set rather than writing a status column here that a
    # Factory-side change could contradict. Moving to `done` also CLOSES the issue,
    # because a done card and an open issue are a contradiction.
    # Assigning it to `agent` hands it to the coding agent: see `assignee`.
    patch_task_projects_by_key_issues_by_num(req: issueEdit) returns (rep: issueView)
    # Opens a work item on the board, filed as YOU, where the
    # repository lives: an issue on the deployment's forge, or on GitHub for a
    # repository Hanzo Factory mirrors from there or does not hold at all. Answers 201
    # with the card: its `number`, its `id`, and the issue's address as `url`. A
    # create that cannot say what it made answers 502, never an empty 2xx.
    # The column and priority are written as LABELS, which is what makes the card
    # and the issue the same object: someone relabelling in the web UI has moved
    # your card.
    # Asked for in a chat thread, the issue is bound to that thread, and what
    # happens to it on GitHub is said there.
    post_task_projects_by_key_issues(req: newIssue) returns (rep: issueView)
    # Takes an issue: it becomes yours and it moves to in_progress.
    # The holder is the CALLER, never an argument. "Assign this to someone else" is
    # a different act with different authority, and it already exists as a PATCH;
    # conflating them would let anyone hand work to anyone by naming them.
    # Claiming something already held by someone else is refused rather than
    # silently taken — two agents on one issue is the failure this prevents, and a
    # claim that quietly wins a race is worse than one that says no.
    post_task_projects_by_key_issues_by_num_claim(req: issueClaim) returns (rep: issueHit)
}

# ---------------------------------------------------------------------
# 10 op(s) here. What follows is what this schema does not carry.
#
# blocked (1) — the op is absent; the field has no wire form:
#   get_task_channels_by_channel  channelWork.Status  map[string]int  (map)
#
# opaque (4) — crosses, arrives without its name:
#   commentList.Data  task.comment (list element)
#   issueEdit.Reply  client.Reply
#   issueHits.Issues  task.issueHit (list element)
#   newIssue.Reply  client.Reply
