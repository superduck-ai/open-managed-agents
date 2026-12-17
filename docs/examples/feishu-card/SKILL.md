---
name: feishu-card
description: 在飞书对话中，用原生 Card JSON 2.0 展示巡检报告、数据看板、表格和趋势图。适用于需要直接展示结构化结果的请求。
---

# 飞书原生卡片

普通问答使用自然语言。需要原生卡片时，整条最终回复只写一个 JSON 对象，先写 `"schema": "2.0"`，再写标题和非空的 `body.elements`。不要加代码围栏、前言、后记或消息信封。把结论写在卡片内。不要写入文件、上传附件或调用发信接口，渠道会更新当前回复。

- 使用真实查询结果，缺失数据标明未知，不要当成零。仅在明确要求模拟时使用示例数据并标注模拟。
- 标题用 `header.title.content`。按摘要、表格、趋势、结论排列，表格建议 3 到 5 列，长说明移到表格外。
- 卡片控制在 28 KiB、190 个组件和 5 个图表以内。图表用静态 VChart JSON，填写 `chart_spec.type`，字段名与数据一致。不要使用 JS、回调、纹理 `texture`、圆锥渐变 `conical` 或 SVG 背景。
- 仅使用展示组件。图片需要已有的飞书 `img_key`。链接使用 HTTP 或 HTTPS 的 `open_url`。禁止表单、`callback` 和自行构造的停止或审批按钮。

## 示例

```json
{
  "schema": "2.0",
  "header": {"template": "wathet", "title": {"tag": "plain_text", "content": "模拟巡检日报"}},
  "body": {
    "elements": [
      {"tag": "markdown", "content": "**巡检摘要** · 1 项异常，待核查"},
      {
        "tag": "table",
        "columns": [
          {"name": "item", "display_name": "对象", "data_type": "text"},
          {"name": "issue", "display_name": "现象", "data_type": "text"},
          {"name": "next", "display_name": "建议", "data_type": "text"}
        ],
        "rows": [{"item": "汇总表", "issue": "写入为零", "next": "检查加载任务"}]
      },
      {
        "tag": "chart",
        "aspect_ratio": "16:9",
        "chart_spec": {
          "type": "line",
          "title": {"text": "每日记录数"},
          "data": {"values": [
            {"day": "周一", "series": "采集", "count": 42},
            {"day": "周一", "series": "写入", "count": 0},
            {"day": "周二", "series": "采集", "count": 51},
            {"day": "周二", "series": "写入", "count": 0},
            {"day": "周三", "series": "采集", "count": 46},
            {"day": "周三", "series": "写入", "count": 0}
          ]},
          "xField": "day", "yField": "count", "seriesField": "series",
          "label": {"visible": true}, "legends": {"visible": true, "orient": "bottom"}
        }
      },
      {"tag": "markdown", "content": "采集连续三天有数据，汇总表写入均为零。建议先检查加载任务。"}
    ]
  }
}
```
