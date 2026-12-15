package gateway

import (
	"strconv"
	"strings"

	"shellberth/gateway/internal/config"
)

// filePath 已限定根目录并排除空段和上级目录。单引号转义确保路径只作为数据。
// 每次请求独占已解锁的工作区，期间没有其他写入者，官方目录始终只读。
func fileScript(op, path string) []byte {
	mode := "read"
	if op == "write" {
		mode = "write"
	}
	return []byte("op=" + mode + "\npath='" + strings.ReplaceAll(path, "'", "'\\''") + "'\n" + fileBody)
}

// 逐级进入目录，避免 mkdir -p 跟随链接。退出码与 fileCommand 的 HTTP 错误对应。
// 读取多取一个字节供 Download 判定超限，使用同目录临时文件降低部分写入风险。
var fileBody = `set -eu
cd /
part=${path#/}
while [[ $part == */* ]]; do
    dir=./${part%%/*}
    part=${part#*/}
    [[ ! -L $dir ]] || exit 4
    if [[ ! -e $dir ]]; then
        [[ $op == write ]] || exit 3
        mkdir -- "$dir" || exit 4
    fi
    [[ -d $dir ]] || exit 6
    cd -P -- "$dir" || exit 4
done
file=./$part
[[ ! -L $file ]] || exit 4
[[ ! -e $file || -f $file ]] || exit 6
if [[ $op == read ]]; then
    [[ -e $file ]] || exit 3
    [[ -r $file ]] || exit 4
    head -c ` + strconv.Itoa(config.MaxFile+1) + ` -- "$file" > /tmp/tool-output
else
    [[ -w . ]] || exit 4
    tmp=$(mktemp ./.shellberth-write-XXXXXXXXXX)
    trap 'rm -f -- "$tmp"' EXIT
    cat /tmp/tool-input > "$tmp"
    mv -fT -- "$tmp" "$file"
fi
`
