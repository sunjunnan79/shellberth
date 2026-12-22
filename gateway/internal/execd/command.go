package execd

import (
	"regexp"
	"strconv"
)

const (
	// Compose 已开启 no-new-privileges，guard 会在执行用户代码前核对实际状态。
	guard  = "/opt/shellberth/guard "
	Script = "/tmp/tool-command.sh"
	// 仅向受限 Bash 指定部署方的可选只读启动文件，不继承执行器的环境变量。
	Bash = "cd /workspace && HOME=/tmp BASH_ENV=/etc/shellberth.bash " + guard + "/bin/bash --noprofile --norc " + Script

	probePrefix = guard + "/bin/bash -c 'test \"$(id -u)\" = "
	probeSuffix = " && test ! -e /run/workspace-shared && test ! -e /run/execd-secret" +
		" && test -e /opt/shellberth/isolation.toml" +
		" && ! cat /opt/shellberth/isolation.toml >/dev/null 2>&1" +
		" && printf probe >/workspace/probe'"
)

var probeCode = regexp.MustCompile("^" + regexp.QuoteMeta(probePrefix) + "[1-6][0-9]{4}" + regexp.QuoteMeta(probeSuffix) + "$")

func Probe(uid int) string {
	return probePrefix + strconv.Itoa(uid) + probeSuffix
}

// 所有工具共用固定 Bash 入口，用户路径和命令均不进入 Execd 控制命令。
func allowedCommand(code string) bool {
	return code == Bash || probeCode.MatchString(code)
}
