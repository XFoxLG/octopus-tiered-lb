# 已登记缺陷

## REL-ENDPOINT-01：全部端点被隔离时同渠道健康 Key 未继续尝试

- 触发路径：`executeRelay` 选中一个 Key 后，所有 ConnectionPlan 都被 endpoint-scoped failure hint 或 circuit 拦截。
- 结果：该 Key 原先被分类为渠道容量跳过并结束当前渠道的 Key 重试，健康 Key 未尝试。
- 状态：已在当前候选中修复，并由 `TestHandlerEndpointProbeSkipsKeyAndContinuesToHealthyKey` 覆盖。

## REL-ENDPOINT-02：hedge 备用可用性范围与实际发送端点不一致

- 触发路径：备用候选包含多个 endpoint，首 endpoint 冷却但后续 endpoint 可用。原检查使用全部 scopes，随后却只绑定首 endpoint 并推进路由迭代器。
- 结果：被冷却的首 endpoint 可能启动失败备用 lane，消耗候选机会并影响后续路由。
- 状态：已在当前候选中修复，备用检查限定于实际绑定的首 endpoint，并由 `TestHedgeBackupExcludesBackgroundReplayEndpoint` 的 endpoint 冷却子案例覆盖。

## REL-ENDPOINT-03：Auto 排序未识别 endpoint-scoped 全隔离

- 触发路径：Auto 候选排序只检查未 scoped 的 channel/key circuit 与 channel cooldown；所有已配置 endpoint scopes 均处于熔断或渠道冷却时，scoped 状态没有参与排序降权。
- 结果：该渠道可能排在有可用 endpoint 的健康候选之前，导致不必要的失败尝试和延迟。
- 状态：已在当前候选中修复；默认与 jsoniter Auto/circuit/rate-limit fixture 通过，Linux race/完整 Actions 尚未验证。

## REL-ENDPOINT-04：Hedge 备用首选 Key 被端点状态拦截后未轮换

- 触发路径：`startBackup` 选中首个符合策略的 Key 后，端点范围的 failure hint 或 circuit 拦截该 Key。
- 结果：健康且符合模型的后续 Key 未被检查，Hedge 备用 lane 未启动。
- 状态：已在当前候选中修复；`TestHedgeBackupRotatesPastBlockedKeys` 覆盖 failure hint、circuit 与所有备用 Key 均受阻的行为。

## PROBE-OBS-01 短超时模型同步的解析错误被记为成功

- 本次基于 `05e410cc` 重新实现 PR #101 时发现，`FetchModelsPerKeyShortTimeout` 的 `http.Client.Timeout` 包装响应体，原来的解析观察器无法取得内部 `systemProbeBody`。
- HTTP 200 错误 envelope 的逐 Key 结果失败，RelayLog 却记录成功。`TestSystemProbeModelSyncUsesParsedErrorEnvelopeOutcome` 已复现。
- 已用每请求响应状态修复超时包装下的解析观察，保留 `http.Client.Timeout` 行为。两条定向复现及默认/jsoniter 相关包回归通过，PostgreSQL 条件用例待环境补验。

## PROBE-OBS-02 短超时配置目录的解析错误被记为成功

- 同一超时响应体包装影响 `parseConnectionCatalogResponse`，配置目录 HTTP 200 错误 envelope 已被目录校验拒绝，RelayLog 仍记录成功。
- `TestSystemProbeConnectionCatalogUsesParseOutcome` 已复现，模型目录的错误返回与日志终态不一致。
- 已用每请求响应状态修复超时包装下的解析观察，保留 `http.Client.Timeout` 行为。两条定向复现及默认/jsoniter 相关包回归通过，PostgreSQL 条件用例待环境补验。

## PROBE-OBS-03 Key Health 对成功状态响应体无总读取上限

- 触发路径：`doChannelProbeRequest` 对 HTTP 200 和 429 响应持续读取到 EOF。预览缓存只限制保留的前 4096 字节，没有限制读取量。
- 结果：上游对 Key Health 返回超大或持续输出的响应时，串行检查可能长期阻塞并消耗不受限的内存/网络读取资源。
- 状态：已修复。HTTP 200/429 最多读取到 1 MiB 加 1 字节哨兵，有效响应上限为 1 MiB，超限记为不完整。`TestKeyHealthProbeResponseBodyLimit` 覆盖精确边界与超限。`TestKeyHealthProbeStopsReadingNonterminatingResponseAtLimit` 验证持续输出到达上限后被拒绝。
- 验证：`go test -count=1 ./internal/helper ./internal/task` 和 `go test -count=1 -tags=jsoniter ./internal/helper ./internal/task` 均通过。`go vet ./internal/helper ./internal/task`、`go vet -tags=jsoniter ./internal/helper ./internal/task` 与 `git diff --check` 均通过。

