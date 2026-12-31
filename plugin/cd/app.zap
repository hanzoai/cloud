# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package cd

struct AppRelease {
    Number     i64         @0
    State      text        @8
    Current    bool        @16
    Reason     text        @24
    Author     text        @32
    Note       text        @40
    Commit     text        @48
    Images     list<bytes> @56
    CreatedAt  text        @64
    StartedAt  text        @72
    FinishedAt text        @80
}

struct AppReleases {
    Name     text        @0
    Releases list<bytes> @8
}

struct CDPlane {
    Applications list<bytes> @0
}

struct DeployApplyOut {
    App       text @0
    Namespace text @8
    Kind      text @16
    Release   i64  @24
    State     text @32
    Objects   i64  @40
}

struct Live {
    Services list<bytes> @0
    Live     list<bool>  @8
}

struct Release {
    Service  text        @0
    Repo     text        @8
    Stuck    text        @16
    Pinned   bytes       @24
    Live     bytes       @32
    Sync     text        @40
    Health   text        @48
    Drift    list<text>  @56
    Head     bytes       @64
    Versions list<bytes> @72
}

struct adoptIn {
    Name      text        @0
    Namespace text        @8
    Objects   list<bytes> @16
    Probe     list<text>  @24
}

struct appRef {
    Name text @0
}

struct argoClusterList {
    Metadata bytes       @0
    Items    list<bytes> @8
}

struct argoRevisionMetadata {
    Author        text       @0
    Date          text       @8
    Tags          list<text> @16
    Message       text       @24
    SignatureInfo text       @32
}

struct deployHealth {
    Service text       @0
    Status  text       @8
    K8s     list<bool> @16
    CRD     list<bool> @24
}

struct listApplicationsIn {
    Include text @0
}

struct liveQuery {
    Service text @0
    Commit  text @8
}

struct releaseQuery {
    Service  text @0
    Repo     text @8
    Versions i64  @16
}

struct revisionRef {
    Name     text @0
    Revision text @8
}

struct sessionEnded {
    LoggedIn bool @0
    LoginURL text @8
}

struct sessionUser {
    Groups    list<text> @0
    Iss       text       @8
    LoggedIn  bool       @16
    LoginURL  text       @24
    LogoutURL text       @32
    Username  text       @40
}

struct syncRef {
    Name     text @0
    Revision text @8
}

struct versionMessage {
    BuildDate text @0
    Compiler  text @8
    GoVersion text @16
    Platform  text @24
    Version   text @32
}

