package main

import (
	"encoding/json"
	"fmt"
	"os"
)

// printJSON 把结果按 JSON 打到 stdout（脚本用）；编码失败按内部错处理，不静默输出半截。
func printJSON(v any) {
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "结果编码失败："+err.Error())
		os.Exit(1)
	}
	fmt.Println(string(out))
}

// cliError 是命令行侧的统一错误体，与接口错误约定同形（错误码 / 中文说明 / 下一步）。
type cliError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Next    string `json:"next"`
}

type cliErrorResponse struct {
	Error cliError `json:"error"`
}

// failJSON 在 --json 模式下把失败也写成可解析的统一错误体：stdout 给脚本，stderr 给人，退出码非 0。
func failJSON(code, message, next string) {
	printJSON(cliErrorResponse{cliError{Code: code, Message: message, Next: next}})
	fmt.Fprintf(os.Stderr, "%s\n下一步：%s\n", message, next)
	os.Exit(1)
}

// hasJSONFlag 判断参数里有没有 --json（本地命令与错误路径共用）。
func hasJSONFlag(args []string) bool {
	for _, a := range args {
		if a == "--json" {
			return true
		}
	}
	return false
}

// failUsage 报参数用法错：--json 时 stdout 给统一错误体（bad_request），否则只打人读文案。
// next 给可照做的命令行，符合「报错写清错在哪、正确用法、下一步」（铁律 B7）。
func failUsage(args []string, message, next string) {
	if hasJSONFlag(args) {
		failJSON("bad_request", message, next)
	}
	fmt.Fprintln(os.Stderr, message)
	fmt.Fprintf(os.Stderr, "下一步：%s\n", next)
	os.Exit(1)
}
