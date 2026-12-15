package execd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"shellberth/gateway/internal/config"
)

func TestUploadMatchesExecdMultipart(t *testing.T) {
	// 固定版本从 File 字典取 metadata 和 file。普通文本表单字段会被拒绝。
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-EXECD-ACCESS-TOKEN") != "test-token" || r.Method != http.MethodPost {
			t.Error("上传请求缺少正确鉴权或方法")
		}
		if err := r.ParseMultipartForm(4096); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		defer r.MultipartForm.RemoveAll()
		metadata, _, err := r.FormFile("metadata")
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		defer metadata.Close()
		var meta struct {
			Path string `json:"path"`
		}
		if err := json.NewDecoder(metadata).Decode(&meta); err != nil || meta.Path != "/tmp/tool-input" {
			t.Errorf("错误的上传路径: %q, %v", meta.Path, err)
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		defer file.Close()
		body, err := io.ReadAll(file)
		if err != nil || string(body) != "有效内容" {
			t.Errorf("错误的上传内容: %q, %v", body, err)
		}
	}))
	defer server.Close()
	client, err := New(server.URL, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Upload(context.Background(), "3d2a1b00-aaaa-aaaa-aaaa-1234567890ab", "/tmp/tool-input", []byte("有效内容")); err != nil {
		t.Fatal(err)
	}
}

func TestRunStreamUsesTerminalEvent(t *testing.T) {
	prefix := "{\"type\":\"ping\"}\n\n{\"type\":\"stdout\",\"text\":\"hello\\n\"}\n\n"
	for _, test := range []struct {
		name, terminal string
		code           int
		wantErr        error
	}{
		{"完成", "{\"type\":\"execution_complete\"}", 0, nil},
		{"非零退出", "{\"type\":\"error\",\"error\":{\"ename\":\"ExitError\",\"evalue\":\"7\"}}", 7, nil},
		{"超时", "{\"type\":\"error\",\"error\":{\"ename\":\"RuntimeError\",\"evalue\":\"context deadline exceeded\"}}", 0, ErrTimeout},
		{"意外断开", "", 0, io.ErrUnexpectedEOF},
	} {
		t.Run(test.name, func(t *testing.T) {
			stream := prefix
			if test.terminal != "" {
				stream += test.terminal + "\n\n"
			}
			got, err := readRunStream(strings.NewReader(stream))
			if got.ExitCode != test.code || !errors.Is(err, test.wantErr) {
				t.Fatalf("执行结果 = %+v, %v", got, err)
			}
		})
	}
}

func TestRunStreamKeepsDrainingPastOutputCap(t *testing.T) {
	stream := "data: {\"type\":\"stdout\",\"text\":\"" + strings.Repeat("x", config.MaxOutput+1) + "\"}\n\n" +
		"data: {\"type\":\"error\",\"error\":{\"ename\":\"ExitError\",\"evalue\":\"8\"}}\n\n"
	got, err := readRunStream(strings.NewReader(stream))
	if err != nil || got.ExitCode != 8 || len(got.Output) != config.MaxOutput || !got.Truncated {
		t.Fatalf("截断后仍须读取退出码，实际 %d 字节，退出码 %d，错误 %v", len(got.Output), got.ExitCode, err)
	}
}
