package execd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"shellberth/gateway/internal/config"
)

type RunResult struct {
	Output    string `json:"output"`
	ExitCode  int    `json:"exit_code"`
	Truncated bool   `json:"truncated"`
}

type streamEvent struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ExitCode *int   `json:"exit_code"`
	Error    *struct {
		Name     string `json:"ename"`
		Value    string `json:"evalue"`
		ExitCode *int   `json:"exit_code"`
	} `json:"error"`
}

func (c *Client) Run(ctx context.Context, id, code string, seconds int) (RunResult, error) {
	// 仅允许带资源限制和 Landlock 的固定入口，用户脚本始终通过上传传递。
	if !sessionID.MatchString(id) || !allowedCommand(code) || seconds < 1 || seconds > 30 {
		return RunResult{}, errors.New("无效的隔离执行请求")
	}
	payload, err := json.Marshal(map[string]any{"code": code, "timeout_seconds": seconds})
	if err != nil {
		return RunResult{}, err
	}
	res, err := c.request(ctx, http.MethodPost, sessionURL(id)+"/run", "application/json", bytes.NewReader(payload))
	if err != nil {
		return RunResult{}, err
	}
	defer res.Body.Close()
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		return RunResult{}, errors.New("Execd 未返回隔离会话 SSE")
	}
	return readRunStream(res.Body)
}

// Execd 1.3.0 标记响应为 text/event-stream，但实际使用空行分隔的裸 JSON。
// 同时识别带 data: 的标准帧。输出达到上限后继续读到终止事件，以保留退出码。
func readRunStream(reader io.Reader) (RunResult, error) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), 2<<20)
	var eventName string
	var data, output strings.Builder
	var result RunResult
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event:"):
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "{"):
			data.WriteString(line)
		case strings.HasPrefix(line, "data:"):
			value := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
			if data.Len()+len(value) > 2<<20 {
				return result, errors.New("Execd 事件超出大小限制")
			}
			data.WriteString(value)
			data.WriteByte('\n')
		case line == "":
			if data.Len() == 0 {
				eventName = ""
				continue
			}
			current := streamEvent{Type: eventName}
			err := json.Unmarshal([]byte(data.String()), &current)
			data.Reset()
			eventName = ""
			if err != nil {
				return result, fmt.Errorf("解析 Execd 事件: %w", err)
			}
			switch current.Type {
			case "stdout", "stderr":
				remaining := config.MaxOutput - output.Len()
				if len(current.Text) > remaining {
					result.Truncated = true
					current.Text = current.Text[:remaining]
				}
				output.WriteString(current.Text)
			case "execution_complete", "complete":
				result.Output = strings.ToValidUTF8(output.String(), "")
				if current.ExitCode != nil {
					result.ExitCode = *current.ExitCode
				}
				return result, nil
			case "error":
				result.Output = strings.ToValidUTF8(output.String(), "")
				err := classifyRunError(current, &result)
				return result, err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return result, err
	}
	return result, io.ErrUnexpectedEOF
}

// Execd 1.3.0 将非零退出通过 IsolatedError 的 ExitError 分类发送，
// 其值是十进制退出码。运行时错误和超时具有不同的分类。
func classifyRunError(event streamEvent, result *RunResult) error {
	if event.Error == nil {
		return errors.New("Execd 返回了不完整的执行错误")
	}
	failure := event.Error
	detail := strings.ToLower(failure.Name + " " + failure.Value)
	if strings.Contains(detail, "timeout") || strings.Contains(detail, "deadline exceeded") || strings.Contains(detail, "timed out") {
		return ErrTimeout
	}
	if failure.ExitCode != nil {
		result.ExitCode = *failure.ExitCode
		return nil
	}
	if exit, err := strconv.Atoi(failure.Value); err == nil && failure.Name == "ExitError" {
		result.ExitCode = exit
		return nil
	}
	return errors.New("Execd 未能完成隔离执行")
}
