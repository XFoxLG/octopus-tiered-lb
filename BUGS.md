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
