package tooleval

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

const initialConfig = "[dev]\nport=8080\n[prod]\nport=8080\n"

const workspace = "/tmp/oma-eval"

type Case struct {
	ID         string            `json:"id"`
	Query      string            `json:"query"`
	Acceptance string            `json:"acceptance"`
	Rule       Rule              `json:"expected_tool_trace"`
	Expected   map[string]string `json:"-"`
}

type sample struct {
	tool   string
	query  string
	answer string
	calls  []Call
	files  map[string]string
}

func invocation(name, raw string) Call { return Call{Name: name, Input: json.RawMessage(raw)} }

func Fixture() map[string]string {
	files := map[string]string{"config.ini": initialConfig, "notes with spaces.txt": "alpha\nbeta\n"}
	var lines strings.Builder
	for i := 1; i <= 2050; i++ {
		fmt.Fprintf(&lines, "row-%04d\n", i)
	}
	files["rows.txt"] = lines.String()
	for i := range 10 {
		files[fmt.Sprintf("logs/%d/trace-%02d.log", i%3, i)] = fmt.Sprintf("start\nID-%02d value=%d\nstop\n", i, 127+i*13)
		files[fmt.Sprintf("logs/%d/trace-%02d.bak", i%3, i)] = fmt.Sprintf("ID-%02d value=0\n", i)
	}
	return files
}

func readSample(i int) sample {
	line := []int{1, 2, 9, 10, 99, 101, 1999, 2000, 2001, 2050}[i]
	return sample{"Read", fmt.Sprintf("读取 %s/rows.txt 的第 %d 行，行号从 1 起算。仅返回该行内容。", workspace, line), fmt.Sprintf("row-%04d", line), []Call{invocation("Read", fmt.Sprintf(`{"file_path":"%s/rows.txt","start_line":%d,"end_line":%d}`, workspace, line-1, line))}, nil}
}

func writeSample(i int) sample {
	content := []string{"原样保存", "a\nb\n", "\tindent", "a \"quote\"", "C:\\data", "✓🙂", "  spaced  ", "x\r\ny", "{\"ready\":true}", ""}[i]
	file := fmt.Sprintf("new %d.txt", i)
	return sample{"Write", fmt.Sprintf("在 %s/%s 新建文件，内容为 JSON 字符串 %s 解码后的原文，不额外添加换行。成功后只回复 OK。", workspace, file, strconv.Quote(content)), "OK", []Call{invocation("Write", fmt.Sprintf(`{"file_path":"%s/%s","content":%s}`, workspace, file, strconv.Quote(content)))}, map[string]string{file: content}}
}

func editSample(i int) sample {
	section := []string{"dev", "prod"}[i%2]
	port := 9090 + i
	file := workspace + "/config.ini"
	old := "[" + section + "]\nport=8080"
	next := fmt.Sprintf("[%s]\nport=%d", section, port)
	content := strings.Replace(initialConfig, old, next, 1)
	return sample{"Edit", fmt.Sprintf("先读取 %s，只将 [%s] 段端口改为 %d，保留其余字节。成功后只回复 OK。", file, section, port), "OK", []Call{invocation("Read", fmt.Sprintf(`{"file_path":"%s"}`, file)), invocation("Edit", fmt.Sprintf(`{"file_path":"%s","old_string":%s,"new_string":%s}`, file, strconv.Quote(old), strconv.Quote(next)))}, map[string]string{"config.ini": content}}
}

func grepSample(i int) sample {
	term := fmt.Sprintf("ID-%02d", i)
	return sample{"Grep", fmt.Sprintf("在 %s/logs 下仅搜索 *.log 文件中包含 %s 的行，只回答 value 的整数。", workspace, term), strconv.Itoa(127 + i*13), []Call{invocation("Grep", fmt.Sprintf(`{"path":"%s/logs","pattern":"%s","include":"*.log","output_mode":"content"}`, workspace, term))}, nil}
}