interface cd {
    # Lists the apps CD keeps: the release each one is held at, whether the
    # cluster matches it, how healthy it is, and its newest releases with how each ended.
    # An app is put here by POST /v1/cd/applications/{name}/adopt and changed by
    # POST /v1/cd/applications/{name}/releases. This reads the store and nothing else, so it
    # answers while the cluster does not.
    # A platform SuperAdmin sees every app; an org member sees the apps in its own org's
    # namespaces.
    get_cd() returns (rep: CDPlane)
    # Lists an app's releases, newest first: what each ran, who made it,
    # and how it ended.
    # Scoped as the application is: a SuperAdmin reads any app, an org member only an app in
    # its own org's namespaces, and any other name is a 404.
    get_cd_applications_by_name_releases(req: appRef) returns (rep: AppReleases)
    # Returns the argocd RevisionMetadata for one revision
    # of one application — what the detail view shows beside a revision.
    # An App CR is IMAGE-pinned rather than commit-pinned: the deploy names an image
    # tag, and the git source this projection reports is the display-only manifest
    # repo, not the application's own source. Nothing in this process can read a
    # commit's author or message for an arbitrary revision. So rather than 404 (which
    # the SPA turns into an error toast) or invent a git author, it answers the
    # HONEST minimum: date is when the App CR was created, message is the revision
    # asked for — with the empty revision and "HEAD" resolving to the image tag the
    # CR declares — and author is empty. An over-long revision is truncated before it
    # is echoed back.
    # Tenant-scoped exactly like the application read.
    get_cd_applications_by_name_revisions_by_revision_metadata(req: revisionRef) returns (rep: argoRevisionMetadata)
    # Returns the argocd ClusterList of the destinations the
    # caller's applications reconcile into: one entry per distinct destination
    # server, carrying the count of applications reconciling into it. The in-cluster
    # destination is always present, so an empty fleet still answers one cluster, and
    # no cluster credential can appear — the projected type physically has no config
    # field.
    # It is TENANT-SCOPED and reads the SAME App CRs the applications list reads: a
    # platform SuperAdmin counts the whole fleet, a validated org member counts only
    # its own org's applications, anyone else is refused.
    get_cd_clusters() returns (rep: argoClusterList)
    # Reports whether this deployment can observe the delivery plane.
    # 200 only when the Kubernetes API answers AND the App custom resource is served;
    # 503 with the same shape otherwise, naming which half failed. It reports BOOLEANS
    # and never the underlying error, because the route is unauthenticated — liveness
    # must be probe-able without a token — and a raw client error can disclose the
    # apiserver address or an RBAC detail. That detail is logged server-side instead.
    get_cd_health() returns (rep: deployHealth)
    # Answers, for each app the caller may see, what it is running and whether that is
    # what its current release says: the images its pods run (tag, digest, and the source
    # commit and repository each was built from where the registry answers it), the release
    # it is held at, CD's sync and health verdicts, the image that release declares, what
    # disagrees, and the image to go back to.
    # `service` lists one app. `commit` — at least seven hex characters of a sha — adds a
    # top-level `live`: whether any listed app runs an image built from that commit. A value
    # the registry has not yet answered is left out of this answer and read again on the
    # next. Read-only, and scoped as /v1/cd is.
    get_cd_live(req: liveQuery) returns (rep: Live)
    # Answers why a service is, or is not, live: for the newest versions
    # claimed in its source repository, the commit each names, whether the
    # pipeline's runs on it passed and which jobs failed with the lines that say
    # why, whether an image of it was smoked, whether CD's current release is it, and whether
    # it is what the pods run — and stuck, one sentence saying where the newest
    # version stopped.
    # The service is scoped exactly as live is; its source repository is read off
    # the image it runs unless repo names it, and is read from Hanzo Factory as the
    # caller, in a namespace the caller's org owns.
    get_cd_release(req: releaseQuery) returns (rep: Release)
    # Answers "is this browser signed in, and if not where does it
    # sign in?" — the dashboard SPA's bootstrap question, and the only route on this
    # plane that answers for an anonymous caller.
    # The anonymous answer carries loggedIn:false and a URL and NOTHING else: no
    # username, no org, no groups, no issuer, no hint about who the caller might be or
    # what exists in the cluster. Answering it costs nothing (the caller already knows
    # whether it holds a cookie) and withholding it costs the whole sign-in journey.
    # The predicate is the platform SuperAdmin fact — the SAME one every other route
    # here gates on, minted from a validated principal whose org is the reserved admin
    # org — so a validated-but-not-SuperAdmin caller is reported as NOT signed in,
    # which is the truth as this console defines it: they cannot use it.
    get_cd_session_userinfo() returns (rep: sessionUser)
    # Returns the argocd VersionMessage the dashboard SPA reads at
    # bootstrap. There is no argocd binary behind this plane — it is a projection
    # over operator App CRs — so the fields say so rather than describing a build:
    # Version names the projection, BuildDate is the moment this response was
    # generated, and Compiler/Platform/GoVersion are the constants the SPA tolerates
    # rather than facts about this process. Platform SuperAdmin only.
    get_cd_version() returns (rep: versionMessage)
    # Hands CD an app that already runs. It reads the named live
    # objects and records them, exactly as they run, as the app's current release. The
    # cluster is not changed.
    # From then on CD keeps those objects at the current release: a change made around it is
    # undone within five minutes, unless the workload is annotated hanzo.ai/hold. Adopting an
    # app again records what runs now as a new release, which is how a change made by hand is
    # kept, or an object is added.
    # Every object must live in the app's namespace. A Secret is refused, since KMS holds
    # those, and so is an object another controller owns or another app declares. A replica
    # count something else scales is left to it. 404 names an object that does not run; 409
    # is an app with a release still rolling out. Platform SuperAdmin only.
    post_cd_applications_by_name_adopt(req: adoptIn) returns (rep: AppRelease)
    # Ends the console session on this host.
    # It clears this console's session cookie and answers the signed-out state with
    # the sign-in URL to start again. IAM's own session is untouched — this ends the
    # console session only, so signing back in may not prompt for credentials.
    # It is a POST because it CHANGES STATE. As a GET it was reachable by a
    # cross-site top-level navigation, which a SameSite=Lax cookie still rides, so
    # any page could sign a SuperAdmin out; a POST is not carried cross-site by that
    # cookie. It reads no request body and takes no argument: the session it ends is
    # the one the request already carries.
    post_cd_logout() returns (rep: sessionEnded)
}

# ---------------------------------------------------------------------
# 11 op(s) here. What follows is what this schema does not carry.
#
# blocked (13) — the op is absent; the field has no wire form:
#   get_cd_applications  argoAppList.Items  []deploy.argoApp  (no wire form)
#   get_cd_applications_by_name  argoApp.Metadata  deploy.argoMeta  (reaches one)
#   get_cd_applications_by_name_resource-tree  argoTree.Hosts  []interface {}  (no wire form)
#   get_cd_applications_by_name_syncwindows  argoSyncWindows.ActiveWindows  []interface {}  (no wire form)
#   get_cd_applications_by_name_syncwindows  argoSyncWindows.AssignedWindows  []interface {}  (no wire form)
#   get_cd_projects  argoProjectList.Items  []deploy.argoProject  (no wire form)
#   get_cd_settings  consoleSettings.Help  struct { BinaryUrls map[string]string "json:\"binaryUrls\""; ChatText string "json:\"chatText\""; ChatUrl string "json:\"chatUrl\"" }  (reaches one)
#   get_cd_stream_applications  deployApplicationsStream.Applications  []deploy.argoApp  (no wire form)
#   get_cd_stream_applications_by_name_resource-tree  deployResourceTreeStream.Tree  deploy.argoTree  (reaches one)
#   post_cd_applications_by_name_releases  releaseIn.Images  map[string]string  (map)
#   post_cd_applications_by_name_releases  releaseIn.Objects  []map[string]interface {}  (no wire form)
#   post_cd_applications_by_name_sync  argoApp  deploy.argoApp  (reaches one)
#   post_cd_deploy  DeployApplyIn.Chart  client.DeployChartSpec  (reaches one)
#
# opaque (11) — crosses, arrives without its name:
#   AppRelease.Images  deploy.ReleaseImage (list element)
#   AppReleases.Releases  deploy.AppRelease (list element)
#   CDPlane.Applications  deploy.CDApp (list element)
#   Live.Services  deploy.Running (list element)
#   Release.Head  deploy.Built
#   Release.Live  deploy.Image
#   Release.Pinned  deploy.Image
#   Release.Versions  deploy.Version (list element)
#   adoptIn.Objects  deploy.objectRef (list element)
#   argoClusterList.Items  deploy.argoCluster (list element)
#   argoClusterList.Metadata  deploy.argoListMeta
