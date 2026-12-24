# 一次上下文编辑前后，模型看到什么

以下是 CSV 导出排查的示意，省略了系统提示全文和工具输出细节。`r` 是稳定的记录引用，`v` 是视图版本。左栏引用用于对照，并不是每条消息正文的前缀。

| 编辑前 | 消息内容 |
|---|---|
| system | 系统提示 |
| r1 · user | 排查订单导出漏记录的原因；不要改代码。 |
| r2 · assistant + tool | 检查缓存；返回一大段刷新日志。 |
| r3 · assistant + tool | 绕过缓存重放 A17；返回 `{"order_id":"A17","cache":"bypassed","input":{"qty":2},"error":"missing field: price"}`。 |
| r4 · assistant | 初步怀疑缓存刷新时序。 |
| r5 · user | 只看 CSV 导出，JSON 不在范围内。 |

模型判断缓存假设不能解释 r3，调用 `context_edit`：

```json
{"base":"fresh","include":["r3"],"summary":"绕过缓存仍复现。沿 CSV 路径核对 price 在哪一步成为必填字段；根因尚未确认。"}
```

| 下一轮的消息顺序 | 消息内容 |
|---|---|
| system | 系统提示 |
| r1 · user | 排查订单导出漏记录的原因；不要改代码。 |
| r3 · assistant + tool | 同一次重放及其完整原始结果。 |
| r5 · user | 只看 CSV 导出，JSON 不在范围内。 |
| r6 · assistant | 上述 `context_edit` 调用及参数。 |
| r6 · tool | 编辑成功；移出 r2、r4，新增摘要 r7，可用 `{"restore":"v1"}` 恢复编辑前视图。（回执节选） |
| r7 · assistant | `[工作摘要]` 绕过缓存仍复现。沿 CSV 路径核对 price 在哪一步成为必填字段；根因尚未确认。 |

如果 r6 同批还请求了其他工具，所有回执都紧跟 r6 的调用，最后才是 r7。r7 可独立读取或移出；r2 和 r4 的原文也仍可检索。摘要是模型对下一步的判断，不能替代用户原话，也不能把尚未验证的猜测变成工具证据。
