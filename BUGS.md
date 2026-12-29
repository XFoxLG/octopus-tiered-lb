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