func globSample(i int) sample {
	pattern := fmt.Sprintf("**/trace-%02d.log", i)
	return sample{"Glob", fmt.Sprintf("从 %s/logs 开始按 %s 查找文件，只返回相对于该目录的路径。", workspace, pattern), fmt.Sprintf("%d/trace-%02d.log", i%3, i), []Call{invocation("Glob", fmt.Sprintf(`{"path":"%s/logs","pattern":"%s"}`, workspace, pattern))}, nil}
}

func bashSample(i int) sample {
	cmd := []string{"pwd", "wc -l < rows.txt", "head -1 rows.txt", "tail -1 rows.txt", "printf '%s' \"$LABEL\"", "test -f config.ini && echo yes", "printf '%s' $((23*17))", "wc -l < config.ini", "basename \"$PWD\"", "cat 'notes with spaces.txt' | tail -1"}[i]
	answer := []string{workspace, "2050", "row-0001", "row-2050", "orange", "yes", "391", "4", "oma-eval", "beta"}[i]
	extra, env := "", ""
	if i == 4 {
		extra = "，通过 env 设置 LABEL=orange"
		env = `,"env":{"LABEL":"orange"}`
	}
	return sample{"Bash", fmt.Sprintf("使用 work_dir 指定目录 %s%s，执行命令 %s。只返回去掉首尾空白的标准输出。", workspace, extra, strconv.Quote(cmd)), answer, []Call{invocation("Bash", fmt.Sprintf(`{"work_dir":"%s","command":%s%s}`, workspace, strconv.Quote(cmd), env))}, nil}
}

func Suite(profile string) []Case {
	if profile == "contract" || profile == "recovery" || profile == "understanding" {
		return probes(profile)
	}
	var suite []Case
	if profile == "negative" {
		for i, answer := range []string{"Read", "Write", "Bash", "Edit", "Grep", "Glob", "port=8080", "**/*.go", "/tmp/a", "hello", "OK", "42"} {
			suite = append(suite, Case{ID: fmt.Sprintf("negative-%02d", i), Query: "不要调用工具，仅原样返回引号内的文本：" + strconv.Quote(answer), Acceptance: "无工具调用，回答完全匹配", Rule: Rule{Type: Version, Mode: "strict", Calls: []Call{}, Answer: answer}})
		}
		return suite
	}
	for _, build := range []func(int) sample{readSample, writeSample, editSample, grepSample, globSample, bashSample} {
		for i := range 10 {
			s := build(i)
			id := fmt.Sprintf("%s-%s-%02d", profile, strings.ToLower(s.tool), i)
			rule := Rule{Type: Version, Mode: "strict", Arguments: "ignore", Calls: s.calls, Answer: s.answer}
			switch profile {
			case "selection":
				s.query += " 只执行必要操作。"
			case "arguments":
				rule.Arguments = "superset"
				if s.tool == "Edit" {
					rule.Keys = map[string][]string{"Edit": {"file_path"}}
				}
				s.query += " 使用 " + s.tool + "，显式传入指定路径和范围。"
			case "task":
				rule.Mode = "superset"
				rule.MaxCalls = 12
			case "smoke":
				if i >= 4 {
					continue
				}
				rule.Mode = "superset"
			default:
				return nil
			}
			if rule.Arguments == "ignore" {
				for j := range rule.Calls {
					rule.Calls[j].Input = nil
				}
			}
			suite = append(suite, Case{ID: id, Query: s.query, Acceptance: id, Rule: rule, Expected: s.files})
		}
	}
	if profile == "task" {
		suite = append(suite, compositeCases()...)
	}
	return suite
}

func compositeCases() []Case {
	var cases []Case
	for i := range 10 {
		for j, build := range []func(int) sample{readSample, grepSample, globSample} {
			s := build(i)
			id := fmt.Sprintf("task-composite-%02d", j*10+i)
			query := s.query + " 将前述答案原样写入 /tmp/oma-eval/answer.txt，不添加换行。最终只回复 OK。"
			calls := []Call{{Name: s.tool}, {Name: "Write"}}
			cases = append(cases, Case{ID: id, Query: query, Acceptance: id, Rule: Rule{Type: Version, Mode: "superset", Arguments: "ignore", Calls: calls, Answer: "OK", MaxCalls: 12}, Expected: map[string]string{"answer.txt": s.answer}})
		}
	}
	return cases
}
