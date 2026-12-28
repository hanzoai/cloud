# Canonical Hanzo Unified Binary ZAP Schema (HIP-1501)
# Single source of truth for Go, Rust, and TypeScript zero-JSON wire v1 codecs.
# Little-endian wire encoding:
#   u8        : 1 byte unsigned
#   u16       : 2 bytes LE unsigned
#   u32       : 4 bytes LE unsigned
#   u64       : 8 bytes LE unsigned
#   i64       : 8 bytes LE signed
#   f64       : 8 bytes IEEE-754 LE
#   str       : [u16 LE byte_len][utf8 bytes]
#   bytes     : [u32 LE byte_len][raw bytes]
#   str_list  : [u16 LE count][str...]

version 1

const WIRE_VERSION         = 1
const PATH                 = "/v1/zap"
const WS_PATH              = "/v1/ws"
const SSE_PATH             = "/v1/sse"
const GRAPHQL_PATH         = "/v1/graphql"
const MCP_PATH             = "/v1/mcp"
const CONTENT_TYPE         = "application/x-zap"

# Core multiplexed session, durable event bus, and host surface adapters (0x0001..0x00FF)
method AUTH                = 0x0001
method PING                = 0x0002
method TICKET              = 0x0003
method SUBSCRIBE           = 0x0010
method UNSUBSCRIBE         = 0x0011
method ACK                 = 0x0012
method EVENT_PUSH          = 0x0013
method GRAPHQL             = 0x0020
method MCP                 = 0x0021

# Community / Decentralized Compute Network (0x0200..0x02FF)
method NET_ATTACH          = 0x0200
method NET_STATE           = 0x0201
method NET_TASK_PUSH       = 0x0202
method NET_SUBMIT          = 0x0203
method NET_SETTLE_PUSH     = 0x0204

# Science & Fleet GPU Workflow Plane (0x0300..0x03FF)
method WF_ATTACH           = 0x0300
method WF_READY            = 0x0301
method WF_WAKE_PUSH        = 0x0302

struct AuthAck {
  version:    u8
  sessionId:  u64
  org:        str
  subject:    str
}

struct PingAck {
  version:    u8
  serverNs:   i64
}

struct SubscribeReq {
  version:    u8
  subId:      u32
  cursorSeq:  u64
  topic:      str
}

struct SubscribeAck {
  version:    u8
  subId:      u32
  latestSeq:  u64
}

struct UnsubscribeReq {
  version:    u8
  subId:      u32
}

struct AckReq {
  version:    u8
  seq:        u64
}

struct EventPush {
  opcode:     u32
  version:    u8
  seq:        u64
  subId:      u32
  topic:      str
  payload:    bytes
}

struct GraphQLReq {
  version:       u8
  query:         str
  operationName: str
  variables:     bytes
}

struct MCPReq {
  version:    u8
  method:     str
  params:     bytes
}

struct WfAttachReq {
  version:    u8
  flags:      u8
  workerId:   str
  queues:     str_list
}

struct WfAttachAck {
  version:    u8
  workerId:   str
  org:        str
  queues:     str_list
}

struct WfReadyReq {
  version:    u8
  flags:      u8
  queues:     str_list
}

struct WfWakePush {
  opcode:     u32
  version:    u8
  reasonCode: u8
  namespace:  str
  queue:      str
  workflowId: str
}

struct NetStateReq {
  version:    u8
  flags:      u8
  timestampNs: i64
  freeVramGb: u32
  cpuLoadPct: f64
}

struct NetSubmitAck {
  version:    u8
  flags:      u8
  stage:      u8
  totalSi:    f64
  taskId:     str
  reason:     str
}