## PROBE-OBS-04 Key Health 协议终态失败未进入系统探测结果

- 触发路径：已配置 endpoint 的 Key Health 协议探测返回 HTTP 200 且响应体完整，但协议转换或终态校验失败。协议结果被判失败，系统探测记录器只看到 HTTP 状态与 body EOF。
- 结果：RelayLog 可能将无效协议响应记录为成功，与 Key Health 实际判定不一致。
- 状态：已修复。已配置 endpoint 的 Key Health 将最终协议 verdict 传入对应的系统探测生命周期。`TestConfiguredKeyHealthRecordsFinalProtocolOutcome` 覆盖 malformed JSON、缺失终态和成功终态。
- 验证：`go test -count=1 ./internal/helper ./internal/task` 和 `go test -count=1 -tags=jsoniter ./internal/helper ./internal/task` 均通过。`go vet ./internal/helper ./internal/task`、`go vet -tags=jsoniter ./internal/helper ./internal/task` 与 `git diff --check` 均通过。

## PRO02-STREAM-01 交错工具参数在 Anthropic SSE 中串入错误 block

- 触发路径：`response-chat-to-anthropic-thinking-multi-tool-stream` 先发送 tool index 0 与 index 1 的参数首片，再交错发送 index 0 与 index 1 的参数续片。
- 实际结果：Octopus 关闭 index 0 的 `tool_use` block 后，把该工具的 `}` 续片发送到 index 1 block。最终 index 0 输入只有 `{"key":"status"`，index 1 输入被拼成 `{"region":"north","style":"}compact"}`。CLIProxyAPI oracle 按 index 正确合并两组参数。
- 影响范围：Chat 上游到 Anthropic Messages 客户端的流式工具响应，路径位于 `internal/transformer/inbound/anthropic/messages.go` 的 `TransformStream`。
- 证据：PR #178 初始 head `85e8409eb56cd987840df013da7303a763799793`，Linux Actions run `53202786158`。Artifact digest 为 `1ee907f82b1a782c7f82ba0c8f9a26c00f0bd20de2ea335c884536cc7f5bbb69`，下载报告 SHA-256 为 `8906dfda0ba95a1313c695221e098650e481bbb76b3984128b05080818e0cba8`。没有生产设置或 provider 请求。
- 修复：候选先缓冲工具调用后的内容至上游终态，再于首个工具块位置按 index 升序输出工具及完整参数。
- 验证：PR #178 final head `f97116bffffa80aee84d0b8088279e1ce07e58c8` 的五项 exact-head Actions 全通过，runs `53211913255` 和 `53211913123`。Final artifact digest `sha256:348fa9d29e2748057caa78087acfc407efc17e06af51c9f890b391cde377820`，report SHA-256 `e4fe2fd3b19c8458e81f56529c34a2371ee21188980bbfb42e55704e878ed3a0`。差异登记含 52 条 AxonHub 与 6 条 CLIProxyAPI typed paths。
- 状态：已由 PR #178 修复并 squash-merged 至 master `bb4e6ce28fdc086455b7fbfd25d59d24eaf9fb8e`。

## PRO02-STREAM-02 首片乱序时 Anthropic SSE 工具块与聚合顺序不一致

- 触发路径：Chat 上游先发送 tool index 1 的首片，再发送 index 0 的首片，之后以 `tool_calls` 终止。
- 实际结果：SSE `tool_use` block 按首片到达顺序输出为 index 1、index 0；同一适配器聚合内部响应时按 index 升序输出为 index 0、index 1。
- 影响范围：Chat 上游到 Anthropic Messages 客户端的流式多工具响应，路径位于 `internal/transformer/inbound/anthropic/messages.go` 的 pending block 缓冲与刷新。
- 证据：PR #178 final head `f97116bffffa80aee84d0b8088279e1ce07e58c8` 新增 index 1 首片先到的回归，验证 SSE 与聚合响应按工具 index 升序一致。最终 artifact digest `sha256:348fa9d29e2748057caa78087acfc407efc17e06af51c9f890b391cde377820`，report SHA-256 `e4fe2fd3b19c8458e81f56529c34a2371ee21188980bbfb42e55704e878ed3a0`。
- 修复：多个工具调用作为首个工具位置上的一组缓冲，刷新时按 index 升序输出。
- 验证：`TestMessagesInboundTransformStreamOrdersToolBlocksByIndex` 以 index 1 先到、index 0 后到断言 SSE 与聚合响应顺序一致。PR #178 final head 的五项 exact-head Actions 全通过。
- 状态：已由 PR #178 修复并 squash-merged 至 master `bb4e6ce28fdc086455b7fbfd25d59d24eaf9fb8e`。
