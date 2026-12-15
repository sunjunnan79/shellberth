package execd

import "testing"

func TestAllowedCommands(t *testing.T) {
	// 只允许原样执行脚本入口或启动自检，不允许附加命令。
	for _, code := range []string{Bash, Probe(10001)} {
		if !allowedCommand(code) || allowedCommand(code+" ; id") {
			t.Fatal("执行入口校验错误")
		}
	}
}
