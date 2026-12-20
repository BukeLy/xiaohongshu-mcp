# 私信事件

通过 `initialize` 或 MCP 2.0 的 `server/discover` 查看事件能力，再用 `events/list` 发现 `message.received`。每个实例仅供一个受信任的账号主体使用，允许一个活动订阅。网关必须限制该主体的访问，撤销授权前先取消订阅。共享上游 Bearer 的多个客户端无法区分彼此。

## 部署

默认关闭。在常驻云端实例设置以下环境变量，重启后保留同一个独占数据卷和密钥。

| 变量 | 用途 |
| --- | --- |
| AUTH_TOKEN | 上游 Bearer，必须非空 |
| MCP_EVENTS_FILE | 私有持久目录下的状态文件绝对路径 |
| MCP_EVENTS_KEY | 独立生成的 32 字节随机密钥，标准 Base64 编码 |
| MCP_EVENTS_ACCOUNT | 登录账号的 user_id |
| MCP_EVENTS_HOST | 经核实的回调主机全名，仅允许 HTTPS 默认端口 |
| MCP_EVENTS_PEER | 可选，测试时限定一个对方 user_id，限制事件和私信发送 |
| MCP_EVENTS_DISPATCH_URL | 可选，独立投递服务的固定 HTTPS 入口，默认直连回调 |
| MCP_EVENTS_DISPATCH_TOKEN | 仅与投递入口配对设置，使用独立 Bearer |
| MCP_EVENTS_FALLBACK_URL | 可选，主投递服务连接失败、超时或返回 5xx 时使用的备用 HTTPS 入口 |
| MCP_EVENTS_FALLBACK_TOKEN | 备用入口的独立 Bearer，不能与主入口共用 |

主入口最多等待 10 秒。切到备用时，先向备用入口同级的 `GET /health` 发送无凭证、无正文的请求，最多等待 80 秒以容纳冷启动。返回 200 后再投递，沿用相同的事件 ID 和正文并重新签名。429 进入退避队列，410 停止订阅，413 停止重试该事件。关闭订阅会取消进行中的事件投递。

投递服务接收已签名的 POST。它必须验证 Bearer、限制 `X-MCP-Callback` 为允许的 HTTPS 目标并禁用重定向。仅转发原始请求体、Content-Type、三个 webhook 签名相关请求头及 X-MCP-Subscription-Id。不得转发授权头或记录请求头。返回回调状态和验证响应，签名密钥始终留在 MCP 服务。

使用 [ChatGPT 投递服务](../deploy/events/server.mjs) 时，选择可访问回调端的云端环境，通过 Node.js 24 运行 `node deploy/events/server.mjs`。它监听 8080，提供 `GET /health` 和 `POST /deliver`。在 HTTPS 入口仅允许 MCP 主机出站 IP，设置 `DELIVERY_TOKEN` 为独立的 32 字节随机数（64 位小写十六进制）。在 MCP 端用相同值配置 `MCP_EVENTS_DISPATCH_TOKEN`，投递 URL 指向该入口的 `/deliver`，回调主机限定为 `connectors.api.openai.com`。部署前运行 `node --test deploy/events/server.test.mjs`，验证接收方收到原始字节和签名。

测试实例使用独立路由、密钥和数据卷。回调地址、密钥、请求体都不得写入日志。停止实例后才能迁移状态。更改账号、测试对象或接收域名时使用新状态文件。

## 接收和回复

按 [MCP Events 协议](https://developers.openai.com/plugins/build/mcp-events) 使用空参数对象订阅。默认有效期一天，可续订。取消时带上原事件名、参数和回调地址。

有订阅时每分钟检查一次会话列表，只处理订阅开始后可见的未读私聊，连续消息合并为最新一条。仅传 user_id 和 last_message_ms。列表没有可靠的发送方字段，未读只是来信线索。已读、未显示在列表中或两次检查间被覆盖的消息可能漏掉。无历史回放。临时失败最多投递八次，每次重试前复查未读状态。

回复前用 list_chats 核对列表时间，在授权范围内用 get_chat_messages 确认最后一条来自对方。发送时将事件 last_message_ms 和历史 latest_seq 分别传给 send_chat_message 的 reply_to_ms 和 reply_to_seq。首次尝试前会记录处理状态，失败或送达不明时人工核对。网页发送与人工操作无法原子互斥。

切换前从云端会话订阅，使用测试账号验证签名、任务唤起、单次回复、人工接手和取消。确认正式订阅可接手后再暂停旧任务。
