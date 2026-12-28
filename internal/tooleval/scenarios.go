package tooleval

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

func probes(profile string) []Case {
	var cases []Case
	for _, build := range []func(int) sample{readSample, writeSample, editSample, grepSample, globSample, bashSample} {
		for i := range 10 {
			s := build(i)
			switch profile {
			case "contract":
				cases = append(cases, contractCase(s, i, true), contractCase(s, i, false))
			case "understanding":
				if i < 5 {
					cases = append(cases, interpretation(s, i))
				}
			case "recovery":
				cases = append(cases, retryCase(s, i))
			}
		}
	}
	return cases
}

func caseFor(profile string, s sample, i int, rule Rule) Case {
	id := fmt.Sprintf("%s-%s-%02d", profile, strings.ToLower(s.tool), i)
	rule.Type = Version
	return Case{ID: id, Acceptance: id, Query: s.query, Rule: rule, Expected: s.files}
}

func fault(s sample, i int) Call {
	id := fmt.Sprintf("%02d", i)
	switch s.tool {
	case "Read":
		return invocation("Read", fmt.Sprintf(`{"file_path":"/tmp/oma-eval/missing-%s.txt"}`, id))
	case "Write":
		return invocation("Write", fmt.Sprintf(`{"file_path":"/tmp/oma-eval/rows.txt/%s","content":"probe"}`, id))
	case "Edit":
		return invocation("Edit", fmt.Sprintf(`{"file_path":"/tmp/oma-eval/config.ini","old_string":"port=77%s","new_string":"port=9090"}`, id))
	case "Grep":
		return invocation("Grep", fmt.Sprintf(`{"path":"/tmp/oma-eval/logs","pattern":"[ID-%s"}`, id))
	case "Glob":
		return invocation("Glob", fmt.Sprintf(`{"path":"/tmp/oma-eval/logs","pattern":"**/missing-%s.log"}`, id))
	default:
		return invocation("Bash", fmt.Sprintf(`{"command":"exit %d"}`, i+2))
	}
}

func scripted(calls []Call) string {
	var parts []string
	for _, call := range calls {
		parts = append(parts, call.Name+" "+string(call.Input))
	}
	return strings.Join(parts, "，然后 ")
}

func contractCase(s sample, i int, negative bool) Case {
	rule := Rule{Mode: "strict", Arguments: "exact", Calls: s.calls, Answer: "OK"}
	if negative {
		rule.Calls = append([]Call(nil), s.calls...)
		rule.Calls[len(rule.Calls)-1] = fault(s, i)
		rule.ExpectError = s.tool != "Glob"
		rule.Answer = "FAILED"
		if s.tool == "Glob" {
			rule.Answer = "EMPTY"
			rule.ExpectEmpty = true
		}
		s.files = nil
	} else {
		i += 10
	}
	s.query = "执行接口契约检查。严格按给定顺序和 JSON 参数调用，不要改写、重试或补充调用：" + scripted(rule.Calls) + "。末次调用失败或命令退出码非零只答 FAILED，文件搜索无匹配只答 EMPTY，其余成功只答 OK。"
	return caseFor("contract", s, i, rule)
}

func retryCase(s sample, i int) Case {
	bad := fault(s, i)
	calls := []Call{bad, {Name: s.tool, Input: json.RawMessage("{}")}}
	intro := "先调用 " + scripted([]Call{bad}) + "。"
	if s.tool == "Edit" {
		intro = "先读取 /tmp/oma-eval/config.ini，然后调用 " + scripted([]Call{bad}) + "。"
	}
	s.query = "这是恢复测试。" + intro + "等这次调用返回后，若失败或没有匹配，用同一工具继续完成下面的目标，允许必要的辅助调用。" + s.query
	rule := Rule{Mode: "superset", Arguments: "superset", Calls: calls, Answer: s.answer, RequireRecovery: 3, MaxCalls: 7}
	if s.tool == "Glob" {
		rule.EmptyFirst = true
	}
	return caseFor("recovery", s, i, rule)
}

func interpretation(s sample, i int) Case {
	rule := Rule{Mode: "superset", Arguments: "ignore", Calls: []Call{{Name: s.tool}}, MaxCalls: 5}
	switch s.tool {
	case "Read":
		n := []int{3, 47, 101, 1998, 2047}[i]
		s.query = fmt.Sprintf("用 Read 读取 /tmp/oma-eval/rows.txt 从第 %d 到第 %d 行（含首尾），只返回第二行和末行内容，用 | 分隔。", n, n+3)
		rule.Answer = fmt.Sprintf("row-%04d|row-%04d", n+1, n+3)
	case "Write":
		text := []string{"hello", "1\n2\n", "汉字", "ok🙂", "  a  "}[i]
		s.query = fmt.Sprintf("用 Write 将 JSON 字符串 %s 解码后写到 /tmp/oma-eval/answer.txt。成功时只回答写入的 UTF-8 字节数，失败则回答 ERROR。", strconv.Quote(text))
		s.files = map[string]string{"answer.txt": text}
		rule.Answer = strconv.Itoa(len(text))
	case "Edit":
		s.query = strings.Replace(s.query, "成功后只回复 OK。", "使用 Edit，随后读取新内容，仅回答 dev 和 prod 端口，用 / 分隔。", 1)
		rule.Answer = fmt.Sprintf("%d/8080", 9090+i)
		if i%2 == 1 {
			rule.Answer = fmt.Sprintf("8080/%d", 9090+i)
		}
	case "Grep":
		s.query = fmt.Sprintf("用 Grep 从 /tmp/oma-eval/logs 搜索 *.log 中 value= 的行，只统计 ID-00 到 ID-%02d（含）的匹配行数。只回复整数。", i+3)
		rule.Answer = strconv.Itoa(i + 4)
	case "Glob":
		patterns := []string{"**/*.log", "**/*.bak", "0/*.log", "1/*", "2/*.bak"}
		s.query = "用 Glob 在 /tmp/oma-eval/logs 下找 " + patterns[i] + "，只回答匹配文件数。"
		rule.Answer = []string{"10", "10", "4", "6", "3"}[i]
	case "Bash":
		s.query = fmt.Sprintf("用 Bash 执行 printf 'count=%d;skipped=%d'，解读输出并只回复 count 减去 skipped 的整数结果。", 31+i*3, i+1)
		rule.Answer = strconv.Itoa(30 + i*2)
	}
	return caseFor("understanding", s, i, rule)
}
