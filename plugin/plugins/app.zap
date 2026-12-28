# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package plugins

struct ActionOut {
    Status text        @0
    Msg    text        @8
    Data   list<bytes> @16
}

struct CallPluginToolIn {
    ID        text  @0
    Tool      text  @8
    Arguments bytes @16
}

struct ListIn {
    Scope text @0
}

struct ListOut {
    Status text        @0
    Msg    text        @8
    Data   list<bytes> @16
    Drift  list<bytes> @24
    Total  list<i64>   @32
}

struct ListPluginToolsIn {
    Refresh bool @0
}

struct ListPluginToolsOut {
    Tools list<bytes> @0
    Total i64         @8
}

struct ListPluginsIn {
    Kind    text @0
    Refresh bool @8
}

struct ListPluginsOut {
    Data  list<bytes> @0
    Total i64         @8
}

struct NameIn {
    Name  text @0
    Scope text @8
}

struct PluginDeleteIn {
    ID text @0
}

struct PluginRecord {
    ID          text        @0
    Org         text        @8
    Name        text        @16
    Kind        text        @24
    Description text        @32
    Endpoint    text        @40
    AuthHeader  text        @48
    AuthRef     text        @56
    HasSecret   bool        @64
    Tools       list<bytes> @72
    Enabled     bool        @80
    CreatedAt   text        @88
    UpdatedAt   text        @96
}

struct PluginRefIn {
    ID      text @0
    Refresh bool @8
}

struct RegisterPluginIn {
    ID          text        @0
    Name        text        @8
    Kind        text        @16
    Description text        @24
    Endpoint    text        @32
    AuthHeader  text        @40
    AuthRef     text        @48
    AuthSecret  text        @56
    Tools       list<bytes> @64
    Discover    bool        @72
    Enabled     list<bool>  @80
}

struct ReloadIn {
    Name    text @0
    Version text @8
    URL     text @16
    Sum     text @24
    Scope   text @32
}

interface plugins {
    # Stops the plugin. Its routes STAY REGISTERED and answer 503 — not 404.
    # That is zip's choice and this keeps it. Removing the routes would mutate the
    # route table, and re-adding them on enable would grow it without bound across
    # repeated cycles, which is the invariant that makes reloads flat in memory. It
    # is also the better answer: 404 says "no such API" and a client may cache it
    # and stop retrying, while 503 says "this API exists and is down right now",
    # which is true and retryable. Which of the two 503s this is — deliberate stop
    # or crash — is what the status's disabled flag reports.
    adminDisablePlugin(req: NameIn) returns (rep: ActionOut)
    # Brings a stopped or disabled plugin back on the artifact it already
    # has: the zero Plugin names no new artifact, so Reload reuses the loaded spec
    # and clears the disabled flag. Named for what an operator means by it.
    adminEnablePlugin(req: NameIn) returns (rep: ActionOut)
    # Reports what each host is actually running: every loaded plugin with its
    # version, pid, uptime, reload and restart counts, and its measured CPU, RSS,
    # thread and fd cost — read from the kernel, which is only answerable at all
    # because a plugin is a process.
    # Reading this from deployment config would answer what was INTENDED. Only the
    # process knows what is TRUE, and during a rolling upgrade the two disagree on
    # purpose.
    adminPlugins(req: ListIn) returns (rep: ListOut)
    # Swaps a plugin for another build without dropping a request. The
    # replacement is started and proven to be LISTENING before any traffic moves to
    # it, so a bad build leaves the old one serving and returns an error rather
    # than a hole; the old process then drains before it is killed.
    # With a version or url+sum it pins; naming a digest this host has run before is
    # the rollback, and costs no network because the digest IS the cache key. With
    # neither it restarts what is already loaded.
    # Fleet scope applies it to one host at a time and STOPS at the first failure,
    # so a build that cannot come up reaches exactly one host.
    adminReloadPlugin(req: ReloadIn) returns (rep: ActionOut)
    # Deletes one org-scoped plugin and purges any KMS secret owned by
    # that registration so its tools immediately disappear from /v1/mcp.
    deletePlugin(req: PluginDeleteIn)
    # Triggers an explicit on-demand, singleflight-coalesced MCP
    # tools/list probe for a registered kind="mcp" plugin and stores the discovered
    # tool metadata.
    discoverPlugin(req: PluginRefIn) returns (rep: PluginRecord)
    # Returns one registered plugin by id for the caller's org. Passing
    # refresh=true re-discovers remote tools for a kind="mcp" plugin on demand.
    getPlugin(req: PluginRefIn) returns (rep: PluginRecord)
    # Returns the projected MCP tools from every enabled
    # kind="mcp" plugin registered by the caller's org.
    listPluginMCPTools(req: ListPluginToolsIn) returns (rep: ListPluginToolsOut)
    # Lists the caller org's registered plugins, optionally filtered by
    # canonical kind (native|oauth|key|channel|mcp). Passing refresh=true triggers
    # singleflight-coalesced on-demand MCP tool discovery for enabled kind="mcp"
    # plugins with zero background polling.
    listPlugins(req: ListPluginsIn) returns (rep: ListPluginsOut)
    # Registers or updates an org-scoped plugin under one of the five
    # canonical plugin kinds (native, oauth, key, channel, mcp). For kind="mcp", it
    # validates the remote endpoint, seals any supplied authSecret into KMS under the
    # org's namespace, and optionally discovers remote MCP tools on demand.
    registerPlugin(req: RegisterPluginIn) returns (rep: PluginRecord)
}

# ---------------------------------------------------------------------
# 10 op(s) here. What follows is what this schema does not carry.
#
# blocked (1) — the op is absent; the field has no wire form:
#   callPluginMCPTool  CallPluginToolOut.Result  interface {}  (any)
#
# opaque (7) — crosses, arrives without its name:
#   ActionOut.Data  plugin.Result (list element)
#   ListOut.Data  plugin.Host (list element)
#   ListOut.Drift  plugin.Drift (list element)
#   ListPluginToolsOut.Tools  plugin.ProjectedTool (list element)
#   ListPluginsOut.Data  plugin.PluginRecord (list element)
#   PluginRecord.Tools  plugin.MCPToolMeta (list element)
#   RegisterPluginIn.Tools  plugin.MCPToolMeta (list element)
