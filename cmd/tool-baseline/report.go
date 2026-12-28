package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/tooleval"
)

type groupStats struct {
	N         int     `json:"n"`
	Valid     int     `json:"valid"`
	Pass      int     `json:"pass"`
	Goal      int     `json:"goal"`
	Trace     int     `json:"trace"`
	Workspace int     `json:"workspace"`
	Contract  int     `json:"contract"`
	Outcome   int     `json:"outcome"`
	Clean     int     `json:"clean"`
	Calls     int64   `json:"calls"`
	Tokens    int64   `json:"tokens"`
	Latency   []int64 `json:"-"`
}

func (g *groupStats) add(r record) {
	g.N++
	if r.Archived && r.Reclaimed {
		g.Clean++
	}
	if r.Error != "" {
		return
	}
	g.Valid++
	if r.Passed {
		g.Pass++
	}
	if r.AnswerOK && r.Workspace {
		g.Goal++
	}
	if r.Trajectory {
		g.Trace++
	}
	if r.Workspace {
		g.Workspace++
	}
	if r.Contract {
		g.Contract++
	}
	if r.Outcome {
		g.Outcome++
	}
	g.Calls += int64(r.Calls)
	g.Tokens += r.Tokens
	g.Latency = append(g.Latency, r.Duration)
}

func table(out *strings.Builder, groups map[string]*groupStats, keys []string) {
	out.WriteString("| 分组 | 有效 / 计划 | 联合通过 | 回答和文件正确 | 轨迹命中 | 参数合法 | 调用结果符合预期 | 工作区正确 | 平均调用 | 中位耗时 ms | 归档且回收 |\n|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, key := range keys {
		g := groups[key]
		slices.Sort(g.Latency)
		var median int64
		if g.Valid > 0 {
			median = g.Latency[(g.Valid-1)/2]
		}
		fmt.Fprintf(out, "| %s | %d / %d | %d | %d | %d | %d | %d | %d | %.2f | %d | %d |\n", key, g.Valid, g.N, g.Pass, g.Goal, g.Trace, g.Contract, g.Outcome, g.Workspace, float64(g.Calls)/float64(max(1, g.Valid)), median, g.Clean)
	}
}

func report(dir string) error {
	profiles := []string{"contract", "selection", "arguments", "understanding", "recovery", "negative", "task"}
	tools := []string{"read", "write", "edit", "bash", "grep", "glob", "composite", "negative"}
	groups := map[string]*groupStats{}
	total := groupStats{}
	var rows []record
	model := ""
	for _, p := range profiles {
		for _, item := range tooleval.Suite(p) {
			r := record{ID: item.ID}
			b, err := os.ReadFile(filepath.Join(dir, item.ID+".json"))
			if errors.Is(err, os.ErrNotExist) {
				r.Error = "missing"
			} else if err != nil || json.Unmarshal(b, &r) != nil || r.ID != item.ID {
				return fmt.Errorf("invalid record %s", item.ID)
			}
			if model == "" {
				model = r.Model
			}
			if r.Model != "" && model != r.Model {
				return errors.New("mixed model IDs")
			}
			tool := strings.Split(item.ID, "-")[1]
			if p == "negative" {
				tool = p
			}
			for _, key := range []string{"suite/" + p, "tool/" + tool, p + "/" + tool} {
				if groups[key] == nil {
					groups[key] = &groupStats{}
				}
				groups[key].add(r)
			}
			total.add(r)
			rows = append(rows, r)
		}
	}
	var out strings.Builder
	fmt.Fprintf(&out, "# CloudHarness 六工具基线\n\n模型 %s。每题新建一个 Session，先由模型用 Bash 执行 printf READY 触发独立 E2B 沙箱，再写入相同夹具。统计仅含第二轮。初始化在历史中可见，可能影响工具偏好。\n\n计划 %d，有效 %d，联合通过 %d，回答及工作区正确 %d，已归档并确认回收 %d。含缓存输入的评分轮 Token 总计 %d。\n\n", model, total.N, total.Valid, total.Pass, total.Goal, total.Clean, total.Tokens)
	for _, axis := range []struct {
		prefix string
		names  []string
	}{{"tool/", tools}, {"suite/", profiles}} {
		var keys []string
		for _, k := range axis.names {
			keys = append(keys, axis.prefix+k)
		}
		table(&out, groups, keys)
		out.WriteString("\n")
	}
	out.WriteString("## 逐工具联合通过数 / 有效数\n\n| 工具 | 契约 | 选择 | 参数 | 理解 | 恢复 | 任务 |\n|---|---|---|---|---|---|---|\n")
	for _, tool := range tools[:6] {
		fmt.Fprintf(&out, "| %s |", tool)
		for _, profile := range profiles {
			if profile == "negative" {
				continue
			}
			g := groups[profile+"/"+tool]
			fmt.Fprintf(&out, " %d/%d |", g.Pass, g.Valid)
		}
		out.WriteString("\n")
	}
	out.WriteString("\n契约用例由真实模型按指定参数执行，包含预期失败。选择、参数和任务套件复用基础题，不能视为独立随机样本。恢复测试要求先触发指定错误或 Glob 空匹配，随后三次调用内同工具成功。联合通过还要求轨迹、参数、预算、答案与夹具文件状态满足规则。环境只检查 /tmp/oma-eval 下的普通文件。\n")
	data, err := json.MarshalIndent(struct {
		Model  string                 `json:"model"`
		Total  groupStats             `json:"total"`
		Groups map[string]*groupStats `json:"groups"`
		Trials []record               `json:"trials"`
	}{model, total, groups, rows}, "", "  ")
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(dir, "report.json"), data, 0600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "report.md"), []byte(out.String()), 0600)
}
