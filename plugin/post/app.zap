# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package post

struct channelAnalyticsIn {
    ID   text @0
    Days text @8
}

struct channelAnalyticsOut {
    ChannelID text        @0
    Provider  text        @8
    Handle    text        @16
    GroupName text        @24
    Posts     i64         @32
    Published i64         @40
    Scheduled i64         @48
    Failed    i64         @56
    Metrics   list<bytes> @64
}

struct channelConnectOut {
    AuthorizeURL text  @0
    Connected    bool  @8
    Provider     text  @16
    Group        text  @24
    Channel      bytes @32
}

struct channelGroupList {
    Data list<bytes> @0
}

struct channelItem {
    ID            text @0
    Provider      text @8
    Name          text @16
    Handle        text @24
    Profile       text @32
    Picture       text @40
    Status        text @48
    ExternalID    text @56
    GroupID       text @64
    GroupName     text @72
    RefreshNeeded bool @80
    Disabled      bool @81
    CreatedAt     i64  @88
    UpdatedAt     i64  @96
}

struct channelList {
    Data list<bytes> @0
}

struct channelListFilter {
    Provider text @0
    Group    text @8
    Limit    text @16
}

struct channelProviderList {
    Data list<bytes> @0
}

struct channelRef {
    ID text @0
}

struct channelSetGroupIn {
    ID    text @0
    Group text @8
}

struct channelUpdateIn {
    ID       text @0
    Provider text @8
    Name     text @16
    Handle   text @24
    Picture  text @32
    Status   text @40
    Group    text @48
    Disabled bool @56
}

struct postAnalyticsOut {
    PostID     text        @0
    Channel    text        @8
    AccountID  text        @16
    Status     text        @24
    ReleaseURL text        @32
    ExternalID text        @40
    Metrics    list<bytes> @48
}

struct postCreateIn {
    Content        text       @0
    Channel        text       @8
    Channels       list<text> @16
    AccountID      text       @24
    AccountIDs     list<text> @32
    Group          text       @40
    Status         text       @48
    ScheduleAt     i64        @56
    Media          list<text> @64
    IdempotencyKey text       @72
}

struct postCreateOut {
    ID            text        @0
    Content       text        @8
    Channel       text        @16
    Status        text        @24
    ScheduleAt    i64         @32
    Media         list<text>  @40
    AccountID     text        @48
    ExternalID    text        @56
    Error         text        @64
    ExternalGroup text        @72
    ReleaseURL    text        @80
    CreatedAt     i64         @88
    UpdatedAt     i64         @96
    Posts         list<bytes> @104
    Existing      list<text>  @112
}

struct postItem {
    ID                    text       @0
    Content               text       @8
    Channel               text       @16
    Status                text       @24
    ScheduleAt            i64        @32
    Media                 list<text> @40
    AccountID             text       @48
    ExternalID            text       @56
    Error                 text       @64
    Origin                text       @72
    ExternalIntegrationId text       @80
    ExternalGroup         text       @88
    ReleaseURL            text       @96
    CreatedAt             i64        @104
    UpdatedAt             i64        @112
}

struct postList {
    Data list<bytes> @0
}

struct postListFilter {
    Status    text @0
    Channel   text @8
    AccountID text @16
    Group     text @24
    Limit     text @32
}

struct postPatchIn {
    ID         text       @0
    Content    list<text> @8
    Channel    list<text> @16
    AccountID  list<text> @24
    Status     list<text> @32
    ScheduleAt list<i64>  @40
    Media      list<text> @48
}

struct postRef {
    ID text @0
}

struct postUpdateIn {
    ID         text       @0
    Content    text       @8
    Channel    text       @16
    AccountID  text       @24
    Status     text       @32
    ScheduleAt i64        @40
    Media      list<text> @48
}

interface post {
    # Disconnects a social channel from the caller's organization and purges its sealed token from KMS.
    delete_channel_by_id(req: channelRef)
    # Removes one post record from the caller's organization.
    delete_post_by_id(req: postRef)
    # Returns the caller organization's connected and registered social channels,
    # optionally filtered by provider (`?provider=x`) or employee/brand group (`?group=Antje%20Worring`).
    get_channel(req: channelListFilter) returns (rep: channelList)
    # Returns one connected social channel by id for the caller's organization.
    get_channel_by_id(req: channelRef) returns (rep: channelItem)
    # Returns post delivery counts and upstream engagement metrics for one social channel.
    get_channel_by_id_analytics(req: channelAnalyticsIn) returns (rep: channelAnalyticsOut)
    # Lists the employee and brand channel groups configured across the caller
    # organization's channels (such as executive profiles and brand accounts) with channel counts.
    get_channel_groups() returns (rep: channelGroupList)
    # Lists every supported social and publishing network along with whether
    # OAuth application credentials are ready on this deployment or sealed for the org.
    get_channel_providers() returns (rep: channelProviderList)
    # Returns the caller organization's posts, optionally filtered by
    # status, network channel, specific channel ID (`accountId`), or employee/brand `group`.
    get_post(req: postListFilter) returns (rep: postList)
    # Returns one post by id for the caller's organization.
    get_post_by_id(req: postRef) returns (rep: postItem)
    # Returns delivery status, release URL, and upstream engagement metrics for one post.
    get_post_by_id_analytics(req: postRef) returns (rep: postAnalyticsOut)
    # Returns the caller organization's connected publishing channels,
    # optionally filtered by provider (`?provider=x`) or employee/brand group (`?group=Hanzo%20AI`).
    get_post_channels(req: channelListFilter) returns (rep: channelList)
    # Partially updates one post's content, target channel, schedule, status, or media
    # while preserving omitted fields.
    patch_post_by_id(req: postPatchIn) returns (rep: postItem)
    # Stores a new draft, scheduled post, or immediate publish (`status: "now"`),
    # supporting single-network, multi-network (`channels`), specific channel ID (`accountId` / `accountIds`),
    # and employee/brand group (`group`) fanout.
    post_post(req: postCreateIn) returns (rep: postCreateOut)
    # Immediately publishes a draft, scheduled, or failed post to its target channel(s)
    # and returns the updated post record with its external post ID or failure reason.
    post_post_by_id_publish(req: postRef) returns (rep: postItem)
    # Modifies a social channel's display metadata, status, group, or disabled flag.
    put_channel_by_id(req: channelUpdateIn) returns (rep: channelItem)
    # Assigns a channel to an employee or brand group (or clears the group when empty).
    put_channel_by_id_group(req: channelSetGroupIn) returns (rep: channelItem)
    # Replaces one post's content, target channel, schedule, status, and media.
    put_post_by_id(req: postUpdateIn) returns (rep: postItem)
}

# ---------------------------------------------------------------------
# 17 op(s) here. What follows is what this schema does not carry.
#
# blocked (1) — the op is absent; the field has no wire form:
#   post_channel_connect  channelConnectIn.Fields  map[string]string  (map)
#
# opaque (8) — crosses, arrives without its name:
#   channelAnalyticsOut.Metrics  social.channelAnalyticsMetric (list element)
#   channelConnectOut.Channel  social.channelItem
#   channelGroupList.Data  social.channelGroupItem (list element)
#   channelList.Data  social.channelItem (list element)
#   channelProviderList.Data  social.channelProviderItem (list element)
#   postAnalyticsOut.Metrics  social.postAnalyticsMetric (list element)
#   postCreateOut.Posts  social.postItem (list element)
#   postList.Data  social.postItem (list element)
